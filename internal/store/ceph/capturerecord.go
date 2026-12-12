package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A CAPTURE'S GENERATION, RECORDED BY ITS CLONE'S IMAGE ID (#1914). A builder's teardown proved its
// capture's generation gone by chasing the clone's name through the pool, the trash and any claim of
// it, and a name can move under that chase (a purge's restore and return, an operator's rename); the
// purge's claim took every snapshot in the capture grammar on a discarded builder's clone as a
// capture's; and a `snap create` that landed after the teardown looked was known to nobody. Before
// PublishRoot's `snap create`, the capturing client now records the clone's image id for that clone
// and generation, as image metadata on one dedicated image of the cache pool, and:
//
//   - the teardown proves its generation gone by the id: the image's own snapshot listing by id not
//     listing it, or `rbd info --image-id` exiting 2 (ENOENT) while no trash listing holds the id,
//     measured with rbd 20.2.0 against a 20.2.3 cluster on billet-testceph, 2026-12-12, for exactly
//     `rbd info -p <pool> --image-id <id>`; anything else holds;
//   - the purge's claim removes only the snapshots recorded for its image's id, and an image with
//     records carrying another snapshot in the grammar is a person's;
//   - a record stays while its image id exists, so a generation that lands late is known as the
//     capture's when a claim meets it, and goes on the discard registry's proof.
//
// A capture from before this record has none, and is proved and judged by name and grammar as every
// capture was, until every node runs it. A record that cannot be written refuses the capture. A
// registry that cannot be told holds what reads it, as the discard registry does.

// capturesImage is the cache pool's image whose metadata records each capture.
const capturesImage = ".captures"

// capturePrefix begins every record's key: then the clone's name, a dot and the generation.
const capturePrefix = "billet.capture."

// errCapturesMissing is the registry not there.
var errCapturesMissing = errors.New("ceph: the cache pool holds no capture registry")

// captureRecord is one capture as the registry holds it.
type captureRecord struct {
	Clone      string
	Generation string
	ID         string
	Deployment string
	At         time.Time
}

// captures is the registry as one read found it: each record by its clone and generation, and the
// generations recorded for each image id.
type captures struct {
	byClone map[string]captureRecord
	byID    map[string]map[string]bool
}

// of is the record of the clone's capture of generation, if there is one.
func (cs captures) of(clone, generation string) (captureRecord, bool) {
	r, ok := cs.byClone[clone+"@"+generation]

	return r, ok
}

// captureRegistry is what this client knows of the registry: whether a write of its found the
// image, and whether it has recorded a capture at all, after which a missing registry holds.
type captureRegistry struct {
	made     atomic.Bool
	recorded atomic.Bool

	mu        sync.Mutex
	sweepFrom int
}

func (c *Client) capturesHandle() string { return c.cfg.CachePool + "/" + capturesImage }

// captureKey is the record's key for the clone's capture of generation.
func captureKey(clone, generation string) string { return capturePrefix + clone + "." + generation }

// recordCapture records, before the clone's generation is created, the clone's image id for that
// generation and the deployment capturing it. A record that cannot be written, or a clone whose id
// cannot be read, refuses the capture: nothing has been created.
func (c *Client) recordCapture(ctx context.Context, clone, generation, deployment string) error {
	if !discardDeployment.MatchString(deployment) {
		return fmt.Errorf("ceph: %s is not a deployment a capture can be recorded for, so %s@%s is not captured",
			bounded(deployment), clone, generation)
	}

	id, err := c.claimImageID(ctx, c.cfg.CachePool+"/"+clone)
	if err != nil {
		return fmt.Errorf("ceph: read the id of %s to record its capture %s, which is not made: %w", clone,
			generation, err)
	}

	// ONE KEY, ONE IMAGE: a record of this clone's name and generation for another image (one a
	// relaunch made under the name) is not written over, so that image's capture keeps its record.
	if cs, unread, err := c.readCaptures(ctx); err != nil && !errors.Is(err, errCapturesMissing) {
		return fmt.Errorf("ceph: read the capture registry to record %s@%s, which is not made: %w", clone,
			generation, err)
	} else if r, ok := cs.of(clone, generation); ok && r.ID != id {
		return fmt.Errorf("ceph: the capture registry records %s@%s for another image, so it is not made", clone,
			generation)
	} else if slices.Contains(unread, captureKey(clone, generation)) {
		return fmt.Errorf("ceph: the capture registry holds %s@%s as what is not a record, so it is not made",
			clone, generation)
	}

	value, err := json.Marshal(struct {
		ID         string    `json:"id"`
		Deployment string    `json:"deployment"`
		At         time.Time `json:"at"`
	}{ID: id, Deployment: deployment, At: c.now().UTC().Truncate(time.Second)})
	if err != nil {
		return err
	}

	// MADE ONLY UNTIL A WRITE FINDS IT, ON A CONTEXT AND A BOUND OF ITS OWN, as the discard
	// registry is: a create killed after it named the image and before its header would hold every
	// reader of the registry until a person removes it.
	if !c.captures.made.Load() {
		if _, createErr := c.rbdOutputWithin(context.WithoutCancel(ctx), discardsCreateBound, false, "create",
			c.capturesHandle(), "--size", "1", "--image-feature", "layering"); createErr != nil {
			// THE ORDINARY CASE IS THAT IT EXISTS, which rbd answers as a failure; the write
			// below says whether it does.
			_ = createErr
		}
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", c.capturesHandle(),
		captureKey(clone, generation), string(value))...); err != nil {
		c.captures.made.Store(false)

		return fmt.Errorf("ceph: record the capture %s@%s, which is not made: %w", clone, generation, err)
	}

	c.captures.made.Store(true)
	c.captures.recorded.Store(true)

	return nil
}

