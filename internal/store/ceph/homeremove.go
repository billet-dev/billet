package ceph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
)

// ErrRemovalUnavailable is a provisioning identity whose caps do not include every command a home's removal and its
// guard need (#1465, #2244): a deployment provisioned before removal was, or before homes were guarded, which still
// makes homes. Its homes cannot be removed until the caps are added; nothing else about it is wrong.
var ErrRemovalUnavailable = errors.New("ceph: the homes identity's caps do not include every command a home's " +
	"removal needs (`fs subvolume rm` and its snapshot and metadata commands), so no home can be removed; add them " +
	"to the identity's mgr caps (ceph.ProvisioningCaps, which the host role grants and `billet check` prints)")

// ErrGuardGone is a removal admitted for a home that held its guard, which finds the guard gone where no run of the
// removal could have deleted it (#2244): something else took the home's protection, and nothing is removed.
var ErrGuardGone = errors.New("ceph: the home's guard, there when its removal was admitted, is gone, and no run " +
	"of the removal deleted it, so nothing was removed")

// exitENOTEMPTY is Ceph's errno for a subvolume `rm` refuses for its snapshots.
const exitENOTEMPTY = 39

// removalProbeName is the subvolume a removal's probe names: never a home's (h and 32 hex
// digits, Name), so it never exists, and the answer is the cap's alone.
const removalProbeName = "billet-removal-probe"

// RemovalAvailable is nil when the provisioning identity may remove a home and keep its guard (#2244): each command
// a removal and a guard run, asked of a name that cannot exist, answers ENOENT. EACCES is ErrRemovalUnavailable,
// naming the command; anything else is could-not-tell. It names no home.
func (h *Homes) RemovalAvailable(ctx context.Context) error {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, _, pinErr := h.PinWhere(ctx)
	if pinErr != nil {
		return pinErr
	}

	// THE NAME IS READ ABSENT FIRST, so the probe never removes a subvolume that is there,
	// whoever made it.
	if err := h.subvolumeAbsent(ctx, removalProbeName); err != nil {
		return fmt.Errorf("ceph: could not tell whether the homes identity may remove a home, since %s was "+
			"not read absent in %s/%s: %w", removalProbeName, h.cfg.FS, h.cfg.Group, err)
	}

	// EACH OF THE GUARD'S AND THE GENERATION'S COMMANDS, then `rm`: on a subvolume that is not there each answers
	// ENOENT with its cap and EACCES without (measured on 20.2.3, 2026-12-19, #2244). The reads first, and `rm`
	// last, so nothing a probe could change is asked before every read was refused or answered absent.
	for _, probe := range []struct {
		what string
		args []string
	}{
		{"fs subvolume metadata get", []string{removalProbeName, homeGenerationKey}},
		{"fs subvolume snapshot ls", []string{removalProbeName}},
		{"fs subvolume authorized_list", []string{removalProbeName}},
		{"fs subvolume snapshot rm", []string{removalProbeName, guardPrefix + "probe"}},
		{"fs subvolume metadata set", []string{removalProbeName, homeGenerationKey, "0000000000000000"}},
		{"fs subvolume snapshot create", []string{removalProbeName, guardPrefix + "probe"}},
		{"fs subvolume rm", []string{removalProbeName}},
	} {
		what := probe.what
		command := append(strings.Fields(what), h.cfg.FS)
		command = append(append(command, probe.args...), "--group_name", h.cfg.Group)

		_, err := h.cmd(ctx, command...)

		switch {
		case err == nil:
			// A NAME NO HOME HAS WAS THERE: the cap is there, and a subvolume billet never makes was in its group.
			return fmt.Errorf("ceph: %s in %s/%s answered `%s`, which it should not have found", removalProbeName,
				h.cfg.FS, h.cfg.Group, what)
		case exitedWith(err, exitENOENT):
		case exitedWith(err, exitEACCES):
			return fmt.Errorf("%w: `%s` is refused", ErrRemovalUnavailable, what)
		default:
			return fmt.Errorf("ceph: could not tell whether the homes identity may run `%s`: %w", what, err)
		}
	}

	return nil
}

