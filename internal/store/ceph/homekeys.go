package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// homeNameRe is a home's subvolume name, as Name spells one.
var homeNameRe = regexp.MustCompile(`^h[0-9a-f]{32}$`)

// ErrKeysUnlistable is an identity whose caps list no home's keys: one granted them before #1279.
var ErrKeysUnlistable = errors.New("ceph: the provisioning identity's caps do not list a home's keys")

// HomeKey is a key billet's own form names: the compute it was made for and its cephx name.
type HomeKey struct{ Compute, Entity string }

// ListedKeys is what the cluster lists of one home's keys (#1279).
type ListedKeys struct {
	// Where is the place they were listed at, as WhereOf names it.
	Where string
	// Keys are those named exactly as Entity names one for this home, and Foreign every other name:
	// made outside billet, never billet's to revoke.
	Keys    []HomeKey
	Foreign []string
}

// HomeNames is every home the cluster lists in the homes' group, in order. Anything in the group not
// named as a home is (the generations' marker) is left out; whose each home is, its name does not say.
func (h *Homes) HomeNames(ctx context.Context) ([]string, error) {
	out, err := h.cmd(ctx, "fs", "subvolume", "ls", h.cfg.FS, "--group_name", h.cfg.Group)
	if err != nil {
		return nil, fmt.Errorf("ceph: could not list the homes of %s in %s: %w", h.cfg.Group, h.cfg.FS, err)
	}

	var listed []json.RawMessage

	if err := json.Unmarshal(out, &listed); err != nil || listed == nil {
		return nil, fmt.Errorf("ceph: the homes of %s in %s are not what `fs subvolume ls` prints", h.cfg.Group,
			h.cfg.FS)
	}

	names := make([]string, 0, len(listed))

	for _, entry := range listed {
		// AN ENTRY THAT NAMES NO ONE HOME IS A LISTING NOT READ, never one home fewer.
		name, err := oneString(entry, "name")
		if err != nil || name == "" {
			return nil, fmt.Errorf("ceph: the homes of %s in %s are not what `fs subvolume ls` prints", h.cfg.Group,
				h.cfg.FS)
		}

		if homeNameRe.MatchString(name) {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	return names, nil
}

// HomeKeys lists the keys of the home named name, at the one cluster the listing is bound to.
func (h *Homes) HomeKeys(ctx context.Context, name string) (ListedKeys, error) {
	if !homeNameRe.MatchString(name) {
		return ListedKeys{}, errors.New("ceph: a home's keys were asked for by a name no home has")
	}

	ctx, where, err := h.PinWhere(ctx)
	if err != nil {
		return ListedKeys{}, err
	}

	out, err := h.cmd(ctx, "fs", "subvolume", "authorized_list", h.cfg.FS, name, "--group_name", h.cfg.Group)

	switch {
	case exitedWith(err, exitEACCES):
		return ListedKeys{}, fmt.Errorf("%w: `fs subvolume authorized_list` is refused", ErrKeysUnlistable)
	case err != nil:
		return ListedKeys{}, fmt.Errorf("ceph: could not list the home %s's keys: %w", name, err)
	}

	ids, ok := listedKeys(out)
	if !ok {
		return ListedKeys{}, fmt.Errorf("ceph: the home %s's keys were not listed as `authorized_list` lists them",
			name)
	}

	slices.Sort(ids)

	listed := ListedKeys{Where: where}

	for _, id := range ids {
		compute, mine := strings.CutPrefix(id, h.Entity(name, ""))

		switch {
		case mine && computeRe.MatchString(compute):
			listed.Keys = append(listed.Keys, HomeKey{Compute: compute, Entity: id})
		case entityNameRe.MatchString(id):
			listed.Foreign = append(listed.Foreign, id)
		default:
			listed.Foreign = append(listed.Foreign, "(a name billet does not make)")
		}
	}

	return listed, nil
}