// readCaptures reads every record; a key under the prefix that does not read as one is returned
// apart. The registry not there is errCapturesMissing, by rbd's exit status alone.
func (c *Client) readCaptures(ctx context.Context) (captures, []string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", c.capturesHandle())
	if exitedWith(err, enoent) {
		return captures{}, nil, errCapturesMissing
	}

	if err != nil {
		return captures{}, nil, fmt.Errorf("ceph: read the capture registry: %w", err)
	}

	meta := map[string]string{}
	if len(trimSpace(out)) != 0 {
		if err := json.Unmarshal(trimSpace(out), &meta); err != nil || meta == nil {
			return captures{}, nil, fmt.Errorf("ceph: %s did not answer with the json metadata of %s", c.bin,
				c.capturesHandle())
		}
	}

	cs := captures{byClone: map[string]captureRecord{}, byID: map[string]map[string]bool{}}

	var unread []string

	for key, raw := range meta {
		rest, ok := strings.CutPrefix(key, capturePrefix)
		if !ok {
			continue
		}

		clone, generation, ok := strings.Cut(rest, ".")

		var value struct {
			ID         string    `json:"id"`
			Deployment string    `json:"deployment"`
			At         time.Time `json:"at"`
		}

		if !ok || checkBuilderClone(clone) != nil || checkCaptureGeneration(generation) != nil ||
			json.Unmarshal([]byte(raw), &value) != nil || checkTrashEntryID(value.ID) != nil {
			unread = append(unread, key)

			continue
		}

		record := captureRecord{Clone: clone, Generation: generation, ID: value.ID, Deployment: value.Deployment,
			At: value.At}
		cs.byClone[clone+"@"+generation] = record

		if cs.byID[value.ID] == nil {
			cs.byID[value.ID] = map[string]bool{}
		}

		cs.byID[value.ID][generation] = true
	}

	return cs, unread, nil
}

// capturesNow reads the registry for something that acts on it: the records, or an error that
// holds what asked. Unreadable holds; missing holds once this client has recorded a capture, or
// while the pool still lists the registry, and is otherwise no records. A key that does not read
// as a record holds too: it may be the record of what is asked about.
func (c *Client) capturesNow(ctx context.Context) (captures, error) {
	cs, unread, err := c.readCaptures(ctx)

	switch {
	case errors.Is(err, errCapturesMissing) && c.captures.recorded.Load():
		return captures{}, fmt.Errorf("%w, though this client has recorded a capture in it, so whose a "+
			"generation is cannot be told", err)
	case errors.Is(err, errCapturesMissing):
		names, listErr := c.cacheImages(ctx)
		switch {
		case listErr != nil:
			return captures{}, fmt.Errorf("%w, and the pool could not be listed to prove it gone: %w", err, listErr)
		case slices.Contains(names, capturesImage):
			return captures{}, fmt.Errorf("ceph: the pool lists %s, which cannot be opened, so whose a generation "+
				"is cannot be told (one a create left without its header holds no record: once `rbd info` of it "+
				"fails and `rbd image-meta list` of it answers ENOENT, a person removes it with `rbd rm %s`)",
				c.capturesHandle(), c.capturesHandle())
		}

		return captures{byClone: map[string]captureRecord{}, byID: map[string]map[string]bool{}}, nil
	case err != nil:
		return captures{}, err
	case len(unread) > 0:
		slices.Sort(unread)

		return captures{}, fmt.Errorf("ceph: the capture registry holds %s, which is not a record, so whose a "+
			"generation is cannot be told until a person removes it", bounded(unread[0]))
	}

	return cs, nil
}