// ErrHomeGivenSince is a removal bound to one incarnation of a home whose subvolume answers another: a home
// made since under the same name, which the removal was never asked for (#2278). Nothing is removed.
var ErrHomeGivenSince = errors.New("ceph: the home's subvolume is another incarnation than the one its removal " +
	"was admitted for, so it is a home given since, and nothing was removed")

// ErrRemovalUnbound is a removal that names no incarnation, of a home that is there: admitted before
// incarnations were recorded, or when the home was absent, so nothing says the home there now is the one it was
// asked for, and nothing is removed. An operator abandons it and asks again (#2278).
var ErrRemovalUnbound = errors.New("ceph: the removal names no incarnation of the home, and a home is there, so " +
	"nothing says it is the one the removal was asked for, and nothing was removed")

// Incarnation is owner's home's incarnation (#2278): the uuid `fs subvolume info` ends its path with, which a
// subvolume made again under the same name does not keep, or "" on proof the home is absent
// (subvolumeAbsent). Anything else is could-not-tell. Nothing about the home is changed.
func (h *Homes) Incarnation(ctx context.Context, owner agentauth.Owner) (string, error) {
	if err := owner.Validate(); err != nil {
		return "", err
	}

	return h.incarnation(ctx, h.Name(owner))
}

// State is owner's home as a removal is admitted for it (#2244): its incarnation, "" on proof it is absent; its
// generation; and whether it holds its guard (stateOf). Anything else is could-not-tell. Nothing is changed.
func (h *Homes) State(ctx context.Context, owner agentauth.Owner) (HomeState, error) {
	if err := owner.Validate(); err != nil {
		return HomeState{}, err
	}

	// NO REMOVAL WHERE ANOTHER DEPLOYMENT KEEPS ITS HOMES (#2436), refused before one is admitted.
	if _, err := h.Claimed(ctx); err != nil {
		return HomeState{}, err
	}

	name := h.Name(owner)

	incarnation, err := h.incarnation(ctx, name)
	if err != nil || incarnation == "" {
		return HomeState{}, err
	}

	return h.stateOf(ctx, name, incarnation)
}

// stateOf is name's state while it is incarnation: its generation, and whether it holds the guard named for
// incarnation and no other snapshot (one billet never takes, which `rm` refuses for, is could-not-tell), read
// between two reads of its incarnation, the second proving the others were of it: a generation read absent may be
// a subvolume gone, and it is none only once the home is read again as the same incarnation.
func (h *Homes) stateOf(ctx context.Context, name, incarnation string) (HomeState, error) {
	generation, err := h.generation(ctx, name)
	if err != nil {
		return HomeState{}, err
	}

	// THE MARK AT THE GENERATION READ: one at another is a stale run's, on a home given again since, under its own key.
	mark, err := h.metadata(ctx, name, removingKey(incarnation, generation))
	if err != nil {
		return HomeState{}, err
	}

	removing, err := marked(mark)
	if err != nil {
		return HomeState{}, fmt.Errorf("%w: %s", err, name)
	}

	snapshots, err := h.snapshots(ctx, name)
	if err != nil {
		return HomeState{}, err
	}

	guarded := false

	for _, snapshot := range snapshots {
		if snapshot != guardName(incarnation) {
			return HomeState{}, fmt.Errorf("ceph: the home %s holds a snapshot %q, which billet never takes and "+
				"which keeps it from being removed; nothing was done", name, snapshot)
		}

		guarded = true
	}

	again, err := h.incarnation(ctx, name)

	switch {
	case err != nil:
		return HomeState{}, fmt.Errorf("ceph: whether the home %s stayed one incarnation as it was read could not "+
			"be told: %w", name, err)
	case again != incarnation:
		return HomeState{}, fmt.Errorf("%w: the home %s changed while it was read", ErrHomeGivenSince, name)
	}

	return HomeState{Incarnation: incarnation, Generation: generation, Guarded: guarded, Removing: removing}, nil
}

