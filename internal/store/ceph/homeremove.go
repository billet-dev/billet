package ceph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/config"
)

// ErrRemovalUnavailable is a provisioning identity whose caps do not include `fs subvolume
// rm` (#1465): a deployment provisioned before removal was, which still makes homes. Its
// homes cannot be removed until the cap is added; nothing else about it is wrong.
var ErrRemovalUnavailable = errors.New("ceph: the homes identity's caps do not include `fs subvolume rm`, so no " +
	"home can be removed; add it to the identity's mgr caps (ceph.ProvisioningCaps, which the host role grants)")

// exitENOTEMPTY is Ceph's errno for a subvolume `rm` refuses for its snapshots.
const exitENOTEMPTY = 39

// removalProbeName is the subvolume a removal's probe names: never a home's (h and 32 hex
// digits, Name), so it never exists, and the answer is the cap's alone.
const removalProbeName = "billet-removal-probe"

// RemovalAvailable is nil when the provisioning identity may remove a home's subvolume:
// its `fs subvolume rm` of a name that cannot exist answers ENOENT. EACCES is
// ErrRemovalUnavailable; anything else is could-not-tell. It names no home.
func (h *Homes) RemovalAvailable(ctx context.Context) error {
	// THE NAME IS READ ABSENT FIRST, so the probe never removes a subvolume that is there,
	// whoever made it.
	if err := h.subvolumeAbsent(ctx, removalProbeName); err != nil {
		return fmt.Errorf("ceph: could not tell whether the homes identity may remove a home, since %s was "+
			"not read absent in %s/%s: %w", removalProbeName, h.cfg.FS, h.cfg.Group, err)
	}

	_, err := h.cmd(ctx, "fs", "subvolume", "rm", h.cfg.FS, removalProbeName, "--group_name", h.cfg.Group)

	switch {
	case err == nil:
		// A NAME NO HOME HAS WAS THERE AND IS NOW REMOVED: the cap is there, and a
		// subvolume billet never makes was in its group.
		return fmt.Errorf("ceph: %s in %s/%s answered a removal it should not have found", removalProbeName,
			h.cfg.FS, h.cfg.Group)
	case exitedWith(err, exitENOENT):
		return nil
	case exitedWith(err, exitEACCES):
		return ErrRemovalUnavailable
	default:
		return fmt.Errorf("ceph: could not tell whether the homes identity may remove a home: %w", err)
	}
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

// Remove removes owner's home of incarnation, its subvolume and its files, and nil only on proof the subvolume
// is gone (subvolumeAbsent). The cluster is asked to remove it only while it answers that incarnation: one
// answering another is ErrHomeGivenSince, and nothing is removed; for an incarnation of "" (a removal admitted
// before incarnations were recorded, or of a home absent when it was admitted) it is asked nothing, and only
// the home's absence is proved. A home already gone is removed, an identity without the cap is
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
func (h *Homes) Remove(ctx context.Context, owner agentauth.Owner, incarnation string,
	ready func(context.Context) (context.Context, context.CancelFunc, error),
) error {
	if err := owner.Validate(); err != nil {
		return err
	}

	if incarnation != "" && !config.CephFSIncarnationValid(incarnation) {
		return fmt.Errorf("ceph: %q is no home's incarnation, so nothing was asked", incarnation)
	}

	name := h.Name(owner)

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
		return fmt.Errorf("ceph: the home %s holds snapshots, which billet never makes, and was not removed: %w",
			name, err)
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
