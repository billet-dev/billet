package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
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

// claimIntentPrefix begins every intent's key: then a client's 16-hex tag, a dot, the trash id, a
// dot and the write's sequence, 20 digits. EACH WRITE A KEY OF ITS OWN, never one written over: a
// write killed at its bound may be applied later, and one that landed late under the same key would
// replace a newer step; recovery acts on an id's highest sequence.
const claimIntentPrefix = "billet.claim."

// The steps a claim's intent names, each recorded before it is taken.
const (
	stepRestoring = "restoring"
	stepMarking   = "marking"
	stepMarked    = "marked"
	stepUnmarking = "unmarking"
	stepReturning = "returning"
	// stepReturned is recorded when the move back answered success and its intent could not then be
	// forgotten, or when recovery finds a returning claim's entry in the trash, its move landed and
	// perhaps left pending: one found in the pool again is a person's restore, and the purge finishes
	// a pending move of one by its name before it deletes it.
	stepReturned = "returned"
)

// claimIntent is one claim's recorded intent.
type claimIntent struct {
	Claim    string `json:"claim"`
	Original string `json:"original"`
	// From is the name the trash listed the entry under when it was claimed: its original name, or
	// a claim's that went back to the trash. A restoring intent restores again only from it.
	From  string    `json:"from,omitempty"`
	Step  string    `json:"step"`
	Token string    `json:"token,omitempty"`
	At    time.Time `json:"at"`
}

// intentKeys is what this client knows of its intents' keys: each trash id's keys, and the highest
// sequence it has read or written for it, below which it never writes again.
type intentKeys struct {
	mu   sync.Mutex
	keys map[string]map[string]bool
	seq  map[string]uint64
	// top is the highest sequence read or written for any id, below which no write goes, so a
	// clock stepped back across a restart still writes above every key a read found.
	top uint64
	// moved are the ids whose move back answered success and whose intent could be neither
	// forgotten nor recorded returned: this process never moves them again.
	moved map[string]bool
	// restored are the ids whose restore this process saw exit 0: a restore of one id succeeds
	// once, so the claim it made is this client's whatever name it carries.
	restored map[string]bool
	// steps are each id's newest step this process read or wrote.
	steps map[string]string
}

// setStep records id's newest step.
func (k *intentKeys) setStep(id, step string) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.steps == nil {
		k.steps = map[string]string{}
	}

	k.steps[id] = step
}

// step is id's newest step this process knows, "" for none.
func (k *intentKeys) step(id string) string {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.steps[id]
}

// next is the sequence of the next write for id, after every one known, and remembers its key.
func (k *intentKeys) next(id string, now time.Time, key func(uint64) string) string {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.keys == nil {
		k.keys, k.seq = map[string]map[string]bool{}, map[string]uint64{}
	}

	seq := max(uint64(max(now.UnixNano(), 0)), k.seq[id]+1, k.top+1)
	k.seq[id], k.top = seq, seq

	if k.keys[id] == nil {
		k.keys[id] = map[string]bool{}
	}

	k.keys[id][key(seq)] = true

	return key(seq)
}

// saw records the keys of id a read found, and their highest sequence.
func (k *intentKeys) saw(id string, keys []string, seq uint64) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.keys == nil {
		k.keys, k.seq = map[string]map[string]bool{}, map[string]uint64{}
	}

	if k.keys[id] == nil {
		k.keys[id] = map[string]bool{}
	}

	for _, key := range keys {
		k.keys[id][key] = true
	}

	k.seq[id] = max(k.seq[id], seq)
	k.top = max(k.top, seq)
}

// markMoved records that id's move back answered success with no intent left saying so.
func (k *intentKeys) markMoved(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.moved == nil {
		k.moved = map[string]bool{}
	}

	k.moved[id] = true
}

// markRestored records that this process's restore of id answered success.
func (k *intentKeys) markRestored(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.restored == nil {
		k.restored = map[string]bool{}
	}

	k.restored[id] = true
}

// wasRestored says whether this process's restore of id answered success.
func (k *intentKeys) wasRestored(id string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.restored[id]
}

// wasMoved says whether this process moved id back with no intent left saying so.
func (k *intentKeys) wasMoved(id string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.moved[id]
}

// known is every key of id this client knows.
func (k *intentKeys) known(id string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()

	return slices.Sorted(maps.Keys(k.keys[id]))
}