// incarnation is name's incarnation, or "" on proof it is absent.
func (h *Homes) incarnation(ctx context.Context, name string) (string, error) {
	// THE GROUP FIRST, so an ENOENT below is the subvolume's, never a group gone.
	if err := h.groupThere(ctx); err != nil {
		return "", fmt.Errorf("ceph: could not tell which home %s is: %w", name, err)
	}

	out, err := h.cmd(ctx, "fs", "subvolume", "info", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case exitedWith(err, exitENOENT):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("ceph: could not tell which home %s is: %w", name, err)
	}

	// ITS PATH ALONE, read strictly: a removal is held to the incarnation it names, never to what else a home's
	// info says, which a start converges.
	at, err := oneString(out, "path")
	if err != nil {
		return "", fmt.Errorf("ceph: the home %s's info is not what `fs subvolume info` prints: %w", name, err)
	}

	prefix := "/volumes/" + h.cfg.Group + "/" + name + "/"
	incarnation, under := strings.CutPrefix(at, prefix)

	if !under || path.Clean(at) != at || !config.CephFSIncarnationValid(incarnation) {
		return "", fmt.Errorf("ceph: the home %s's path is not its group's, its name's and one incarnation's", name)
	}

	return incarnation, nil
}

// Remove removes owner's home as it was admitted, its subvolume and its files, and nil only on proof the subvolume
// is gone (subvolumeAbsent). The cluster is asked to remove it only while it is that incarnation and generation:
// another is ErrHomeGivenSince, and nothing is removed; for an incarnation of "" (a removal admitted before
// incarnations were recorded, or of a home absent when it was admitted) it is asked nothing, and only the home's
// absence is proved.
//
// THE GUARD (#2244): a home admitted holding its guard is removed by deleting that guard, the one named for its
// admitted incarnation, and then asking `rm`, so a removal that asks after the home was made again names a guard
// that home does not hold and its `rm` is refused by the cluster. Under ready, and before anything is deleted, the
// run marks the home as being removed by removal at its admitted generation, under its incarnation's own key
// (removingKey), reads it again as that incarnation at that generation, and only then deletes the guard
// (markAndUnguard); Ensure gives no home holding that mark, so a run whose host stops between the guard's delete and
// `rm`, its removal abandoned meanwhile, never finds the home given again without its guard; and ready is asked
// again just before `rm`. A mark answered ENOENT is the home gone: nothing destructive is asked, and its absence is
// proved. A guard admitted and gone is ErrGuardGone unless the home holds its incarnation's mark at its generation,
// which only a run of a removal sets before it deletes a guard; a guard there that the removal was not admitted
// with, or any other snapshot, is could-not-tell, and nothing is removed. A home admitted without a guard (made
// before guards were, or by an identity without the caps) is protected by its incarnation and generation, read
// before and after the mark, by the mark, and by `rm` refusing any snapshot. A home already gone is removed, an
// identity without the cap is
// ErrRemovalUnavailable, and anything else is could-not-tell, after which the home may or may not be there.
//
// BETWEEN THE READ AND THE ASK, nothing makes a home under the name: a start records the key it would be given
// before it makes the home, and none is recorded while a removal is open (alloc.RecordComputeHome), nor a
// removal admitted while one is owed. `rm` itself names no incarnation.
//
// READY IS ASKED LAST, after the incarnation is read and before `rm` is sent or the home's absence answered, and
// `rm` and its proof run under the context it answers: a caller whose right to remove can lapse while the cluster is read (a run's claim, a host
// that slept) checks it there, after every answer and before the one command that destroys, and nothing is asked
// when it refuses.
//
// A KEY STILL AUTHORIZED IS THE CALLER'S TO REFUSE (alloc.BeginHomeRemoval refuses while any
// is owed): `rm` succeeds beside one and leaves its entity, which Revoke can no longer remove,
// since the subvolume it would deauthorize is gone (measured on 20.2.3, 2026-12-13).
func (h *Homes) Remove(ctx context.Context, owner agentauth.Owner, admitted HomeState, removal string,
	ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	if err := owner.Validate(); err != nil {
		return err
	}

	if err := admitted.Validate(); err != nil {
		return fmt.Errorf("%w, so nothing was asked", err)
	}

	if !removalIDRe.MatchString(removal) {
		return fmt.Errorf("ceph: %q is no removal's id, so nothing was asked", removal)
	}

	incarnation := admitted.Incarnation

	name := h.Name(owner)

	// ONE CLUSTER FOR EVERY STEP (#2369): the home read, marked and removed where the removal began, its caller
	// holding that place to the one the removal was admitted at.
	ctx, _, err := h.PinWhere(ctx)
	if err != nil {
		return err
	}

	if _, err := h.Claimed(ctx); err != nil {
		return err
	}

	found, err := h.incarnation(ctx, name)

	switch {
	case err != nil:
		return err
	case found == "":
		// ITS ABSENCE ANSWERED ONLY ON READY'S WORD TOO: a caller whose right lapsed while the cluster was read
		// records nothing of it.
		_, done, err := ready(ctx)
		if err != nil {
			return err
		}

		done()

		return nil
	case incarnation == "":
		return fmt.Errorf("%w: the home %s is there", ErrRemovalUnbound, name)
	case found != incarnation:
		return fmt.Errorf("%w: the home %s is %s now", ErrHomeGivenSince, name, found)
	}

	now, err := h.stateOf(ctx, name, incarnation)

	switch {
	case err != nil:
		return err
	case now.Generation != admitted.Generation:
		return fmt.Errorf("%w: the home %s was given again since, its generation moved", ErrHomeGivenSince, name)
	case now.Guarded && !admitted.Guarded:
		return fmt.Errorf("ceph: the home %s holds a guard its removal was not admitted with, so nothing was "+
			"removed", name)
	case admitted.Guarded && !now.Guarded && !now.Removing:
		return fmt.Errorf("%w: the home %s", ErrGuardGone, name)
	}

	// R4.
	markCtx, markDone, err := ready(ctx)
	if err != nil {
		return err
	}

	gone, err := h.markAndUnguard(markCtx, name, incarnation, admitted.Generation, removal, now.Guarded)

	markDone()

	switch {
	case err != nil:
		return err
	case gone:
		// THE HOME GONE AS IT WAS MARKED: nothing destructive is asked, and its absence is proved.
		if err := h.subvolumeAbsent(ctx, name); err != nil {
			return fmt.Errorf("ceph: the home %s answered its mark absent and is not proved gone: %w", name, err)
		}

		return nil
	}

	// READY AGAIN, the ledger and the wall clock read afresh, just before the one command that removes the home.
	ctx, done, err := ready(ctx)
	if err != nil {
		return err
	}
	defer done()

	_, err = h.cmd(ctx, "fs", "subvolume", "rm", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case err == nil, exitedWith(err, exitENOENT):
	case exitedWith(err, exitEACCES):
		return ErrRemovalUnavailable
	case exitedWith(err, exitENOTEMPTY):
		// A SNAPSHOT IS THERE once its guard is gone: the home made again since, holding its own, or one taken
		// meanwhile.
		return fmt.Errorf("%w: the home %s (a home made again since, or one billet never takes), and it was not "+
			"removed: %w", ErrHomeHoldsSnapshot, name, err)
	default:
		return fmt.Errorf("ceph: could not tell whether the home %s was removed: %w", name, err)
	}

	if err := h.subvolumeAbsent(ctx, name); err != nil {
		return fmt.Errorf("ceph: could not prove the home %s removed: %w", name, err)
	}

	return nil
}

