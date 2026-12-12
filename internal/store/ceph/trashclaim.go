package ceph

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// A BUILDER'S CLONE THE TRASH HOLDS CARRYING ITS CAPTURE GENERATIONS (#1282). A `snap create`
// whose rbd process was killed can still be applied by its OSD after the builder's teardown last
// looked, so the clone reaches the trash carrying a generation, and `trash rm` refuses it with 39
// for ever, as it does one a child reads. The purge settles such an entry, and only one whose
// every snapshot is a capture generation of the user namespace:
//
//   - CLAIMED FIRST, by restoring it by id under a name of this client's own (trashClaimName),
//     once the trash still lists the id under the name the purge was refused for: a restore of
//     one id succeeds once, so a person's `trash restore` or another node's purge racing it
//     takes the entry instead, and this purge then does nothing (measured on the reference node,
//     Ceph 20.2.0, 2026-12-03: a second restore of the id exits 2, one onto a name the pool
//     holds exits 17 and leaves the entry in the trash);
//   - MARKED ACTIVE at once (claimActiveKey), the mark recovery adopts a claim by and the only
//     one: it is taken off before the claim goes back to the trash, so a person's restore of a
//     returned claim, whose name is still a claim's, is never adopted;
//   - checked again on the claim, by name (`snap ls --all`), with no child of any snapshot
//     (`children --all`): `snap rm` of a snapshot a clone-v2 child reads does not refuse, it
//     moves the snapshot to the trash namespace and exits 0 (the same measurement), so a child
//     is asked about before anything is removed;
//   - each generation removed by its exact name, the claim found carrying none, unmarked and
//     moved back to the trash, where the purge deletes it by the id the restore and the move
//     keep.
//
// NO RENAME: a claim goes back to the trash under its claim's name, which encodes the name the
// entry had, so the purge can settle it again (settleableName) and the builder's teardown still
// finds it there (trashMayHold, claimCarries). A positive refusal (another namespace, a name outside the grammar,
// a child) returns it untouched and is reported; an answer that cannot be read leaves it in the
// pool, marked, for this client's next pass to finish (finishOwnTrashClaims), as it finishes one
// a crash left; a claim of this client's in the pool with no mark and no intent (a person's
// restore, or one a billet before #1443 left) is said once and left for a person. Each step's
// intent is recorded before it is taken (claimintent.go), and a half-done claim is finished or
// refused by it.

// trashClaimPrefix begins every name a purge restores a trash entry under.
const trashClaimPrefix = "billet-trashclaim-"

// claimActiveKey is the image metadata a claim carries while its client works on it, its value
// claimActivePrefix and the token of the one write that set it.
const claimActiveKey = "billet.trash-claim"

// claimActivePrefix begins every value of a claim's mark.
const claimActivePrefix = "active"

// isClaimMark reports whether value marks a claim active, whichever write set it.
func isClaimMark(value string) bool {
	return value == claimActivePrefix || strings.HasPrefix(value, claimActivePrefix+":")
}

// claimer is the identity a client claims trash entries under: its claim owner, else its map
// owner, else none, and then it claims nothing.
func (c *Client) claimer() string {
	if c.claimOwner != "" {
		return c.claimOwner
	}

	return c.owner
}

// trashClaimTag is this client's part of a claim's name: a tag of its claimer, so a client
// finishes only its own claims.
func (c *Client) trashClaimTag() string {
	sum := sha256.Sum256([]byte(c.claimer()))

	return trashClaimPrefix + hex.EncodeToString(sum[:8]) + "-"
}

// trashClaimName is the name this client restores the trash entry id, named original, under: its
// tag, the id, and the original name.
func (c *Client) trashClaimName(id, original string) string {
	return c.trashClaimTag() + id + "." + original
}

// parseTrashClaim reads any client's claim name: its tag, the trash id it holds and the name the
// entry had, which must be a builder's clone, as only such an entry is ever claimed.
func parseTrashClaim(name string) (string, string, string, bool) {
	rest, ok := strings.CutPrefix(name, trashClaimPrefix)
	if !ok {
		return "", "", "", false
	}

	tag, rest, ok := strings.Cut(rest, "-")
	if !ok || len(tag) != 16 || strings.ToLower(tag) != tag {
		return "", "", "", false
	}

	if _, err := hex.DecodeString(tag); err != nil {
		return "", "", "", false
	}

	id, original, ok := strings.Cut(rest, ".")

	return tag, id, original, ok && checkTrashEntryID(id) == nil && checkBuilderClone(original) == nil
}

