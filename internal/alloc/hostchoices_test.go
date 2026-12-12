package alloc

import (
	"errors"
	"fmt"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// THE HOST CHOICES ARE THE CREATE'S OWN JUDGEMENT (#519): every host a create naming it would place on
// or refuse full or without its golden, by name, each in the state that create gets; a host it would
// find unavailable (running none, never asked its fingerprint, below the wire a task needs) left out;
// and a host's state moves with the room a create spends.
func TestTheHostChoicesAreTheCreatesOwnJudgement(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	if g.Shared {
		t.Fatal("the test's golden is shared through its store; the copies this test reads say nothing")
	}

	register := func(name, store string, runs bool, wire int, fingerprint string, copied bool) {
		t.Helper()

		reg := testRegistration(name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = wire, wire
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
		if copied {
			if err := a.MarkGoldenCopy(t.Context(), g.ID, name, workspace.CopyPresent); err != nil {
				t.Fatalf("MarkGoldenCopy %s: %v", name, err)
			}
		}
	}
	register("ws-2", wsStore, true, WorkspaceWireVersion, wsFingerprint, true)
	register("ws-new", wsStore, true, TaskWireVersion, wsFingerprint, true)
	register("no-copy", wsStore, true, WorkspaceWireVersion, wsFingerprint, false)
	register("other-store", "another-store", true, WorkspaceWireVersion, wsFingerprint, true)
	register("other-print", wsStore, true, WorkspaceWireVersion, "sha256:another", true)
	register("never-asked", wsStore, true, WorkspaceWireVersion, "", true)
	register("runs-none", wsStore, false, WorkspaceWireVersion, wsFingerprint, true)

	choices := func(minWire int) string {
		t.Helper()

		got, err := a.HostChoices(t.Context(), g.ID, minWire)
		if err != nil {
			t.Fatalf("HostChoices: %v", err)
		}

		out := ""
		for _, c := range got {
			state := string(c.Refusal)
			if state == "" {
				state = "room"
			}
			out += fmt.Sprintf("%s=%s ", c.Name, state)
		}

		return out
	}

	const room = "no-copy=host_no_golden other-print=host_no_golden other-store=host_no_golden " +
		"ws-2=room ws-host=room ws-new=room "
	if got := choices(WorkspaceWireVersion); got != room {
		t.Errorf("the choices:\n got %s\nwant %s", got, room)
	}

	// A TASK'S WIRE LEAVES OUT EVERY HOST BELOW IT.
	if got := choices(TaskWireVersion); got != "ws-new=room " {
		t.Errorf("the choices for a create with a task: %s; want ws-new alone", got)
	}

	// EVERY HOST SHOWN IS JUDGED AS A CREATE NAMING IT IS: placed where it has room, refused as it says.
	n := 0
	create := func(host string) (workspace.Compute, error) {
		n++
		_, c, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: fmt.Sprintf("chosen-%d", n), GoldenID: g.ID, CreatedBy: "test", Host: host,
		})

		return c, err
	}
	for _, host := range []string{"no-copy", "other-print", "other-store"} {
		if _, err := create(host); !errors.Is(err, ErrHostRefused) || err.Error() != (&HostRefusedError{Reason: HostNoGolden}).Error() {
			t.Errorf("a create naming %s, shown no_golden: %v", host, err)
		}
	}

	// THE DEPLOYMENT'S 8 vCPU hold four of 2: every host that had room is full once they are spent.
	for _, host := range []string{wsHost, "ws-2", "ws-new", wsHost} {
		if c, err := create(host); err != nil || c.Node != host {
			t.Fatalf("a create naming %s, shown room: on %q, %v", host, c.Node, err)
		}
	}
	const full = "no-copy=host_no_golden other-print=host_no_golden other-store=host_no_golden " +
		"ws-2=host_full ws-host=host_full ws-new=host_full "
	if got := choices(WorkspaceWireVersion); got != full {
		t.Errorf("the choices with no room left:\n got %s\nwant %s", got, full)
	}
	if _, err := create("ws-2"); err == nil || err.Error() != (&HostRefusedError{Reason: HostFull}).Error() {
		t.Errorf("a create naming ws-2, shown full: %v", err)
	}
}