// oneString is the one string member an answer names: one JSON object whose members include exactly one spelled
// member, a string, and no other spelling of it, with nothing after the object. Go's decoder takes the last of two
// members of one name and matches names without regard to case, so an answer naming two paths, or two fsids, would
// be read as either; this reads it as neither.
func oneString(out []byte, member string) (string, error) {
	// WHOLE UTF-8 FIRST: Go's decoder takes a malformed byte in any string, this member's or another's.
	if !utf8.Valid(out) {
		return "", errors.New("it is not UTF-8")
	}

	dec := json.NewDecoder(bytes.NewReader(out))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return "", errors.New("it is not one JSON object")
	}

	var (
		at    string
		found bool
	)

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return "", errors.New("a member's name could not be read")
		}

		key, ok := tok.(string)
		if !ok {
			return "", errors.New("a member's name is not a string")
		}

		switch {
		case key == member && found:
			return "", fmt.Errorf("it names its %s twice", member)
		case key == member:
			value, err := dec.Token()
			if err != nil {
				return "", fmt.Errorf("its %s could not be read", member)
			}

			if at, found = value.(string); !found {
				return "", fmt.Errorf("its %s is not a string", member)
			}
		case strings.EqualFold(key, member):
			return "", fmt.Errorf("it names a member %q beside its %s", key, member)
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return "", errors.New("a member's value could not be read")
			}
		}
	}

	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return "", errors.New("its object does not end")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("something follows its object")
	}

	if !found {
		return "", fmt.Errorf("it names no %s", member)
	}

	return at, nil
}

