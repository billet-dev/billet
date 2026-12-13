package ceph

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/agentauth"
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

// Remove removes owner's home: its subvolume and its files. Nil only on proof the subvolume
// is gone (subvolumeAbsent): a home already gone is removed, an identity without the cap is
// ErrRemovalUnavailable, and anything else is could-not-tell, after which the home may or may
// not be there.
//
// A KEY STILL AUTHORIZED IS THE CALLER'S TO REFUSE (alloc.BeginHomeRemoval refuses while any
// is owed): `rm` succeeds beside one and leaves its entity, which Revoke can no longer remove,
// since the subvolume it would deauthorize is gone (measured on 20.2.3, 2026-12-13).
func (h *Homes) Remove(ctx context.Context, owner agentauth.Owner) error {
	if err := owner.Validate(); err != nil {
		return err
	}

	name := h.Name(owner)

	_, err := h.cmd(ctx, "fs", "subvolume", "rm", h.cfg.FS, name, "--group_name", h.cfg.Group)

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