// ownTrashClaim reads one of this client's claim names.
func (c *Client) ownTrashClaim(name string) (string, string, bool) {
	tag, id, original, ok := parseTrashClaim(name)

	return id, original, ok && trashClaimPrefix+tag+"-" == c.trashClaimTag()
}

// settleableName is the builder's clone a trash entry named name is, or was before a claim of it
// went back to the trash: what the purge settles.
func settleableName(name string) (string, bool) {
	if checkBuilderClone(name) == nil {
		return name, true
	}

	_, _, original, ok := parseTrashClaim(name)

	return original, ok
}

// claimCarries reports whether any purge's claim of the clone name in the pool listing images
// carries generation, by each claim's own listing: a claim that no longer carries it (one a
// return cut short left, unmarked) holds nothing of it. A listing that cannot be read is
// could-not-tell.
func (c *Client) claimCarries(ctx context.Context, images []string, name, generation string) (bool, error) {
	for _, image := range images {
		if _, _, of, ok := parseTrashClaim(image); !ok || of != name {
			continue
		}

		snaps, err := c.claimSnapshots(ctx, c.cfg.CachePool+"/"+image)
		if err != nil {
			return false, err
		}

		// ANY SNAPSHOT OF ANOTHER NAMESPACE MAY BE IT: one a child reads is moved to the trash
		// namespace under a name of Ceph's own, keeping the generation's only as its original.
		if slices.ContainsFunc(snaps, func(s claimSnapshot) bool {
			return s.Name == generation || s.Namespace.Type != "user"
		}) {
			return true, nil
		}
	}

	return false, nil
}

// checkTrashEntryID refuses an id that could be read as something other than one trash entry.
func checkTrashEntryID(id string) error {
	if id == "" || strings.ContainsAny(id, "/@.") || strings.HasPrefix(id, "-") || strings.TrimSpace(id) != id {
		return fmt.Errorf("ceph: %q is not a trash entry's id", bounded(id))
	}

	return nil
}

// claimSnapshot is one snapshot `rbd snap ls --all` lists, with its namespace.
type claimSnapshot struct {
	Name      string `json:"name"`
	Namespace struct {
		Type string `json:"type"`
	} `json:"namespace"`
}

// claimSnapshots lists every snapshot of an image in any namespace, by the given selector
// (a handle, or `-p <pool> --image-id <id>` for a trash entry). An answer this cannot read
// whole is an error.
func (c *Client) claimSnapshots(ctx context.Context, selector ...string) ([]claimSnapshot, error) {
	out, err := c.rbdCmd(ctx, true, append([]string{"snap", "ls", "--all"}, selector...)...)
	if err != nil {
		return nil, fmt.Errorf("ceph: list the snapshots of %s: %w", strings.Join(selector, " "), err)
	}

	var snaps []*claimSnapshot
	if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil ||
		slices.ContainsFunc(snaps, func(s *claimSnapshot) bool { return s == nil || s.Name == "" }) {
		return nil, fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin,
			strings.Join(selector, " "))
	}

	listed := make([]claimSnapshot, 0, len(snaps))
	for _, s := range snaps {
		listed = append(listed, *s)
	}

	return listed, nil
}

// errNotACapture is a snapshot a claim may not remove: another namespace, a name outside the
// capture grammar, or a child reading it. A positive refusal, which returns the claim untouched.
var errNotACapture = errors.New("left for a person")

// errClaimForAPerson is a claim of this client's that it may not finish: one that is not the
// entry it names, or one in the pool with no active mark. Said once, then left.
var errClaimForAPerson = errors.New("left for a person to settle")

// captureGenerationsOnly refuses a snapshot that is not a capture generation of the user
// namespace.
func captureGenerationsOnly(where string, snaps []claimSnapshot) error {
	for _, s := range snaps {
		if s.Namespace.Type != "user" || checkCaptureGeneration(s.Name) != nil {
			return fmt.Errorf("ceph: %s carries %s in the %q namespace, which is not a capture's generation, so "+
				"it is %w", where, bounded(s.Name), bounded(s.Namespace.Type), errNotACapture)
		}
	}

	return nil
}