// ErrHomeHoldsKeys is a home the cluster lists keys of as it is about to be removed: none is revoked here, and
// nothing destructive is asked. Each is revoked first, by its compute's proof or by an operator, and the removal
// run again.
var ErrHomeHoldsKeys = errors.New("ceph: the home still has keys the cluster lists, so it was not removed")

// maxListedKeys bounds how many of a home's keys a refusal names.
const maxListedKeys = 8

// holdsNoKey is nil only on the cluster's word that name has no authorized key: `fs subvolume authorized_list`
// exiting 0 with one JSON list of objects, each one auth id to its access level, and the list empty (measured on
// 20.2.3, 2026-12-20: `[]` with none, `[{"<auth id>": "rw"}]` with one). An identity without the cap is
// ErrRemovalUnavailable; anything else, a subvolume gone among it, is could-not-tell.
func (h *Homes) holdsNoKey(ctx context.Context, name string) error {
	out, err := h.cmd(ctx, "fs", "subvolume", "authorized_list", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case exitedWith(err, exitEACCES):
		return fmt.Errorf("%w: `fs subvolume authorized_list` is refused", ErrRemovalUnavailable)
	case err != nil:
		return fmt.Errorf("ceph: could not tell whether the home %s still has keys, so it was not removed: %w", name,
			err)
	}

	ids, ok := listedKeys(out)
	if !ok {
		return fmt.Errorf("ceph: the home %s's keys were not listed as `authorized_list` lists them, so it was not "+
			"removed", name)
	}

	if len(ids) == 0 {
		return nil
	}

	slices.Sort(ids)

	shown := ids[:min(len(ids), maxListedKeys)]
	for i, id := range shown {
		if !entityNameRe.MatchString(id) {
			shown[i] = "(a name billet does not make)"
		}
	}

	more := ""
	if len(ids) > len(shown) {
		more = fmt.Sprintf(" and %d more", len(ids)-len(shown))
	}

	return fmt.Errorf("%w: the home %s has %d (client.%s%s); revoke each (billet's own are revoked once their "+
		"compute is proved gone), then run the removal again", ErrHomeHoldsKeys, name, len(ids),
		strings.Join(shown, ", client."), more)
}

// listedKeys is the auth ids `authorized_list` printed, read through one decoder token by token and refused at the
// first token out of place: valid UTF-8, one JSON list, each entry an object of exactly one member whose value is a
// string, and nothing after the list. A decoder into maps would take a null for a string and fold a member named
// twice into one, and one into strings would take a byte that is no character for the replacement character.
func listedKeys(out []byte) ([]string, bool) {
	if !utf8.Valid(out) {
		return nil, false
	}

	d := json.NewDecoder(bytes.NewReader(out))

	if tok, err := d.Token(); err != nil || tok != json.Delim('[') {
		return nil, false
	}

	ids := []string{}

	for d.More() {
		id, ok := listedKey(d)
		if !ok {
			return nil, false
		}

		ids = append(ids, id)
	}

	if tok, err := d.Token(); err != nil || tok != json.Delim(']') {
		return nil, false
	}

	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}

	return ids, true
}

// listedKey is the next entry's auth id from d: `{`, a name, a string and `}`, each refused as it is read.
func listedKey(d *json.Decoder) (string, bool) {
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return "", false
	}

	tok, err := d.Token()
	if err != nil {
		return "", false
	}

	id, ok := tok.(string)
	if !ok {
		return "", false
	}

	if tok, err := d.Token(); err != nil {
		return "", false
	} else if _, ok := tok.(string); !ok {
		return "", false
	}

	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return "", false
	}

	return id, true
}

