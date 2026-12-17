package app

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// admitTargets is the homes an EFS removal's admission asks: the target it finds, or its failure; the
// tag each target carries now, one at a time; every authorization asked, as target and value; and its
// failure.
type admitTargets struct {
	target       string
	err          error
	asked        int
	tags         map[string]string
	authorized   []string
	authorizeErr error
	// authorityErr fails every read of a tag, and gone answers every target gone.
	authorityErr error
	gone         bool
}

func (f *admitTargets) AuthorizeRemoval(ctx context.Context, target, authority string) error {
	f.authorized = append(f.authorized, target+" "+authority)

	// PAST ITS DEADLINE, NOTHING IS SENT, as EFS's client sends and retries nothing then.
	if err := ctx.Err(); err != nil {
		return err
	}

	if f.authorizeErr != nil {
		return f.authorizeErr
	}

	if f.tags == nil {
		f.tags = map[string]string{}
	}

	f.tags[target] = authority

	return nil
}

// RemovalAuthority answers what target's one tag says of authority.
func (f *admitTargets) RemovalAuthority(_ context.Context, target, authority string,
) (workspacectl.RemovalAuthority, string, error) {
	switch {
	case f.authorityErr != nil:
		return workspacectl.AuthorityUnknown, "", f.authorityErr
	case f.gone:
		return workspacectl.AuthorityGone, "", nil
	}

	tag, tagged := f.tags[target]

	switch {
	case !tagged:
		return workspacectl.AuthorityMissing, "", nil
	case authority != "" && tag == authority:
		return workspacectl.AuthorityHeld, "", nil
	default:
		return workspacectl.AuthorityOther, tag, nil
	}
}

func (f *admitTargets) RemovalTarget(context.Context, agentauth.Owner) (string, error) {
	f.asked++

	return f.target, f.err
}

func (*admitTargets) Where() string      { return removalPlace }
func (*admitTargets) FileSystem() string { return "fs-0123456789abcdef0" }

// probedAt registers node at wire, and records its probe of the homes' file system, reaching it.
func probedAt(t *testing.T, a *alloc.Allocator, node string, wire int) {
	t.Helper()

	probedWith(t, a, node, wire, nodeapi.ProbeReached)
}

// probedWith registers node at wire, and records its probe of the homes' file system as outcome.
func probedWith(t *testing.T, a *alloc.Allocator, node string, wire int, outcome string) {
	t.Helper()

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: node, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: wire, WireVersion: wire, RunsWorkspaces: true,
		BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true, Incarnation: "inc-" + node,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordEFSHomeProbe(t.Context(), alloc.EFSHomeProbe{Node: node, Incarnation: "inc-" + node,
		FileSystem: "fs-0123456789abcdef0", Targets: []alloc.EFSHomeProbeTarget{{
			Target: netip.MustParseAddr("10.2.1.10"), Outcome: outcome}}}); err != nil {
		t.Fatalf("RecordEFSHomeProbe: %v", err)
	}
}

// AN EFS HOME'S REMOVAL IS ADMITTED ONLY WHERE A NODE CAN CARRY IT OUT, AND BOUND TO WHAT IT FINDS
// (#1465): with no node at the emptying's wire that proved it reaches the file system nothing is
// opened, since an open removal holds the owner's starts; nor when its target could not be found;
// one found is bound to the removal; and an owner holding none has nothing to remove, done at once.
func TestAnEFSHomesRemovalIsAdmittedOnlyWhereItCanBeCarriedOut(t *testing.T) {
	t.Parallel()

	a := newHomesAllocator(t)
	ctx := t.Context()
	homes := &admitTargets{target: targetA}

	probedAt(t, a, "older", nodeapi.VersionHomeEmpty-1)
	probedWith(t, a, "unreaching", nodeapi.VersionHomeEmpty, nodeapi.ProbeUnreachable)

	if r, err := removeEFSHome(ctx, a, homes, 9, 10, "operator ana"); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		!strings.Contains(err.Error(), "wire 130") || r.ID != "" {
		t.Fatalf("with no node at the emptying's wire that reached the file system: %+v, %v; want unavailable, "+
			"nothing opened", r, err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, 9, 10); err != nil || open || homes.asked != 0 {
		t.Fatalf("an unavailable removal opened %t (%v), its target asked %d times", open, err, homes.asked)
	}

	probedAt(t, a, "current", nodeapi.VersionHomeEmpty)

	homes.err = errors.New("the listing was cut short")

	if r, err := removeEFSHome(ctx, a, homes, 9, 10, "operator ana"); err == nil || r.ID != "" {
		t.Fatalf("a target not found: %+v, %v; want refused, nothing opened", r, err)
	}

	homes.err = nil

	r, err := removeEFSHome(ctx, a, homes, 9, 10, "operator ana")
	if err != nil || !r.Open || r.Target != targetA || r.Phase != alloc.HomeRemovalAdmitted {
		t.Fatalf("a removal of a home found: %+v, %v; want it open, bound to %s", r, err, targetA)
	}

	homes.target = ""

	none, err := removeEFSHome(ctx, a, homes, 9, 11, "operator ana")
	if err != nil || none.Open || !strings.Contains(none.Detail, "nothing to remove") {
		t.Fatalf("an owner holding no access point: %+v, %v; want it done, nothing to remove", none, err)
	}
}