// generationGoneByID answers nil only when the record's image is proved not to carry generation: its
// snapshot listing by id (`rbd snap ls --all -p <pool> --image-id`, measured to answer for an image in
// the pool and in the trash with rbd 20.2.0 against a 20.2.3 cluster, 2026-12-12) leaves the
// generation out and shows nothing of another namespace, or
// `rbd info -p <pool> --image-id` exits 2 while no trash listing holds the id (the image deleted;
// measured with rbd 20.2.0 against a 20.2.3 cluster, 2026-12-12). Anything else is the removal's
// could-not-tell.
func (c *Client) generationGoneByID(ctx context.Context, record captureRecord, removal error) error {
	where := fmt.Sprintf("%s@%s (image %s)", record.Clone, record.Generation, bounded(record.ID))

	snaps, listErr := c.claimSnapshots(ctx, "-p", c.cfg.CachePool, "--image-id", record.ID)
	if listErr == nil {
		if slices.ContainsFunc(snaps, func(s claimSnapshot) bool {
			return s.Name == record.Generation || s.Namespace.Type != "user"
		}) {
			return fmt.Errorf("ceph: %s is still carried by its image though its removal answered: %w", where, removal)
		}

		return nil
	}

	_, infoErr := c.rbdCmd(ctx, true, "info", "-p", c.cfg.CachePool, "--image-id", record.ID)
	if !exitedWith(infoErr, enoent) {
		return fmt.Errorf("ceph: whether %s is gone could not be told: its image's snapshots by id answered %w, "+
			"and the image by id answered %w (its removal answered: %w)", where, listErr, infoErr, removal)
	}

	entries, err := c.trashEntries(ctx)
	if err != nil {
		return fmt.Errorf("ceph: whether %s is gone could not be told: the trash's listing: %w (%w)", where, err,
			removal)
	}

	if slices.ContainsFunc(entries, func(e cacheTrashImage) bool { return e.ID == record.ID }) {
		return fmt.Errorf("ceph: %s's image is listed in the trash though it answers by id as gone, so whether its "+
			"generation is gone could not be told (%w)", where, removal)
	}

	return nil
}

// capturesOnly refuses a snapshot of the image id (where) that is not its capture's: one of another
// namespace, or, once the registry records generations for the id, one it does not record; with no
// record for the id (a capture from before the record), one outside the capture grammar, as every
// claim judged. A registry that cannot be told refuses as could-not-tell.
func (c *Client) capturesOnly(ctx context.Context, where, id string, snaps []claimSnapshot) error {
	cs, err := c.capturesNow(ctx)
	if err != nil {
		return err
	}

	recorded := cs.byID[id]
	if len(recorded) == 0 {
		return captureGenerationsOnly(where, snaps)
	}

	for _, s := range snaps {
		if s.Namespace.Type != "user" || !recorded[s.Name] {
			return fmt.Errorf("ceph: %s carries %s in the %q namespace, which no capture of its image recorded, so "+
				"it is %w", where, bounded(s.Name), bounded(s.Namespace.Type), errNotACapture)
		}
	}

	return nil
}

// sweepCaptureRecords removes the records whose image is proved gone, by the discard registry's
// proof: at least an hour old, no trash listing taken now holds the id, and `rbd info -p <pool>
// --image-id` exits 2. At most discardSweepMax are asked a pass, in turns.
func (c *Client) sweepCaptureRecords(ctx context.Context, cs captures) []error {
	now := c.now()

	var old []captureRecord

	for _, r := range cs.byClone {
		if !r.At.IsZero() && now.Sub(r.At) >= discardSweepAge {
			old = append(old, r)
		}
	}

	if len(old) == 0 {
		return nil
	}

	entries, err := c.trashEntries(ctx)
	if err != nil {
		return []error{fmt.Errorf("ceph: list the trash to sweep the capture registry: %w", err)}
	}

	// BY IMAGE: every record of one id goes or stays together.
	ids := map[string][]captureRecord{}

	for _, r := range old {
		if !slices.ContainsFunc(entries, func(e cacheTrashImage) bool { return e.ID == r.ID }) {
			ids[r.ID] = append(ids[r.ID], r)
		}
	}

	asked := slices.Sorted(func(yield func(string) bool) {
		for id := range ids {
			if !yield(id) {
				return
			}
		}
	})

	c.captures.mu.Lock()
	start := 0
	if len(asked) > 0 {
		start = c.captures.sweepFrom % len(asked)
	}
	c.captures.sweepFrom = start + discardSweepMax
	c.captures.mu.Unlock()

	asked = append(asked[start:], asked[:start]...)

	var failures []error

	for _, id := range asked[:min(len(asked), discardSweepMax)] {
		if _, err := c.rbdCmd(ctx, true, "info", "-p", c.cfg.CachePool, "--image-id", id); !exitedWith(err, enoent) {
			continue
		}

		for _, r := range ids[id] {
			if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "remove", c.capturesHandle(),
				captureKey(r.Clone, r.Generation))...); err != nil && !exitedWith(err, enoent) {
				failures = append(failures, fmt.Errorf("ceph: remove the capture record %s@%s, whose image is gone: %w",
					r.Clone, r.Generation, err))
			}
		}
	}

	return failures
}
