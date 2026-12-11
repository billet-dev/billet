package browserctl

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// publishNewerGolden publishes another browser golden of the harness's image, newer than its own,
// with a copy on the harness's host only when copied; it is never shared.
func (h *harness) publishNewerGolden(t *testing.T, copied bool) workspace.Golden {
	t.Helper()

	return h.publishNewerGoldenUnder(t, copied, fingerprint)
}

// publishNewerGoldenUnder is publishNewerGolden built under the Firecracker build fp: one no host
// can restore where no host records fp.
func (h *harness) publishNewerGoldenUnder(t *testing.T, copied bool, fp string) workspace.Golden {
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
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g4", Fingerprint: fp,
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
	if !errors.Is(err, alloc.ErrAllowedHostsNotEnforced) || !errors.Is(err, alloc.ErrNoEnforcingHost) ||
		errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("a listed start no golden's host enforces = %v, want every golden's ErrNoEnforcingHost as "+
			"ErrAllowedHostsNotEnforced, never no room", err)
	}
}

// A LIST NO HOST ENFORCES IS A KEEP-ALIVE'S SLOT NOT RUN (#1031), even beside no room: that answer
// is no room a moment brings back, so it is never tried again soon.
func TestAListNoHostEnforcesIsNeverNoCapacityToAKeepAlive(t *testing.T) {
	t.Parallel()

	for _, err := range []error{
		alloc.ErrAllowedHostsNotEnforced,
		fmt.Errorf("%w: %w", alloc.ErrAllowedHostsNotEnforced, alloc.ErrNoCapacity),
	} {
		if got := skipReason(err); got != "" {
			t.Errorf("skipReason(%v) = %q, want not run", err, got)
		}
	}

	if got := skipReason(alloc.ErrNoCapacity); got != browser.RunNoCapacity {
		t.Errorf("skipReason(no room) = %q, want %q", got, browser.RunNoCapacity)
	}

	// NOR GOLDENS NO HOST CAN RESTORE ANY MORE (#1678), which a rebuild, not a moment, changes; one
	// stale golden beside one wanting room is no room.
	stale := fmt.Errorf("%w (%w)", alloc.ErrNoCapacity, alloc.ErrGoldenStale)
	if got := skipReason(staleByAll([]error{stale})); got != "" {
		t.Errorf("skipReason(every golden stale) = %q, want not run", got)
	}

	if got := skipReason(errors.Join(stale, fmt.Errorf("%w for golden g2", alloc.ErrNoCapacity))); got !=
		browser.RunNoCapacity {
		t.Errorf("skipReason(one golden stale beside one wanting room) = %q, want %q", got, browser.RunNoCapacity)
	}
}

// A SESSION'S GOLDENS ARE STALE ONLY WHEN EVERY ONE TRIED IS (#1678), or, a listed session's, each is
// that or unenforced with one stale among them: an answer that is never no room, which a keep-alive or
// a caller would try again. One golden tried for room alone, or none tried, is not stale.
func TestASessionsGoldensAreStaleOnlyWhenEveryOneTriedIs(t *testing.T) {
	t.Parallel()

	stale := fmt.Errorf("%w (%w) for golden g1", alloc.ErrNoCapacity, alloc.ErrGoldenStale)
	unenforced := fmt.Errorf("%w for golden g2: %w", alloc.ErrNoCapacity, alloc.ErrNoEnforcingHost)
	room := fmt.Errorf("%w for golden g3", alloc.ErrNoCapacity)

	for name, c := range map[string]struct {
		tried []error
		stale bool
	}{
		"every golden stale":            {[]error{stale, stale}, true},
		"stale beside unenforced":       {[]error{stale, unenforced}, true},
		"stale beside one wanting room": {[]error{stale, room}, false},
		"every golden unenforced":       {[]error{unenforced}, false},
		"none tried":                    {nil, false},
	} {
		got := staleByAll(c.tried)
		if (got != nil) != c.stale {
			t.Errorf("%s: staleByAll = %v, want stale %t", name, got, c.stale)
		}

		if got != nil && (!errors.Is(got, alloc.ErrGoldenStale) || errors.Is(got, alloc.ErrNoCapacity)) {
			t.Errorf("%s: staleByAll = %v, want ErrGoldenStale and never no room", name, got)
		}
	}
}

// A CONTEXT'S START ON ITS PIN, AND ITS KEEP-ALIVE, ARE NOT ENFORCED WHEN THE PIN'S GOLDEN SAYS SO
// (#1031): the one golden a pinned context starts from answers that no host that could run it
// enforces its list, which is the start's refusal (never no room) and its keep-alive's slot not run
// (never no capacity, which would try again soon).
func TestAPinnedContextsListedStartIsNotEnforcedWhenItsGoldenSaysSo(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)

	if _, err := h.a.SetApplicationAllowedHosts(t.Context(), h.app.ID, []string{"app.example", "www.amazon.com"},
		"operator test"); err != nil {
		t.Fatal(err)
	}

	h.addHostOnAnotherStore(t, "elsewhere", nodeapi.VersionBrowserHosts)
	h.registerAt(t, nodeapi.VersionBrowserHosts-1)

	// ON ITS PIN, which the walk over every golden would answer the same: this is the pin's path.
	if v := h.view(t); v.Context.PinnedGoldenID != h.golden {
		t.Fatalf("the context is pinned to golden %q, want %s", v.Context.PinnedGoldenID, h.golden)
	}

	_, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if !errors.Is(err, alloc.ErrAllowedHostsNotEnforced) || !errors.Is(err, alloc.ErrNoEnforcingHost) ||
		errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("a pinned context's listed start no host enforces = %v, want ErrAllowedHostsNotEnforced, never "+
			"no room", err)
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	if _, run := h.keepAlive(t); run == nil || run.SessionID != "" || run.Reason != browser.RunNotRun {
		t.Errorf("a pinned keep-alive no host enforces ran %+v, want not run", run)
	}
}