// settleCarriedGenerations settles the trash entry id, listed as name (a builder's clone, or a
// claim of one a pass returned), which `trash rm` refused with 39: true once its claim carries
// no generation and is back in the trash for `trash rm`; false with no error when it carries none
// (a child holds it, as before), another took it first, it is no longer listed as name, or this
// client has no claimer.
func (c *Client) settleCarriedGenerations(ctx context.Context, name, id string) (bool, error) {
	if c.claimer() == "" {
		return false, nil
	}

	original, ok := settleableName(name)
	if !ok {
		return false, fmt.Errorf("ceph: %s is not a builder's clone or a claim of one", bounded(name))
	}

	if err := checkTrashEntryID(id); err != nil {
		return false, err
	}

	// NOT WHILE THIS PASS'S RECOVERY COULD NOT TELL ITS INTENTS (#1443): a claim taken now would
	// write over an intent a person must read, or make an intents image that was missing.
	if c.intentsHeld.holds(id) {
		return false, fmt.Errorf("ceph: the trash entry %s is not claimed while its claims' intents cannot be told",
			bounded(id))
	}

	// A RETURNED CLAIM'S NAME ENCODES THE ENTRY IT WAS: listed for another id, it is another
	// image under that name, a person's.
	if checkBuilderClone(name) != nil {
		if _, claimed, _, _ := parseTrashClaim(name); claimed != id {
			return false, fmt.Errorf("ceph: %s is listed for the trash entry %s, not the one its name says, so it "+
				"is %w", bounded(name), bounded(id), errNotACapture)
		}
	}

	pool := c.cfg.CachePool

	snaps, err := c.claimSnapshots(ctx, "-p", pool, "--image-id", id)
	if err != nil || len(snaps) == 0 {
		return false, err
	}

	if err := c.capturesOnly(ctx, name, id, snaps); err != nil {
		return false, err
	}

	// STILL THE ENTRY THE PURGE WAS REFUSED FOR, by the name it is listed under now: one a person
	// restored and trashed again under another name is theirs.
	entries, err := c.trashEntries(ctx)
	if err != nil {
		return false, err
	}

	if !slices.Contains(entries, cacheTrashImage{ID: id, Name: name}) {
		return false, nil
	}

	claim := c.trashClaimName(id, original)
	handle := pool + "/" + claim

	// A CLAIM THAT MAY HAVE LANDED IS ONE TO FINISH, so the next pass looks for it whatever
	// this one learns.

	// NO CLAIM STARTED ONCE THE PASS HAS ENDED.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// THE RESTORE AND ITS MARK AS ONE PAIR, on contexts of their own: a pass that ends between
	// them would leave a claim with no mark, which recovery leaves for a person.
	pair := context.WithoutCancel(ctx)

	// ITS INTENT FIRST (#1443): a claim whose intent could not be written is not taken, and one
	// whose restore is killed partway is resolved by it, from the name the trash listed it under.
	intent := claimIntent{Claim: claim, Original: original, From: name}

	intent.Step = stepRestoring
	if err := c.recordClaimIntent(pair, id, intent); err != nil {
		return false, err
	}

	err = c.rbdCmdWithin(pair, PurgeTimeout, "trash", "restore", "-p", pool, "--image-id", id, "--image", claim)

	switch {
	case exitedWith(err, enoent):
		// ANOTHER RESTORE TOOK IT: a person's, or another node's purge. Its intent goes; one that
		// cannot be forgotten is resolved by recovery by where the entry is.
		return false, c.forgetClaimIntent(pair, id)
	case err != nil:
		return false, fmt.Errorf("ceph: claim %s (%s/%s) from the trash: %w", name, pool, id, err)
	}

	c.intentKeys.markRestored(id)

	// MARKED BEFORE ANYTHING ELSE, AT MOST ONE WRITE, with a bound of its own after the restore's.
	// A write that answered an error is never sent again: it may land late, after a later unmark,
	// and a marked claim a person restores from the trash would be taken for this client's. It is
	// read back instead, which cannot land late, and proves only its own token. A mark the image
	// already carries is not written over, so nothing of this attempt is left to land. Otherwise
	// the claim stays in the pool, where recovery finishes it if it is marked and says it if it
	// is not.
	if err := c.markClaim(pair, handle, id, intent); err != nil {
		return false, fmt.Errorf("ceph: mark the claim %s, which stays in the pool: %w", handle, err)
	}

	if err := c.finishTrashClaim(ctx, claim, id); err != nil {
		return false, err
	}

	return true, nil
}