// entityNameRe is a cephx id a refusal may name: the characters an auth id billet makes is spelled in, bounded,
// since the listing is the cluster's and anyone with the admin key may have authorized an id of any name.
var entityNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,127}$`)

// ErrHomeHoldsSnapshot is a `rm` the cluster refused for a snapshot the home holds once its guard is gone (ENOTEMPTY):
// the home made again since, holding its own guard, or a snapshot billet never takes. Nothing was removed.
var ErrHomeHoldsSnapshot = errors.New("ceph: the cluster refused to remove the home for a snapshot it holds")

// markAndUnguard is R5 to R7 of a removal (#2244): name, incarnation, marked as being removed by removal at
// generation; read again, still that incarnation at that generation, or nothing more is done; then its guard,
// where it holds one, deleted. gone is the home answering its mark absent, after which nothing is asked.
//
// A STALE RUN'S MARK IS HARMLESS: written on a home given again since, it is at a generation Ensure does not read
// it at; on a home made again, it is under another incarnation's key. Once the mark is there and the generation
// read again unmoved, no start gives the home: Ensure reads the mark at the generation before its move and again
// after it, just before its key.
func (h *Homes) markAndUnguard(ctx context.Context, name, incarnation, generation, removal string,
	guarded bool,
) (bool, error) {
	// R5.
	switch err := h.markRemoving(ctx, name, incarnation, generation, removal); {
	case errors.Is(err, errHomeGone):
		return true, nil
	case err != nil:
		return false, err
	}

	// R6: THE GENERATION, THEN THE INCARNATION, so a generation read absent for a subvolume gone is seen as that.
	moved, err := h.generation(ctx, name)

	var again string
	if err == nil {
		again, err = h.incarnation(ctx, name)
	}

	switch {
	case err != nil:
		return false, fmt.Errorf("ceph: the home %s was marked, and whether it is still the one admitted could not "+
			"be told, so nothing was deleted: %w", name, err)
	case again == "":
		// GONE AS IT WAS READ AGAIN: its absence is proved, and nothing destructive asked.
		return true, nil
	case again != incarnation:
		return false, fmt.Errorf("%w: the home %s changed as it was marked, and nothing was deleted",
			ErrHomeGivenSince, name)
	case moved != generation:
		return false, fmt.Errorf("%w: the home %s was given again as it was marked, and nothing was deleted",
			ErrHomeGivenSince, name)
	}

	// R6.5: NO KEY THE CLUSTER LISTS, read once the home is marked, so no start authorizes one after it. `rm`
	// leaves a key's entity, which keeps its namespace's objects when a home is made again under the name; a key
	// the ledger owes is already refused, and this is the cluster's word for every other.
	if err := h.holdsNoKey(ctx, name); err != nil {
		return false, err
	}

	// R7.
	if guarded {
		return false, h.deleteGuard(ctx, name, incarnation)
	}

	return false, nil
}

// errHomeGone is a mark's set answered ENOENT: the subvolume is not there.
var errHomeGone = errors.New("ceph: the home is not there")

// markRemoving sets name's removingKey for incarnation at generation to removal (#2244); a home not there is
// errHomeGone.
func (h *Homes) markRemoving(ctx context.Context, name, incarnation, generation, removal string) error {
	_, err := h.cmd(ctx, "fs", "subvolume", "metadata", "set", h.cfg.FS, name, removingKey(incarnation, generation),
		removal, "--group_name", h.cfg.Group)

	switch {
	case err == nil:
		return nil
	case exitedWith(err, exitENOENT):
		return errHomeGone
	case exitedWith(err, exitEACCES):
		return fmt.Errorf("%w: `fs subvolume metadata set` is refused", ErrRemovalUnavailable)
	default:
		return fmt.Errorf("ceph: could not tell whether the home %s was marked as being removed, so it was not "+
			"removed: %w", name, err)
	}
}

// deleteGuard deletes the guard named for incarnation from name; one gone already is no failure (#2244).
func (h *Homes) deleteGuard(ctx context.Context, name, incarnation string) error {
	_, err := h.cmd(ctx, "fs", "subvolume", "snapshot", "rm", h.cfg.FS, name, guardName(incarnation),
		"--group_name", h.cfg.Group)

	switch {
	case err == nil, exitedWith(err, exitENOENT):
		return nil
	case exitedWith(err, exitEACCES):
		return fmt.Errorf("%w: `fs subvolume snapshot rm` is refused", ErrRemovalUnavailable)
	default:
		return fmt.Errorf("ceph: could not tell whether the home %s's guard was deleted, so it was not removed: %w",
			name, err)
	}
}
