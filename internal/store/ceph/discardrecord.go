package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

// WHOSE DISCARD A TRASH ENTRY IS, RECORDED BY ITS IMAGE ID (#1518). A purge deleted every trash
// entry under a name billet gives, whichever deployment discarded it, and unmapped another node's
// trashed checkout on its host. Before each discard's `trash mv`, the discarding client records
// its deployment as image metadata on one dedicated image of the cache pool, keyed by the image's
// id, which the trash keeps; the trashed image's own metadata cannot be read by id on any Ceph
// billet supports (measured on 18.2.4 and 20.2.0, #1518). A purge then deletes an entry recorded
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

// errDiscardsMissing is the registry not there.
var errDiscardsMissing = errors.New("ceph: the cache pool holds no discard registry")

// discardRegistry is what this client knows of the registry: whether a write of its found the
// image, and whether it has recorded a discard at all, after which a missing registry holds.
type discardRegistry struct {
	made     atomic.Bool
	recorded atomic.Bool

	mu       sync.Mutex
	reported map[string]bool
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
		Name string `json:"name"`
		At   string `json:"at"`
	}{Name: handle, At: c.now().UTC().Format("2006-01-02T15:04:05Z")})
	if err != nil {
		return err
	}

	// MADE ONLY UNTIL A WRITE FINDS IT, as the publish lock's image is.
	if !c.discards.made.Load() {
		if _, createErr := c.rbdCmd(ctx, false, "create", c.discardsHandle(), "--size", "1",
			"--image-feature", "layering"); createErr != nil {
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

// readDiscards reads every record, by image id, the deployment recorded for it; a key under the
// prefix that does not read as one is returned apart. The registry not there is
// errDiscardsMissing, by rbd's exit status alone; an answer that cannot be read whole is an error.
func (c *Client) readDiscards(ctx context.Context) (map[string]string, []string, error) {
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

	records := map[string]string{}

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

		records[id] = deployment
	}

	return records, unread, nil
}

// discardsForPurge reads the registry for a purge pass: the records by image id, or an error
// that holds the pass. Missing is no records only while this client has recorded nothing.
func (c *Client) discardsForPurge(ctx context.Context) (map[string]string, []error, error) {
	records, unread, err := c.readDiscards(ctx)

	switch {
	case errors.Is(err, errDiscardsMissing) && c.discards.recorded.Load():
		return nil, nil, fmt.Errorf("%w, though this client has recorded a discard in it, so whose each "+
			"trash entry is cannot be told; nothing is purged this pass", err)
	case errors.Is(err, errDiscardsMissing):
		return map[string]string{}, nil, nil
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
func (c *Client) purgesEntry(records map[string]string, id string) bool {
	deployment, recorded := records[id]
	if !recorded {
		return true
	}

	own := c.discardOwner()

	return own != "" && deployment == own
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

// sweepDiscardRecords removes the records whose image id is proved gone from the pool and the
// trash: `rbd info` by the id answering ENOENT by its exit status, asked only of ids the trash
// listing listed did not hold, at most discardSweepMax a pass. Any other answer keeps the record.
// Records of any deployment are swept: one whose image is gone protects nothing.
func (c *Client) sweepDiscardRecords(ctx context.Context, records map[string]string, listed map[string]bool) []error {
	var (
		failures []error
		asked    int
	)

	for id, deployment := range records {
		if listed[id] {
			continue
		}

		if asked == discardSweepMax {
			break
		}

		asked++

		_, err := c.rbdCmd(ctx, true, "info", "-p", c.cfg.CachePool, "--image-id", id)

		switch {
		case err == nil:
			continue
		case !exitedWith(err, enoent):
			continue
		}

		if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "remove", c.discardsHandle(),
			discardKey(deployment, id))...); err != nil && !exitedWith(err, enoent) {
			failures = append(failures, fmt.Errorf("ceph: remove the discard record of %s, whose image is gone: %w",
				bounded(id), err))
		}
	}

	return failures
}