// finishTrashClaim removes the capture generations the marked claim of the trash entry id carries,
// and returns it to the trash. A positive refusal returns it untouched; an answer that cannot be
// read leaves it in the pool, marked, for the next pass. nil only once it is back in the trash
// carrying none.
func (c *Client) finishTrashClaim(ctx context.Context, claim, id string) error {
	handle := c.cfg.CachePool + "/" + claim

	// THE CLAIM IS THE ENTRY IT WAS RESTORED FROM, by the id the restore keeps; an answer that
	// cannot be read is could-not-tell, and only a different id is another image.
	imageID, err := c.claimImageID(ctx, handle)
	if err != nil {
		return err
	}

	if imageID != id {
		return fmt.Errorf("ceph: the claim %s is not the trash entry %s, so it is %w", handle, bounded(id),
			errClaimForAPerson)
	}

	snaps, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return err
	}

	if err := c.capturesOnly(ctx, handle, id, snaps); err != nil {
		return errors.Join(err, c.returnToTrash(ctx, handle, id))
	}

	// NO CHILD OF ANY: `snap rm` of a snapshot a child reads moves it to the trash namespace
	// rather than refusing, so a child is asked about before anything is removed.
	for _, s := range snaps {
		out, err := c.rbdCmd(ctx, true, "children", "--all", handle+"@"+s.Name)
		if err != nil {
			return fmt.Errorf("ceph: list the children of %s@%s: %w", handle, s.Name, err)
		}

		var children []json.RawMessage
		if json.Unmarshal(trimSpace(out), &children) != nil || children == nil {
			return fmt.Errorf("ceph: %s did not answer with a json list of the children of %s@%s", c.bin, handle,
				s.Name)
		}

		if len(children) != 0 {
			return errors.Join(fmt.Errorf("ceph: %s@%s has %d children, so it is %w", handle, s.Name,
				len(children), errNotACapture), c.returnToTrash(ctx, handle, id))
		}
	}

	// EACH BY ITS EXACT NAME; one already gone, by rbd's exit status, is proved by the listing
	// below.
	for _, s := range snaps {
		if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "rm", handle+"@"+s.Name)...); err != nil &&
			!exitedWith(err, enoent) {
			return fmt.Errorf("ceph: remove %s@%s: %w", handle, s.Name, err)
		}
	}

	// CARRYING NONE, ON THE CLAIM'S OWN LISTING: anything else (a snapshot moved to the trash
	// namespace by a child that came since) returns it untouched.
	left, err := c.claimSnapshots(ctx, handle)
	if err != nil {
		return err
	}

	if len(left) != 0 {
		return errors.Join(fmt.Errorf("ceph: %s still carries %d snapshots after its generations' removal, so "+
			"it is %w", handle, len(left), errNotACapture), c.returnToTrash(ctx, handle, id))
	}

	return c.returnToTrash(ctx, handle, id)
}

// markClaim proves a claim marked active: a mark it already carries, which a claim of it carried
// into the trash and which has landed, or one write of a token of this attempt's own, read back if
// it answered an error and proved only by that token. A write that never started (ErrNotStarted)
// reached no cluster and is started again; one that started and answered an error may still land,
// and is never sent again.
//
// NOTHING IS WRITTEN UNTIL THE MARK IS READ: a claim carrying one a read could not show would be
// finished by recovery under it while this attempt's write is still on its way, and that write
// could land after its unmark. The read is asked up to claimMarkReads times, since a read cannot
// land late; a claim it never reads is written nothing and keeps whatever mark it carries, so
// recovery finishes it if it is marked and leaves it for a person if it is not.
func (c *Client) markClaim(ctx context.Context, handle, id string, intent claimIntent) error {
	var (
		mark string
		err  error
	)

	for range claimMarkReads {
		if mark, err = c.claimMark(ctx, handle); err == nil {
			break
		}
	}

	if err != nil {
		return err
	}

	if isClaimMark(mark) {
		intent.Step, intent.Token = stepMarked, mark

		return c.recordClaimIntent(ctx, id, intent)
	}

	token := claimActivePrefix + ":" + rand.Text()

	return c.writeClaimMark(ctx, handle, id, intent, token)
}

// writeClaimMark writes token as the claim's mark, its intent recorded first with the token, so
// only this token can land late and recovery may write it again; proved by its own read-back.
func (c *Client) writeClaimMark(ctx context.Context, handle, id string, intent claimIntent, token string) error {
	intent.Step, intent.Token = stepMarking, token
	if err := c.recordClaimIntent(ctx, id, intent); err != nil {
		return err
	}

	var err error

	// SENT AGAIN ONLY WHEN IT NEVER STARTED (#1443): a write that reached no cluster cannot land
	// late, where one killed at its bound may.
	for range claimMarkWrites {
		_, err = c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", handle, claimActiveKey, token)...)
		if !errors.Is(err, ErrNotStarted) {
			break
		}
	}

	if err != nil {
		mark, readErr := c.claimMark(ctx, handle)
		if readErr != nil || mark != token {
			return errors.Join(err, readErr)
		}
	}

	intent.Step = stepMarked

	return c.recordClaimIntent(ctx, id, intent)
}