// gone forgets key of id, once it is proved removed.
func (k *intentKeys) gone(id, key string) {
	k.mu.Lock()
	defer k.mu.Unlock()

	delete(k.keys[id], key)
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

// claimIntentsOwn begins every intent key of this client's.
func (c *Client) claimIntentsOwn() string {
	return claimIntentPrefix + strings.TrimSuffix(strings.TrimPrefix(c.trashClaimTag(), trashClaimPrefix), "-") + "."
}

// claimIntentKey is this client's intent key for the trash entry id at sequence seq.
func (c *Client) claimIntentKey(id string, seq uint64) string {
	return fmt.Sprintf("%s%s.%020d", c.claimIntentsOwn(), id, seq)
}

// parseIntentKey reads the trash id and the sequence of an intent key's part after its owner's
// prefix.
func parseIntentKey(rest string) (string, uint64, bool) {
	id, digits, ok := strings.Cut(rest, ".")
	if !ok || len(digits) != 20 || checkTrashEntryID(id) != nil {
		return id, 0, false
	}

	seq, err := strconv.ParseUint(digits, 10, 64)

	return id, seq, err == nil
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

	key := c.intentKeys.next(id, c.now(), func(seq uint64) string { return c.claimIntentKey(id, seq) })

	if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", c.claimIntentsHandle(), key,
		string(value))...); err != nil {
		c.intentsImageMade.Store(false)

		return fmt.Errorf("ceph: record the intent of the claim of %s: %w", bounded(id), err)
	}

	c.intentsImageMade.Store(true)
	c.intentKeys.setStep(id, intent.Step)

	return nil
}

// forgetClaimIntent removes every key of the trash entry id's intent this client knows; one already
// gone is gone. A key written late, after this, is read by a later pass as a stale intent, which is
// resolved or held by where its claim is.
func (c *Client) forgetClaimIntent(ctx context.Context, id string) error {
	for _, key := range c.intentKeys.known(id) {
		if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "remove", c.claimIntentsHandle(),
			key)...); err != nil && !exitedWith(err, enoent) {
			return fmt.Errorf("ceph: forget the intent of the claim of %s: %w", bounded(id), err)
		}

		c.intentKeys.gone(id, key)
	}

	c.intentKeys.mu.Lock()
	delete(c.intentKeys.moved, id)
	delete(c.intentKeys.restored, id)
	delete(c.intentKeys.steps, id)
	c.intentKeys.mu.Unlock()

	return nil
}

// readClaimIntents reads this client's intents, by trash id, and the keys of its own that do not
// parse as one (a value that is not a record, or a claim name that is not its id's). The image
// not there is errIntentsMissing; an answer that cannot be read whole is an error.
func (c *Client) readClaimIntents(ctx context.Context) (map[string]claimIntent, []string, error) {
	// MISSING ONLY BY ITS EXIT STATUS: rbd's prose can name ENOENT for a keyring it searched
	// before an answer that failed otherwise.
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", c.claimIntentsHandle())
	if exitedWith(err, enoent) {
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

	type read struct {
		keys   []string
		top    uint64
		intent claimIntent
		bad    bool
	}

	byID := map[string]*read{}

	var unparsed []string

	for _, key := range slices.Sorted(maps.Keys(meta)) {
		rest, ok := strings.CutPrefix(key, c.claimIntentsOwn())
		if !ok {
			continue
		}

		id, seq, ok := parseIntentKey(rest)

		r := byID[id]
		if r == nil {
			r = &read{}
			byID[id] = r
		}

		r.keys = append(r.keys, key)

		var in claimIntent
		if !ok || json.Unmarshal([]byte(meta[key]), &in) != nil || !c.intentParses(id, in) {
			unparsed = append(unparsed, key)
			r.bad = true

			continue
		}

		if seq >= r.top {
			r.top, r.intent = seq, in
		}
	}

	intents := map[string]claimIntent{}

	for id, r := range byID {
		c.intentKeys.saw(id, r.keys, r.top)

		// ANY KEY OF AN ID THAT DOES NOT PARSE HOLDS THE ID WHOLE.
		if !r.bad {
			intents[id] = r.intent
			c.intentKeys.setStep(id, r.intent.Step)
		}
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

// intentParses says in is an intent of this client's for the trash entry id: its claim the name it
// gives that id, a step it names, and a restoring intent's trash name one that settles as its
// original.
func (c *Client) intentParses(id string, in claimIntent) bool {
	if checkTrashEntryID(id) != nil || in.Claim != c.trashClaimName(id, in.Original) {
		return false
	}

	switch in.Step {
	case stepRestoring:
		from, ok := settleableName(in.From)

		return ok && from == in.Original
	case stepMarking, stepMarked, stepUnmarking, stepReturning, stepReturned:
		return true
	default:
		return false
	}
}

// intentKeyID is the trash id an intent key names, read without judging it.
func intentKeyID(key string) string {
	_, rest, _ := strings.Cut(strings.TrimPrefix(key, claimIntentPrefix), ".")
	id, _, _ := strings.Cut(rest, ".")

	return id
}
