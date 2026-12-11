package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// A CLAIM'S INTENT, RECORDED BEFORE EACH STEP, BOUND TO ITS TRASH ID (#1443). A claim's steps
// (restore under the claim's name, mark, remove its capture generations, unmark, move back to the
// trash) leave state only in Ceph, and a step killed partway left state recovery could not
// attribute to this client, so it left the entry for a person. Each step's intent is now written
// first, as image metadata on one dedicated image of the cache pool, keyed by this client's tag
// and the trash id, and recovery finishes or refuses a half-done step by the record, never by a
// name. The record goes once the entry is proved back in the trash under its claim's name.
//
// COULD-NOT-TELL HOLDS: an intents image that cannot be read holds every claim of this client's in
// the pool, and one that is missing does while any is in flight; an intent that does not parse is
// listed for a person and never acted on.

// claimIntentsImage is the cache pool's image whose metadata holds every client's claim intents.
const claimIntentsImage = ".trash-claims"

// claimIntentPrefix begins every intent's key: then a client's 16-hex tag, a dot and the trash id.
const claimIntentPrefix = "billet.claim."

// The steps a claim's intent names, each recorded before it is taken.
const (
	stepRestoring = "restoring"
	stepMarking   = "marking"
	stepMarked    = "marked"
	stepUnmarking = "unmarking"
	stepReturning = "returning"
)

// claimIntent is one claim's recorded intent.
type claimIntent struct {
	Claim    string    `json:"claim"`
	Original string    `json:"original"`
	Step     string    `json:"step"`
	Token    string    `json:"token,omitempty"`
	At       time.Time `json:"at"`
}

// claimMarkLateGrace is how long after a mark's intent was recorded recovery waits before it writes
// the intent's token again: a write killed at its bound may still be applied, and only once it has
// had this long is a second write of the same token not racing it to an unmark.
const claimMarkLateGrace = 10 * time.Minute

// heldIntents is what a pass's recovery could not tell: every claim (all), or the claims of these
// trash ids. A claim of a held id is not taken until a later pass tells.
type heldIntents struct {
	mu  sync.Mutex
	all bool
	ids map[string]bool
}

func (h *heldIntents) set(all bool, ids map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.all, h.ids = all, ids
}

// holds says whether a claim of the trash entry id is held.
func (h *heldIntents) holds(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.all || h.ids[id]
}

// errIntentsMissing is the intents image not there.
var errIntentsMissing = errors.New("ceph: the cache pool holds no trash-claim intents image")

func (c *Client) claimIntentsHandle() string { return c.cfg.CachePool + "/" + claimIntentsImage }

// claimIntentKey is this client's intent key for the trash entry id.
func (c *Client) claimIntentKey(id string) string {
	tag := strings.TrimSuffix(strings.TrimPrefix(c.trashClaimTag(), trashClaimPrefix), "-")

	return claimIntentPrefix + tag + "." + id
}

// recordClaimIntent writes the intent for the trash entry id, the image made first if it is not
// there (its creation's failure is the write's to report). A write that answered an error may
// still land; the caller takes no step on it.
func (c *Client) recordClaimIntent(ctx context.Context, id string, intent claimIntent) error {
	intent.At = c.now().UTC()

	value, err := json.Marshal(intent)
	if err != nil {
		return err
	}

	// MADE ONLY UNTIL A WRITE FINDS IT, as the publish lock's image is.
	if !c.intentsImageMade.Load() {
		if _, createErr := c.rbdCmd(ctx, false, "create", c.claimIntentsHandle(), "--size", "1",
			"--image-feature", "layering"); createErr != nil {
			// THE ORDINARY CASE IS THAT IT EXISTS, which rbd answers as a failure; the write
			// below says whether it does.
			_ = createErr
		}
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", c.claimIntentsHandle(),
		c.claimIntentKey(id), string(value))...); err != nil {
		c.intentsImageMade.Store(false)

		return fmt.Errorf("ceph: record the intent of the claim of %s: %w", bounded(id), err)
	}

	c.intentsImageMade.Store(true)

	return nil
}

// forgetClaimIntent removes the intent for the trash entry id; one already gone is gone.
func (c *Client) forgetClaimIntent(ctx context.Context, id string) error {
	if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "remove", c.claimIntentsHandle(),
		c.claimIntentKey(id))...); err != nil && !exitedWith(err, enoent) {
		return fmt.Errorf("ceph: forget the intent of the claim of %s: %w", bounded(id), err)
	}

	return nil
}

// readClaimIntents reads this client's intents, by trash id, and the keys of its own that do not
// parse as one (a value that is not a record, or a claim name that is not its id's). The image
// not there is errIntentsMissing; an answer that cannot be read whole is an error.
func (c *Client) readClaimIntents(ctx context.Context) (map[string]claimIntent, []string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", c.claimIntentsHandle())
	if err != nil && (exitedWith(err, enoent) || isNoSuchFile(err)) {
		return nil, nil, errIntentsMissing
	}

	if err != nil {
		return nil, nil, fmt.Errorf("ceph: read the trash-claim intents: %w", err)
	}

	meta := map[string]string{}
	if len(trimSpace(out)) != 0 {
		if err := json.Unmarshal(trimSpace(out), &meta); err != nil || meta == nil {
			return nil, nil, fmt.Errorf("ceph: %s did not answer with the json metadata of %s", c.bin,
				c.claimIntentsHandle())
		}
	}

	own := strings.TrimSuffix(c.claimIntentKey("x"), "x")
	intents := map[string]claimIntent{}

	var unparsed []string

	for key, value := range meta {
		id, ok := strings.CutPrefix(key, own)
		if !ok {
			continue
		}

		var in claimIntent
		if checkTrashEntryID(id) != nil || json.Unmarshal([]byte(value), &in) != nil ||
			in.Claim != c.trashClaimName(id, in.Original) || !knownClaimStep(in.Step) {
			unparsed = append(unparsed, key)

			continue
		}

		intents[id] = in
	}

	return intents, unparsed, nil
}

// claimImageID is the image id of the pool image handle names; an answer that cannot be read is
// could-not-tell.
func (c *Client) claimImageID(ctx context.Context, handle string) (string, error) {
	out, err := c.rbdCmd(ctx, true, "info", handle)
	if err != nil {
		return "", fmt.Errorf("ceph: read the claim %s: %w", handle, err)
	}

	var image struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(trimSpace(out), &image) != nil || image.ID == "" {
		return "", fmt.Errorf("ceph: %s did not say which image the claim %s is", c.bin, handle)
	}

	return image.ID, nil
}

// knownClaimStep says step is one a claim's intent names.
func knownClaimStep(step string) bool {
	switch step {
	case stepRestoring, stepMarking, stepMarked, stepUnmarking, stepReturning:
		return true
	default:
		return false
	}
}