// claimMarkReads is how many times a claim's mark is read before it is marked, and
// claimMarkWrites how many times its write is started when it never starts.
const (
	claimMarkReads  = 3
	claimMarkWrites = 3
)

// returnToTrash takes a claim's active mark off and moves it to the trash under its claim's name.
// THE MARK FIRST, so nothing a person restores from the trash carries it.
//
// AS ONE PAIR, on a context of its own. A move that fails is said, and the claim is not marked
// again: the move may have landed, and a person's restore of it would then carry the mark.
func (c *Client) returnToTrash(ctx context.Context, handle, id string) error {
	pair := context.WithoutCancel(ctx)
	claim := strings.TrimPrefix(handle, c.cfg.CachePool+"/")
	_, original, _ := c.ownTrashClaim(claim)
	intent := claimIntent{Claim: claim, Original: original}

	intent.Step = stepUnmarking
	if err := c.recordClaimIntent(pair, id, intent); err != nil {
		return err
	}

	if _, err := c.rbdCmd(pair, false, noBlocklist("image-meta", "remove", handle, claimActiveKey)...); err != nil {
		return fmt.Errorf("ceph: unmark the claim %s: %w", handle, err)
	}

	return c.moveClaimBack(pair, handle, id, intent)
}

// moveClaimBack moves an unmarked claim back to the trash, its intent recorded first, and forgets
// the intent on the move's success, its proof: an intent kept past it would take a person's later
// restore of the claim for a move cut short. One that cannot be forgotten is recorded returned,
// which recovery never moves again.
func (c *Client) moveClaimBack(ctx context.Context, handle, id string, intent claimIntent) error {
	intent.Step = stepReturning
	if err := c.recordClaimIntent(ctx, id, intent); err != nil {
		return err
	}

	if err := c.rbdCmdWithin(ctx, PurgeTimeout, noBlocklist("trash", "mv", handle)...); err != nil {
		return fmt.Errorf("ceph: move the claim %s back to the trash, which its intent resolves: %w", handle, err)
	}

	forgetErr := c.forgetClaimIntent(ctx, id)
	if forgetErr == nil {
		return nil
	}

	// SETTLED ONCE IT IS RECORDED RETURNED: the purge's delete by its id forgets it.
	intent.Step = stepReturned
	if err := c.recordClaimIntent(ctx, id, intent); err != nil {
		// NEITHER LANDED: this process remembers the move, so a person's restore before a later
		// write lands is not moved again by it.
		c.intentKeys.markMoved(id)

		return errors.Join(forgetErr, err)
	}

	return nil
}

// claimMarked reads whether a claim carries its active mark, from its metadata's whole listing.
func (c *Client) claimMarked(ctx context.Context, handle string) (bool, error) {
	mark, err := c.claimMark(ctx, handle)

	return err == nil && isClaimMark(mark), err
}

// claimMark reads the value of a claim's mark: empty when it carries none.
func (c *Client) claimMark(ctx context.Context, handle string) (string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", handle)
	if err != nil {
		return "", fmt.Errorf("ceph: read the metadata of the claim %s: %w", handle, err)
	}

	// AN ANSWER OF NOTHING, as an image with no metadata may give, is no mark.
	if len(trimSpace(out)) == 0 {
		return "", nil
	}

	var meta map[string]string
	if err := json.Unmarshal(trimSpace(out), &meta); err != nil || meta == nil {
		return "", fmt.Errorf("ceph: %s did not answer with the json metadata of the claim %s", c.bin, handle)
	}

	return meta[claimActiveKey], nil
}

