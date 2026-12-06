package browserctl

import (
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// publishNewerGolden publishes another browser golden of the harness's image, newer than its own,
// with a copy on the harness's host only when copied; it is never shared.
func (h *harness) publishNewerGolden(t *testing.T, copied bool) workspace.Golden {
	t.Helper()

	h.advance(time.Minute)

	g, err := h.c.BuildGolden(t.Context(), image, 2, 4*config.GiB, "test")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	b, err := h.a.WorkspaceCompute(t.Context(), g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, holder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(t.Context(), b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g4", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(t.Context(), g.ID)
	}

	state := workspace.CopyRemoved
	if copied {
		state = workspace.CopyPresent
	}

	if err == nil {
		err = h.a.MarkGoldenCopy(t.Context(), g.ID, host, state)
	}

	if err != nil {
		t.Fatalf("publish the newer golden: %v", err)
	}

	return g
}

// addHostOnAnotherStore registers a host that runs browser sessions at wire on a store none of the
// harness's goldens is on.
func (h *harness) addHostOnAnotherStore(t *testing.T, name string, wire int) {
	t.Helper()

	if _, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: name, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: wire, WireVersion: wire, RunsBrowsers: true, GoldenStore: "ceph:another/pool",
	}); err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
}

// A LISTED START TRIES AN OLDER GOLDEN WHEN NO HOST ENFORCING ITS LIST COULD RUN THE NEWEST (#1031):
// the newest one without a copy on the one host at the list's wire is no room for that golden, never
// the session's refusal, and the older golden, which the host holds, starts it.
func TestAListedStartTriesAnOlderGoldenTheEnforcingHostHolds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	newer := h.publishNewerGolden(t, false)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, AllowedHosts: []string{"www.amazon.com"}})
	if err != nil {
		t.Fatalf("a listed start with an older golden the enforcing host holds = %v", err)
	}

	if s.GoldenID != h.golden || s.GoldenID == newer.ID {
		t.Errorf("the listed session starts from golden %s, want the older %s", s.GoldenID, h.golden)
	}
}

// A LISTED START IS NOT ENFORCED ONLY WHEN EVERY GOLDEN SAYS SO (#1031): with its one host below the
// list's wire, every golden answers that no host that could run it enforces the list, and the start
// is refused as not enforced, never as no room.
func TestAListedStartIsNotEnforcedOnlyWhenEveryGoldenSaysSo(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.publishNewerGolden(t, true)

	// PAST THE EARLY JUDGEMENT, which a host at the wire running sessions on another store passes:
	// the one host holding these goldens is below it, so each golden answers for itself.
	h.addHostOnAnotherStore(t, "elsewhere", nodeapi.VersionBrowserHosts)
	h.registerAt(t, nodeapi.VersionBrowserHosts-1)

	_, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, AllowedHosts: []string{"www.amazon.com"}})
	if !errors.Is(err, alloc.ErrAllowedHostsNotEnforced) {
		t.Errorf("a listed start no golden's host enforces = %v, want ErrAllowedHostsNotEnforced", err)
	}
}
