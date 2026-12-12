package alloc

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// A CREATE THAT ASKS FOR A HOST IS PLACED THERE OR REFUSED FOR WHAT THAT HOST IS (#519, ADR-017's
// amendment of 2026-12-11), by a closed reason: no golden for a host that runs workspaces and
// cannot restore this one (another store, or its fingerprint another), unavailable for every other
// host and for a name that is none (one answer, so a create says nothing the choices do not), and
// full for one that would take it with no room now; never placed elsewhere.
func TestACreateAskingForAHostIsPlacedThereOrRefusedWhy(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	register := func(name, store string, runs bool, fingerprint string) {
		t.Helper()

		reg := testRegistration(name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
		reg.RunsWorkspaces, reg.GoldenStore = runs, store

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode %s: %v", name, err)
		}

		if fingerprint != "" {
			if err := a.RecordNodeFingerprint(t.Context(), name, next, wsImage, fingerprint); err != nil {
				t.Fatalf("RecordNodeFingerprint %s: %v", name, err)
			}
		}
	}
	// THE GOLDEN IS NOT SHARED THROUGH ITS STORE, so a host restores it only where a copy is.
	if g.Shared {
		t.Fatal("the test's golden is shared through its store; the copies this test reads say nothing")
	}
	register("ws-2", wsStore, true, wsFingerprint)
	// A HOST OF THE STORE WITHOUT A COPY of a golden it does not share cannot restore it.
	register("no-copy", wsStore, true, wsFingerprint)
	register("other-store", "another-store", true, wsFingerprint)
	register("other-print", wsStore, true, "sha256:another")
	register("never-asked", wsStore, true, "")
	// NOT ASKED, AND NEITHER HOLDING A COPY NOR OF THE STORE: could-not-tell all the same.
	register("never-asked-no-copy", wsStore, true, "")
	register("never-asked-elsewhere", "another-store", true, "")
	// A HOST RUNNING NO WORKSPACES IS UNAVAILABLE, never no golden, whatever its store.
	register("runs-none", "another-store", false, wsFingerprint)

	// EVERY HOST BUT no-copy HOLDS A COPY, so each is refused for its own reason alone.
	for _, host := range []string{"ws-2", "other-store", "other-print", "never-asked", "never-asked-elsewhere",
		"runs-none"} {
		if err := a.MarkGoldenCopy(t.Context(), g.ID, host, workspace.CopyPresent); err != nil {
			t.Fatalf("MarkGoldenCopy %s: %v", host, err)
		}
	}

	n := 0
	create := func(host string) (workspace.Compute, error) {
		t.Helper()

		n++
		_, compute, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: "pinned-" + string(rune('a'+n)), GoldenID: g.ID, CreatedBy: "test",
			Host: host,
		})

		return compute, err
	}

	if c, err := create("ws-2"); err != nil || c.Node != "ws-2" {
		t.Fatalf("a create asking for ws-2: on %q, %v; want ws-2", c.Node, err)
	}

	refused := func(host string, want HostRefusal) {
		t.Helper()

		c, err := create(host)
		got, _ := errors.AsType[*HostRefusedError](err)
		if !errors.Is(err, ErrHostRefused) || got == nil || got.Reason != want || c.Node != "" {
			t.Errorf("a create asking for %s: on %q, %v; want %s", host, c.Node, err, want)
		}
	}
	refused("other-store", HostNoGolden)
	refused("no-copy", HostNoGolden)
	refused("other-print", HostNoGolden)
	refused("never-asked", HostUnavailable)
	refused("never-asked-no-copy", HostUnavailable)
	refused("never-asked-elsewhere", HostUnavailable)
	refused("runs-none", HostUnavailable)
	refused("nobody", HostUnavailable)

	// ONE ANSWER for a name that is no host's and a host that is unavailable.
	_, unknown := create("nobody")
	_, unavailable := create("runs-none")
	if unknown == nil || unavailable == nil || unknown.Error() != unavailable.Error() {
		t.Errorf("a name that is none: %v; a host that cannot: %v; want one answer", unknown, unavailable)
	}

	// THE DEPLOYMENT'S 8 vCPU hold three more of 2 beside ws-2's; the fourth is refused full on
	// the host that would take it.
	for range 3 {
		if c, err := create(wsHost); err != nil || c.Node != wsHost {
			t.Fatalf("a create asking for %s with room: on %q, %v", wsHost, c.Node, err)
		}
	}
	refused(wsHost, HostFull)
	refused("ws-2", HostFull)

	// A CREATE ASKING FOR NO HOST is placed as before, and refused as before.
	if _, err := create(""); !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrHostRefused) {
		t.Errorf("a create asking for no host on a full deployment: %v; want ErrNoCapacity", err)
	}
}