// finishOwnTrashClaims finishes the marked claims this client's purge left in the pool, as a crash
// or an answer that could not be read leaves them. A claim name is this client's own, so no other
// client finishes it; one with no mark, or that is not its entry, is said once and left.
func (c *Client) finishOwnTrashClaims(ctx context.Context) []error {
	// EVERY PASS, NOT ONLY WHILE A CLAIM OF THIS CLIENT'S IS UNSETTLED (#1443): a person's restore
	// of a claim this client returned is found on the pass after it, not at its next claim.
	if c.claimer() == "" {
		c.intentsHeld.set(false, nil)

		return nil
	}

	// HELD UNTIL THIS PASS TELLS: every claim, until its intents are read.
	c.intentsHeld.set(true, nil)

	names, err := c.cacheImages(ctx)
	if err != nil {
		return []error{err}
	}

	// ITS INTENTS FIRST (#1443). Unreadable holds every claim of this client's; missing holds
	// them while one is in the pool, and is no intents only while none is.
	intents, unparsed, err := c.readClaimIntents(ctx)

	switch {
	case errors.Is(err, errIntentsMissing) && slices.ContainsFunc(names, func(n string) bool {
		_, _, own := c.ownTrashClaim(n)

		return own
	}):
		return []error{fmt.Errorf("%w, while a claim of this client's is in the pool, so whether it is half done "+
			"cannot be told and every claim is held; a person who knows no claim's intent was recorded creates "+
			"it (rbd create %s --size 1) and its claims are then finished by their marks", err,
			c.claimIntentsHandle())}
	case errors.Is(err, errIntentsMissing):
		intents = nil
	case err != nil:
		return []error{fmt.Errorf("%w; every claim of this client's is held", err)}
	}

	var (
		failures []error
		reported = map[string]bool{}
	)

	// AN INTENT THAT DOES NOT PARSE IS SAID FOR A PERSON, ONCE, and its claim is held.
	held := map[string]bool{}

	for _, key := range unparsed {
		id := intentKeyID(key)
		held[id] = true
		reported["intent:"+key] = true

		if !c.claimsReported["intent:"+key] {
			failures = append(failures, fmt.Errorf("ceph: the trash-claim intent %s does not parse, so its claim is %w",
				bounded(key), errClaimForAPerson))
		}
	}

	var entries []cacheTrashImage

	if len(intents) > 0 {
		if entries, err = c.trashEntries(ctx); err != nil {
			return append(failures, fmt.Errorf("ceph: list the trash its claims' intents are judged by: %w; every "+
				"claim of this client's is held", err))
		}
	}

	handled := map[string]bool{}

	// EVERY INTENT THIS PASS DID NOT RESOLVE holds its id, as one that does not parse does.
	defer func() { c.intentsHeld.set(false, held) }()

	for _, id := range slices.Sorted(maps.Keys(intents)) {
		intent := intents[id]
		handled[intent.Claim] = true

		err := c.resolveClaimIntent(ctx, id, intent, names, entries)
		if err == nil {
			c.trashHeldMu.Lock()
			delete(c.trashHeld, c.cfg.CachePool+"/"+id)
			c.trashHeldMu.Unlock()

			continue
		}

		held[id] = true

		if errors.Is(err, errClaimForAPerson) {
			reported[intent.Claim] = true

			if c.claimsReported[intent.Claim] {
				continue
			}
		}

		failures = append(failures, err)
	}

	// SAID ALREADY, AND STILL IN THE POOL, it stays said, whatever this pass reads of it.
	for _, name := range names {
		if c.claimsReported[name] {
			reported[name] = true
		}
	}

	// A NAME SAID BEFORE AND NO LONGER IN THE POOL IS FORGOTTEN, so a later claim under it is
	// said again if it must be.
	defer func() { c.claimsReported = reported }()

	for _, name := range names {
		id, _, ok := c.ownTrashClaim(name)
		if !ok || handled[name] || held[id] {
			continue
		}

		handle := c.cfg.CachePool + "/" + name

		err := c.finishMarkedClaim(ctx, handle, name, id)
		if err == nil {
			// DUE THIS PASS: the hold a pass that could not finish it set is over.
			c.trashHeldMu.Lock()
			delete(c.trashHeld, c.cfg.CachePool+"/"+id)
			c.trashHeldMu.Unlock()

			continue
		}

		// SAID ONCE: a claim left for a person is asked about every pass, and reported only
		// the first time.
		if errors.Is(err, errClaimForAPerson) {
			reported[name] = true

			if c.claimsReported[name] {
				continue
			}
		}

		failures = append(failures, err)
	}

	return failures
}

