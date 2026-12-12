package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// WHOSE DISCARD A TRASH ENTRY IS, RECORDED BY ITS IMAGE ID (#1518). A purge deleted every trash
// entry under a name billet gives, whichever deployment discarded it, and unmapped another node's
// trashed checkout on its host. Before each discard's `trash mv`, the discarding client records
// its deployment as image metadata on one dedicated image of the cache pool, keyed by the image's
// id, which the trash keeps; the trashed image's own metadata cannot be read by id on any Ceph
// billet supports (the rbd clients of 18.2.4 and 20.2.0 refuse `image-meta --image-id`, the latter against a
// 20.2.3 cluster, #1518). A purge then deletes an entry recorded
// for its own deployment, or recorded by nobody (a discard from before this record, or by a node
// of an older billet, as every purge did before), and never one recorded for another deployment.
//
// A record that cannot be written refuses its discard, so nothing of a deployment that records
// reaches the trash unrecorded. A record is removed once its image id is proved gone from the
// pool and the trash. A registry that cannot be read holds the purge; one missing while this
// client has recorded a discard holds it too.

// discardsImage is the cache pool's image whose metadata records each discard's deployment.
const discardsImage = ".discards"

// discardPrefix begins every record's key: then the deployment, a dot and the image id.
const discardPrefix = "billet.discard."

// discardDeployment is a deployment as a record names one: no dot, so a key reads back whole.
var discardDeployment = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// discardSweepMax is how many records a pass asks about whose image the trash no longer lists.
const discardSweepMax = 64

// discardsCreateBound is how long the registry's creation may take, apart from its caller's.
const discardsCreateBound = 2 * time.Minute

// discardSweepAge is how old a record must be before a sweep asks about it: a discard recorded
// since is one whose move may still be on its way, which a listing does not yet show.
const discardSweepAge = time.Hour

// discardRecord is one discard as the registry holds it: whose it is, the image's name when it
// was discarded, and when (zero when its value does not say, and then it is never swept).
type discardRecord struct {
	Deployment string
	Name       string
	At         time.Time
}

// errDiscardsMissing is the registry not there.
var errDiscardsMissing = errors.New("ceph: the cache pool holds no discard registry")

// discardRegistry is what this client knows of the registry: whether a write of its found the
// image, and whether it has recorded a discard at all, after which a missing registry holds.
type discardRegistry struct {
	made     atomic.Bool
	recorded atomic.Bool

	mu       sync.Mutex
	reported map[string]bool
	// sweepFrom is where the next sweep's turn begins among the records it asks about.
	sweepFrom int
}

func (c *Client) discardsHandle() string { return c.cfg.CachePool + "/" + discardsImage }

// discardOwner is the deployment this client records and purges as: the one it is given, else
// its map owner's or its claim owner's first field, else none, and then it records nothing and
// purges only what nobody recorded.
func (c *Client) discardOwner() string {
	for _, candidate := range []string{c.deployment, c.owner, c.claimOwner} {
		if candidate == "" {
			continue
		}

		first, _, _ := strings.Cut(candidate, "/")
		if discardDeployment.MatchString(first) {
			return first
		}

		return ""
	}

	return ""
}

// discardKey is the record's key for the image id discarded by deployment.
func discardKey(deployment, id string) string { return discardPrefix + deployment + "." + id }

