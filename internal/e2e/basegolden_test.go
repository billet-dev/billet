package e2e

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestagentstate"
	"github.com/junioryono/billet/internal/guestsetup"
	"github.com/junioryono/billet/internal/workspace"
)

// publishBase builds the deployment's base golden of workspaceImage and waits until it is
// published with its host's fingerprint recorded.
func publishBase(t *testing.T, s *stack) workspace.Golden {
	t.Helper()

	g, _, err := s.alloc.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Kind: workspace.GoldenBase, Image: workspaceImage, VCPU: workspaceVCPU, Memory: workspaceMemory,
		RequestedBy: "e2e",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	waitUntil(t, "base golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		return got.State == workspace.GoldenPublished
	})

	got, err := s.alloc.Golden(t.Context(), g.ID)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}

	waitUntil(t, "the node's fingerprint for "+got.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), got.FingerprintKey())
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == got.Evidence.Fingerprint
	})

	return got
}

// serveSetup has the workspace's guest answer its setup's request as the real service does,
// with what record says when asked.
func (o *ownerStack) serveSetup(t *testing.T, id string, record func() guestsetup.Record) {
	t.Helper()

	var (
		mu        sync.Mutex
		stopped   bool
		answering sync.WaitGroup
	)

	t.Cleanup(func() {
		mu.Lock()
		stopped = true
		mu.Unlock()

		answering.Wait()
	})

	o.host.ServeGuest(id, guestagentstate.Port, func(conn net.Conn) {
		mu.Lock()
		if stopped {
			mu.Unlock()

			_ = conn.Close()

			return
		}

		answering.Add(1)
		mu.Unlock()

		defer answering.Done()
		defer conn.Close()

		// ITS ERROR IS THE ASKER'S CLOSE, or the agent's state asked of a service answering the
		// setup alone: what the test asserts is what the show says.
		if err := guestagentstate.ReplyWith(t.Context(), conn, guestagentstate.Readers{
			Setup: func(context.Context) []byte {
				line, err := record().Encode()
				if err != nil {
					return nil
				}

				return line
			},
		}); err != nil {
			return
		}
	})
}

// A REPOSITORY WITH NO GOLDEN OF ITS OWN GETS A WORKSPACE FROM THE DEPLOYMENT'S BASE, AND ITS
// SHOW SAYS SO AND WHAT BECAME OF ITS SETUP, AS ITS GUEST REPORTS IT (#1588): through the real
// edge, relay, wire and node, a create by `billet ws new` on a repository with none starts
// from the base golden the configuration names; a guest serving no setup is shown unknown
// with the reason, never as a setup that did not run, and one that answers is shown in its
// words, labelled the guest's.
func TestARepositoryWithNoGoldenStartsFromTheBaseAndSaysItsSetup(t *testing.T) {
	o := newOwnerStack(t, withAlsoConfigure(func(c *config.Config) {
		c.Server.Workspaces.BaseImage = workspaceImage
	}))
	stop := o.run(t)
	defer stop()

	base := publishBase(t, o.stack)

	_, _, env := o.signedInCLI(t)

	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", "from-base", "--wait",
		"--timeout", "2m", "--json")
	if err != nil {
		t.Fatalf("ws new on a repository with no golden of its own: %v\n%s", err, printed)
	}

	var created api.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &created); err != nil || created.State != string(workspace.StateRunning) {
		t.Fatalf("ws new printed %s", printed)
	}

	if created.Golden != base.ID {
		t.Fatalf("the workspace started from %q, not the base golden %s", created.Golden, base.ID)
	}

	show := func() api.WorkspaceResponse {
		t.Helper()

		printed, err := wsRun(t, env, "show", created.ID, "--json")
		if err != nil {
			t.Fatalf("ws show: %v\n%s", err, printed)
		}

		var shown api.WorkspaceResponse
		if err := json.Unmarshal([]byte(printed), &shown); err != nil {
			t.Fatalf("ws show printed %s", printed)
		}

		return shown
	}

	// A GUEST SERVING NO SETUP: from the base, its setup unknown, and why.
	if got := show(); !got.GoldenBase || got.Setup == nil || got.Setup.Read != apiwire.SetupUnknown ||
		got.Setup.Why != apiwire.AgentWhyNoService || got.Setup.ReportedBy != apiwire.AgentReportedByGuest ||
		got.Setup.State != "" {
		t.Fatalf("a guest serving no setup is shown base %t, setup %+v", got.GoldenBase, got.Setup)
	}

	o.serveSetup(t, created.ID, func() guestsetup.Record {
		return guestsetup.Record{State: guestsetup.StateFailed, Reason: guestsetup.ReasonWarmUpFailed, Step: "warm_up",
			Commit: strings.Repeat("c", 40), Seconds: 12}
	})

	want := apiwire.SetupState{Read: apiwire.SetupRead, ReportedBy: apiwire.AgentReportedByGuest, State: "failed",
		Reason: "warm_up_failed", Step: "warm_up", Commit: strings.Repeat("c", 40), Seconds: 12}

	waitUntil(t, "the guest's setup was shown", func() bool {
		got := show()

		return got.Setup != nil && *got.Setup == want
	})

	printed, err = wsRun(t, env, "show", created.ID)
	if err != nil || !strings.Contains(printed, "golden:      the deployment's base golden") ||
		!strings.Contains(printed, "setup:       failed, its warm-up exited other than 0") ||
		!strings.Contains(printed, "the workspace runs on") {
		t.Errorf("ws show: %v\n%s", err, printed)
	}
}