// resolveClaimIntent finishes or refuses the half-done claim of the trash entry id by its intent
// (#1443), judged by the pool listing names and the trash listing entries, by the id, never a name
// alone: anything its step does not expect is left for a person.
func (c *Client) resolveClaimIntent(ctx context.Context, id string, intent claimIntent, names []string,
	entries []cacheTrashImage,
) error {
	handle := c.cfg.CachePool + "/" + intent.Claim
	inPool := slices.Contains(names, intent.Claim)

	trashed := ""
	for _, e := range entries {
		if e.ID == id {
			trashed = e.Name
		}
	}

	// IN THE POOL UNDER ITS CLAIM'S NAME, IT IS THE ENTRY ONLY BY ITS ID: anything else there is
	// a person's.
	if inPool {
		imageID, err := c.claimImageID(ctx, handle)
		if err != nil {
			return err
		}

		if imageID != id {
			return fmt.Errorf("ceph: the claim %s its intent names is not the trash entry %s, so it is %w", handle,
				bounded(id), errClaimForAPerson)
		}
	}

	switch intent.Step {
	case stepRestoring:
		switch {
		// A RETURNED CLAIM OF THIS CLIENT'S RESTORED UNDER ITS OWN NAME: a person's `trash restore`
		// with no name puts it there too, by the same id, so its being in the pool proves nothing.
		// UNLESS THIS PROCESS SAW ITS OWN RESTORE ANSWER SUCCESS, which only one restore of the id can.
		case inPool && intent.From == intent.Claim && !c.intentKeys.wasRestored(id):
			return fmt.Errorf("ceph: the claim %s, restored from the trash under its own name, may be this "+
				"client's restore or a person's, so it is %w", handle, errClaimForAPerson)
		case !inPool && trashed == "":
			// GONE FROM BOTH: the restore by its id can never land now, and nothing of it is here, by a
			// listing of the pool taken after the trash's.
			names, err := c.cacheImages(ctx)
			if err != nil {
				return err
			}

			if slices.Contains(names, intent.Claim) {
				return fmt.Errorf("ceph: the claim %s came into the pool after its listing; the next pass judges it",
					handle)
			}

			return c.forgetClaimIntent(ctx, id)
		case inPool && trashed == intent.From:
			// HALF LANDED: a restore killed after it named the image in the pool and before it took its
			// entry out of the trash. A move of the name then answers ESTALE and drops the name; the
			// same restore again, by its id to its name, finishes it (both measured on billet-testceph,
			// rbd 20.2.0 against a 20.2.3 cluster, 2026-12-12).
			err := c.rbdCmdWithin(ctx, PurgeTimeout, "trash", "restore", "-p", c.cfg.CachePool, "--image-id", id,
				"--image", intent.Claim)
			if err != nil {
				return fmt.Errorf("ceph: finish the half-landed restore of the claim %s: %w", handle, err)
			}

			c.intentKeys.markRestored(id)

			if err := c.markClaim(ctx, handle, id, intent); err != nil {
				return err
			}

			return c.finishTrashClaim(ctx, intent.Claim, id)
		case inPool:
			// LANDED, AND NO MARK OF THIS CLIENT'S SENT YET: marked now, then finished.
			if err := c.markClaim(ctx, handle, id, intent); err != nil {
				return err
			}

			return c.finishTrashClaim(ctx, intent.Claim, id)
		case trashed == intent.From:
			// NOT LANDED, OR KILLED WHILE CEPH MARKED IT RESTORING: restored again by its id, to its
			// recorded name, from the name it was claimed under.
			err := c.rbdCmdWithin(ctx, PurgeTimeout, "trash", "restore", "-p", c.cfg.CachePool, "--image-id", id,
				"--image", intent.Claim)

			switch {
			case exitedWith(err, enoent):
				// ANOTHER RESTORE TOOK IT, OR THE KILLED ONE LANDED SINCE THE LISTING: the pool says
				// which, by the claim's name and its id.
				return c.restoredMeanwhile(ctx, handle, id, intent)
			case err != nil:
				return fmt.Errorf("ceph: restore again the claim %s its intent names: %w", handle, err)
			}

			c.intentKeys.markRestored(id)

			if err := c.markClaim(ctx, handle, id, intent); err != nil {
				return err
			}

			return c.finishTrashClaim(ctx, intent.Claim, id)
		}
	case stepMarking:
		if inPool {
			mark, err := c.claimMark(ctx, handle)
			if err != nil {
				return err
			}

			switch mark {
			case intent.Token:
				intent.Step = stepMarked
				if err := c.recordClaimIntent(ctx, id, intent); err != nil {
					return err
				}

				return c.finishTrashClaim(ctx, intent.Claim, id)
			case "":
				// ONLY THIS INTENT'S TOKEN COULD LAND, so writing it again is no second writer, once
				// the first has had its grace to land.
				if age := c.now().Sub(intent.At); age < claimMarkLateGrace {
					return fmt.Errorf("ceph: the claim %s's mark, recorded %s ago, is written again only once %s "+
						"has passed", handle, age.Round(time.Second), claimMarkLateGrace)
				}

				if err := c.writeClaimMark(ctx, handle, id, intent, intent.Token); err != nil {
					return err
				}

				return c.finishTrashClaim(ctx, intent.Claim, id)
			}
		}
	case stepMarked:
		switch {
		case inPool:
			return c.finishMarkedClaim(ctx, handle, intent.Claim, id)
		case trashed == intent.Claim:
			return c.forgetClaimIntent(ctx, id)
		}
	case stepUnmarking, stepReturning:
		if inPool && c.intentKeys.wasMoved(id) {
			return fmt.Errorf("ceph: the claim %s, moved back by this process, is in the pool again, a person's "+
				"restore, so it is %w", handle, errClaimForAPerson)
		}

		// IN THE POOL AND THE TRASH AT ONCE. A move back killed before it dropped the name leaves its
		// entry moving with the name still the entry's (measured 2026-11-15, resumeTrashMove): recorded
		// returned, so the purge finishes it only on `trash rm`'s answer that it is moving (117), which a
		// person's half-landed restore (16) never gives. Before its move, unmarking, it is a person's.
		if inPool && trashed == intent.Claim {
			if intent.Step == stepReturning {
				intent.Step = stepReturned

				return c.recordClaimIntent(ctx, id, intent)
			}

			return fmt.Errorf("ceph: the claim %s is listed in the pool and the trash at once before its move, so "+
				"it is %w", handle, errClaimForAPerson)
		}
	}

	switch intent.Step {
	case stepUnmarking:
		switch {
		case inPool:
			marked, err := c.claimMarked(ctx, handle)
			if err != nil {
				return err
			}

			if marked {
				return c.returnToTrash(ctx, handle, id)
			}

			return c.moveClaimBack(ctx, handle, id, intent)
		case trashed == intent.Claim:
			return c.forgetClaimIntent(ctx, id)
		}
	case stepReturned:
		// MOVED: back in the pool, it is a person's restore; in the trash, kept for the purge, which
		// finishes a move left pending and deletes it by its id; gone from both, spent.
		switch {
		case trashed == intent.Claim:
			return nil
		case !inPool:
			return c.forgetClaimIntent(ctx, id)
		}
	case stepReturning:
		switch {
		case inPool:
			marked, err := c.claimMarked(ctx, handle)
			if err != nil {
				return err
			}

			// A MARK ON A CLAIM BEING RETURNED IS NONE OF THIS INTENT'S.
			if !marked {
				return c.moveClaimBack(ctx, handle, id, intent)
			}
		case trashed == intent.Claim:
			// THE MOVE LANDED, PERHAPS LEFT PENDING (a killed `trash mv` leaves its entry moving, which
			// `trash rm` refuses): recorded returned, so the purge finishes it and a later restore of it
			// is a person's.
			intent.Step = stepReturned

			return c.recordClaimIntent(ctx, id, intent)
		case trashed == "":
			// DELETED FROM THE TRASH BY ITS ID (any purge deletes a returned claim).
			return c.forgetClaimIntent(ctx, id)
		}
	}

	return fmt.Errorf("ceph: the claim %s, recorded %s, is not where its intent expects it (in the pool: %t, in the "+
		"trash as %q), so it is %w", handle, intent.Step, inPool, bounded(trashed), errClaimForAPerson)
}