// recordDiscard records, before handle is moved to the trash, that deployment discards it: by the
// image's id, read now. An image already gone records nothing, and its move answers so. A record
// that cannot be written is the discard's refusal.
func (c *Client) recordDiscard(ctx context.Context, handle, deployment string) error {
	if deployment == "" {
		return nil
	}

	if !discardDeployment.MatchString(deployment) {
		return fmt.Errorf("ceph: %s is not a deployment a discard can be recorded for, so %s is not discarded",
			bounded(deployment), handle)
	}

	id, err := c.claimImageID(ctx, handle)

	switch {
	case exitedWith(err, enoent):
		// GONE ALREADY, by rbd's exit status alone: its move answers the same.
		return nil
	case err != nil:
		return fmt.Errorf("ceph: read the id of %s to record its discard: %w", handle, err)
	}

	value, err := json.Marshal(struct {
		Name string    `json:"name"`
		At   time.Time `json:"at"`
	}{Name: handle, At: c.now().UTC().Truncate(time.Second)})
	if err != nil {
		return err
	}

	// MADE ONLY UNTIL A WRITE FINDS IT, as the publish lock's image is. ON A CONTEXT AND A BOUND OF
	// ITS OWN: a create killed after it named the image and before it wrote its header leaves a
	// registry the pool lists and nothing can open, which holds every purge on the pool until a
	// person removes it.
	if !c.discards.made.Load() {
		if _, createErr := c.rbdOutputWithin(context.WithoutCancel(ctx), discardsCreateBound, false, "create",
			c.discardsHandle(), "--size", "1", "--image-feature", "layering"); createErr != nil {
			// THE ORDINARY CASE IS THAT IT EXISTS, which rbd answers as a failure; the write
			// below says whether it does.
			_ = createErr
		}
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", c.discardsHandle(),
		discardKey(deployment, id), string(value))...); err != nil {
		c.discards.made.Store(false)

		return fmt.Errorf("ceph: record the discard of %s, which is not discarded: %w", handle, err)
	}

	c.discards.made.Store(true)
	c.discards.recorded.Store(true)

	return nil
}

// readDiscards reads every record, by image id; a key under the prefix that does not read as one
// is returned apart. The registry not there is errDiscardsMissing, by rbd's exit status alone;
// an answer that cannot be read whole is an error.
func (c *Client) readDiscards(ctx context.Context) (map[string]discardRecord, []string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", c.discardsHandle())
	if exitedWith(err, enoent) {
		return nil, nil, errDiscardsMissing
	}

	if err != nil {
		return nil, nil, fmt.Errorf("ceph: read the discard registry: %w", err)
	}

	meta := map[string]string{}
	if len(trimSpace(out)) != 0 {
		if err := json.Unmarshal(trimSpace(out), &meta); err != nil || meta == nil {
			return nil, nil, fmt.Errorf("ceph: %s did not answer with the json metadata of %s", c.bin,
				c.discardsHandle())
		}
	}

	records := map[string]discardRecord{}

	var unread []string

	for key := range meta {
		rest, ok := strings.CutPrefix(key, discardPrefix)
		if !ok {
			continue
		}

		deployment, id, ok := strings.Cut(rest, ".")
		if !ok || !discardDeployment.MatchString(deployment) || checkTrashEntryID(id) != nil {
			unread = append(unread, key)

			continue
		}

		record := discardRecord{Deployment: deployment}

		// ITS NAME AND TIME, read only to sweep it: a value that does not say leaves it unswept.
		var value struct {
			Name string    `json:"name"`
			At   time.Time `json:"at"`
		}
		if json.Unmarshal([]byte(meta[key]), &value) == nil {
			record.Name, record.At = value.Name, value.At
		}

		records[id] = record
	}

	return records, unread, nil
}

// discardsForPurge reads the registry for a purge pass: the records by image id, or an error
// that holds the pass. Missing is no records only while this client has recorded nothing.
func (c *Client) discardsForPurge(ctx context.Context) (map[string]discardRecord, []error, error) {
	records, unread, err := c.readDiscards(ctx)

	switch {
	case errors.Is(err, errDiscardsMissing) && c.discards.recorded.Load():
		return nil, nil, fmt.Errorf("%w, though this client has recorded a discard in it, so whose each "+
			"trash entry is cannot be told; nothing is purged this pass", err)
	case errors.Is(err, errDiscardsMissing):
		// MISSING ONLY ONCE THE POOL DOES NOT LIST IT: rbd answers ENOENT for an image it cannot
		// open too, and a registry that is there but cannot be opened is could-not-tell.
		names, listErr := c.cacheImages(ctx)
		switch {
		case listErr != nil:
			return nil, nil, fmt.Errorf("%w, and the pool could not be listed to prove it gone: %w; nothing is "+
				"purged this pass", err, listErr)
		case slices.Contains(names, discardsImage):
			return nil, nil, fmt.Errorf("ceph: the pool lists %s, which cannot be opened, so whose each trash "+
				"entry is cannot be told; nothing is purged this pass (one a create left without its header holds "+
				"no record: once `rbd info` of it fails and `rbd image-meta list` of it answers ENOENT, a person "+
				"removes it with `rbd rm %s`, and the next discard makes it again)", c.discardsHandle(),
				c.discardsHandle())
		}

		return map[string]discardRecord{}, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("%w; nothing is purged this pass", err)
	}

	// A RECORD THAT DOES NOT READ names no entry this purge can judge: said once, and left.
	var notes []error

	for _, key := range unread {
		if c.discardReportedOnce("unread:" + key) {
			notes = append(notes, fmt.Errorf("ceph: the discard registry holds %s, which is not a record, so it "+
				"is left for a person", bounded(key)))
		}
	}

	return records, notes, nil
}

