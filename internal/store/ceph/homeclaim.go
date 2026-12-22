package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/deploymentid"
)

// deploymentMarker begins the name of a deployment's marker in the homes' group (#2436): an empty subvolume,
// mode 0000, named for the deployment's id, to which no key is ever given. It is no home, as the generations'
// marker is none.
//
// NAMED FOR ITS DEPLOYMENT, rather than one marker naming one inside it, because the provisioning identity can
// make a subvolume and cannot write anything once: two control planes that each read no marker would each write
// theirs over the other's. Each makes its own instead, and lists the group after, so of two at once the later
// listing holds both.
const deploymentMarker = "billet-deployment-"

var deploymentMarkerRe = regexp.MustCompile(`^` + deploymentMarker + `([0-9a-f]{32})$`)

// ErrAnotherDeployment is a homes volume and group another deployment's marker is in: nothing is given, removed or
// swept there while it is.
var ErrAnotherDeployment = errors.New("ceph: another deployment keeps its credential homes in this volume and group")

// HomesClaims are the deployments whose markers are in the homes' group.
type HomesClaims struct {
	// Ours says this deployment's is there, and Others are the rest, by their ids.
	Ours   bool
	Others []string
	// homes are the homes there, whosever each is, by their names.
	homes []string
}

// groupNames is every subvolume of the homes' group, in order.
func (h *Homes) groupNames(ctx context.Context) ([]string, error) {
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
		// AN ENTRY THAT NAMES NO ONE SUBVOLUME IS A LISTING NOT READ, never one home fewer.
		name, err := oneString(entry, "name")
		if err != nil || name == "" {
			return nil, fmt.Errorf("ceph: the homes of %s in %s are not what `fs subvolume ls` prints", h.cfg.Group,
				h.cfg.FS)
		}

		names = append(names, name)
	}

	slices.Sort(names)

	return names, nil
}

// Claims reads which deployments' markers are in the homes' group, changing nothing.
func (h *Homes) Claims(ctx context.Context) (HomesClaims, error) {
	names, err := h.groupNames(ctx)
	if err != nil {
		return HomesClaims{}, err
	}

	var claims HomesClaims

	for _, name := range names {
		switch m := deploymentMarkerRe.FindStringSubmatch(name); {
		case m != nil && m[1] == h.deployment:
			claims.Ours = true
		case m != nil:
			claims.Others = append(claims.Others, m[1])
		case strings.HasPrefix(name, deploymentMarker):
			return HomesClaims{}, fmt.Errorf("ceph: %s in the homes' group names no deployment, so whose the group is "+
				"could not be told", name)
		case homeNameRe.MatchString(name):
			claims.homes = append(claims.homes, name)
		}
	}

	return claims, nil
}

// notAnothers is ErrAnotherDeployment where claims holds another's marker, saying what an administrator does about
// it. BILLET NEVER REMOVES ANOTHER'S MARKER: nothing the cluster answers says whether that deployment still runs.
func (h *Homes) notAnothers(claims HomesClaims) error {
	if len(claims.Others) == 0 {
		return nil
	}

	remove := make([]string, 0, len(claims.Others))
	for _, id := range claims.Others {
		remove = append(remove, fmt.Sprintf("`ceph fs subvolume rm %s %s%s --group_name %s`", h.cfg.FS, deploymentMarker,
			id, h.cfg.Group))
	}

	return fmt.Errorf("%w: volume %s, group %s holds the marker of %s, and this deployment is %s; give this one a "+
		"volume of its own, or, only once the other is proved retired for good, remove its marker on a host that "+
		"administers the cluster: %s (docs/operating/credential-homes.md, One volume for each deployment)",
		ErrAnotherDeployment, h.cfg.FS, h.cfg.Group, strings.Join(claims.Others, ", "), h.deployment,
		strings.Join(remove, ", "))
}

// Claimed says whether this deployment's marker is in the homes' group; ErrAnotherDeployment where another's is,
// whether or not this one's is too.
func (h *Homes) Claimed(ctx context.Context) (bool, error) {
	claims, err := h.Claims(ctx)
	if err != nil {
		return false, err
	}

	return claims.Ours, h.notAnothers(claims)
}

// Claim puts this deployment's marker in the homes' group, asking ready just before, where no other's is there and
// every home there is one proved says is this deployment's. A group holding a home that is not proved so is left
// unmarked, which is no error: whose it is could not be told.
//
// LISTED BEFORE, so a deployment configured by mistake with a volume another marked leaves no marker of its own to
// refuse the other by; and LISTED AFTER, so of two that both found none, the later listing holds both.
// NEITHER IS TAKEN BACK where both are: one that already found itself alone would go on under a marker its own
// refused start removed, and the other then find itself alone too.
func (h *Homes) Claim(ctx context.Context, proved func(home string) bool, ready func(context.Context) error) error {
	// THE PREFLIGHT'S ID IS NO DEPLOYMENT'S, and marks nothing.
	if h.deployment == deploymentid.Preflight {
		return errors.New("ceph: a homes client that names no deployment claims no volume")
	}

	ctx, _, err := h.PinWhere(ctx)
	if err != nil {
		return err
	}

	claims, err := h.Claims(ctx)
	if err != nil {
		return err
	}

	if err := h.notAnothers(claims); err != nil {
		return err
	}

	if claims.Ours || slices.ContainsFunc(claims.homes, func(home string) bool { return !proved(home) }) {
		return nil
	}

	if err := ready(ctx); err != nil {
		return err
	}

	if _, err := h.cmd(ctx, "fs", "subvolume", "create", h.cfg.FS, deploymentMarker+h.deployment, "--group_name",
		h.cfg.Group, "--mode", "0000"); err != nil {
		return fmt.Errorf("ceph: this deployment's marker could not be put in the homes' group: %w", err)
	}

	claims, err = h.Claims(ctx)

	switch {
	case err != nil:
		return err
	case !claims.Ours:
		return fmt.Errorf("ceph: this deployment's marker was put in the homes' group %s and is not listed there",
			h.cfg.Group)
	}

	return h.notAnothers(claims)
}