// restoredMeanwhile settles a restoring intent whose restore again answered ENOENT: the claim in the
// pool under its name with the intent's id is the killed restore landed, and is marked and finished;
// nothing there is another restore's, and the intent is spent. A listing that cannot be read is
// could-not-tell.
func (c *Client) restoredMeanwhile(ctx context.Context, handle, id string, intent claimIntent) error {
	names, err := c.cacheImages(ctx)
	if err != nil {
		return err
	}

	if !slices.Contains(names, intent.Claim) {
		return c.forgetClaimIntent(ctx, id)
	}

	// UNDER THE NAME IT WAS RESTORED FROM, IT MAY BE A PERSON'S RESTORE.
	if intent.From == intent.Claim {
		return fmt.Errorf("ceph: the claim %s, restored from the trash under its own name, may be this client's "+
			"restore or a person's, so it is %w", handle, errClaimForAPerson)
	}

	imageID, err := c.claimImageID(ctx, handle)
	if err != nil {
		return err
	}

	if imageID != id {
		return fmt.Errorf("ceph: the claim %s its intent names is not the trash entry %s, so it is %w", handle,
			bounded(id), errClaimForAPerson)
	}

	if err := c.markClaim(ctx, handle, id, intent); err != nil {
		return err
	}

	return c.finishTrashClaim(ctx, intent.Claim, id)
}

// finishMarkedClaim finishes one of this client's claims in the pool, only while it is marked.
func (c *Client) finishMarkedClaim(ctx context.Context, handle, name, id string) error {
	marked, err := c.claimMarked(ctx, handle)
	if err != nil {
		return err
	}

	if !marked {
		return fmt.Errorf("ceph: %s is in the pool with no active mark (a person's restore, a return cut "+
			"short, or a mark that could not be read or proved at its restore), so it is %w", handle,
			errClaimForAPerson)
	}

	return c.finishTrashClaim(ctx, name, id)
}