// purgesEntry says whether this client's purge may delete the trash entry id, by records: one
// recorded for its own deployment, or recorded by nobody. A client that knows no deployment of
// its own deletes only what nobody recorded.
func (c *Client) purgesEntry(records map[string]discardRecord, id string) bool {
	record, recorded := records[id]
	if !recorded {
		return true
	}

	own := c.discardOwner()

	return own != "" && record.Deployment == own
}

// discardReportedOnce says whether key is said now: true the first time, for this client.
func (c *Client) discardReportedOnce(key string) bool {
	c.discards.mu.Lock()
	defer c.discards.mu.Unlock()

	if c.discards.reported == nil {
		c.discards.reported = map[string]bool{}
	}

	if c.discards.reported[key] {
		return false
	}

	c.discards.reported[key] = true

	return true
}

// sweepDiscardRecords removes the records whose image is proved gone from the pool and the trash,
// at most discardSweepMax a pass. Proof is every one of: the record is older than discardSweepAge
// (so no move of it is still on its way); the trash listing taken after the pass's deletions
// does not hold its id, nor the pool listing its name; and `rbd info` by its id answers ENOENT by
// its exit status, which alone it gives for an image it cannot open as well as one that is gone.
// A listing that cannot be read sweeps nothing; any other answer keeps the record. Records of any
// deployment are swept: one whose image is gone protects nothing.
func (c *Client) sweepDiscardRecords(ctx context.Context, records map[string]discardRecord) []error {
	now := c.now()

	var candidates []string

	for id, record := range records {
		if !record.At.IsZero() && now.Sub(record.At) >= discardSweepAge {
			candidates = append(candidates, id)
		}
	}

	if len(candidates) == 0 {
		return nil
	}

	entries, err := c.trashEntries(ctx)
	if err != nil {
		return []error{fmt.Errorf("ceph: list the trash to sweep the discard registry: %w", err)}
	}

	names, err := c.cacheImages(ctx)
	if err != nil {
		return []error{fmt.Errorf("ceph: list the pool to sweep the discard registry: %w", err)}
	}

	// THE LISTINGS FIRST, WHICH COST NO CALL, then at most discardSweepMax asked by their id, from
	// where the last pass stopped: records that stay (another deployment's, one a child holds, one
	// rbd cannot answer for) never take every pass's turn.
	var asked []string

	for _, id := range candidates {
		_, name, _ := strings.Cut(records[id].Name, "/")

		if slices.ContainsFunc(entries, func(e cacheTrashImage) bool { return e.ID == id }) ||
			(name != "" && slices.Contains(names, name)) {
			continue
		}

		asked = append(asked, id)
	}

	slices.Sort(asked)

	c.discards.mu.Lock()
	start := 0
	if len(asked) > 0 {
		start = c.discards.sweepFrom % len(asked)
	}
	c.discards.sweepFrom = start + discardSweepMax
	c.discards.mu.Unlock()

	asked = append(asked[start:], asked[:start]...)

	var failures []error

	for _, id := range asked[:min(len(asked), discardSweepMax)] {
		record := records[id]

		if _, err := c.rbdCmd(ctx, true, "info", "-p", c.cfg.CachePool, "--image-id", id); !exitedWith(err, enoent) {
			continue
		}

		if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "remove", c.discardsHandle(),
			discardKey(record.Deployment, id))...); err != nil && !exitedWith(err, enoent) {
			failures = append(failures, fmt.Errorf("ceph: remove the discard record of %s, whose image is gone: %w",
				bounded(id), err))
		}
	}

	return failures
}
