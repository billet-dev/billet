package browserctl

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// strictContextHarness is a context harness whose context its application made strict.
func strictContextHarness(t *testing.T) *contextHarness {
	t.Helper()

	h := newContextHarness(t)

	if _, err := h.a.SetContextStrict(t.Context(), h.app.ID, h.context.ID, true, "application"); err != nil {
		t.Fatalf("SetContextStrict: %v", err)
	}

	return h
}

// A STRICT CONTEXT'S SESSION'S START SAYS IT IS STRICT, CARRIES ITS PROBE, AND IS ASKED ONLY OF A
// PROCESS THAT REFUSES IT ON ITS PROBE (#1565).
func TestAStrictSessionsStartIsStrict(t *testing.T) {
	t.Parallel()

	h := strictContextHarness(t)
	h.c.egressProbe = probeURL

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if !s.Strict {
		t.Fatal("a strict context's session was not recorded strict")
	}

	h.pass(t)

	launch, fence, asked := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if !asked || launch.Browser == nil || !launch.Browser.StrictEgress || launch.Browser.EgressProbe == nil {
		t.Fatalf("the strict session's start carried %+v", launch.Browser)
	}

	if fence.MinWire < nodeapi.VersionBrowserStrictEgress {
		t.Errorf("the strict session's start was held to wire %d, below %d", fence.MinWire,
			nodeapi.VersionBrowserStrictEgress)
	}

	if launchWireOf(s) < nodeapi.VersionBrowserStrictEgress {
		t.Errorf("a strict session's start needs wire %d", launchWireOf(s))
	}
}

// A STRICT SESSION NEVER RUNS UNMEASURED (#1565): where the deployment measures no session's egress it
// is released before its start is asked, unmeasured.
func TestAStrictSessionWhereNothingIsMeasuredIsReleasedUnasked(t *testing.T) {
	t.Parallel()

	h := strictContextHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)
	h.pass(t)

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("a strict session with nothing to measure was asked %d starts", n)
	}

	got, err := h.a.BrowserSession(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.Reason != browser.ReleaseEgressUnmeasured {
		t.Errorf("the session was released for %q; want %q", got.Reason, browser.ReleaseEgressUnmeasured)
	}
}

// A STRICT START ITS NODE REFUSED FOR ITS EGRESS ENDS ITS SESSION FAILED FOR THAT REASON (#1565), in
// billet's closed words, never the node's.
func TestAStrictStartRefusedForItsEgressEndsItsSessionSayingWhy(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{provider.EgressMismatch, provider.EgressUnmeasured} {
		h := strictContextHarness(t)
		h.c.egressProbe = probeURL
		h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{Error: "the node said something else entirely",
				Workspace: &nodeapi.WorkspaceResult{NothingStarted: true, EgressRefused: reason}}
		}

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		_ = h.passed(t) //nolint:errcheck // a refused start is the pass's own error; the session says what it was

		got, err := h.a.BrowserSession(t.Context(), s.ID)
		if err != nil {
			t.Fatal(err)
		}

		if got.State != browser.StateFailed || string(got.Reason) != reason {
			t.Errorf("refused %s, the session is %s for %q; want failed for it", reason, got.State, got.Reason)
		}

		if strings.Contains(got.Detail, "something else entirely") {
			t.Errorf("refused %s, the session's detail quotes its node: %q", reason, got.Detail)
		}
	}
}

// A STRICT SESSION WHOSE PROBE CANNOT BE MADE NOW IS ASKED AGAIN, NEVER RELEASED (#1565): with its host
// not reached its start is not asked and the session waits, and once it is reached the start is asked
// with its probe.
func TestAStrictSessionWhoseProbeCannotBeMadeNowIsAskedAgain(t *testing.T) {
	t.Parallel()

	h := strictContextHarness(t)
	h.c.egressProbe = probeURL

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.wire.mu.Lock()
	h.wire.offline = true
	h.wire.mu.Unlock()

	_ = h.passed(t) //nolint:errcheck // a host not reached is the pass's own error; the session says what it was

	if got, err := h.a.BrowserSession(t.Context(), s.ID); err != nil || got.State.Terminal() ||
		got.Request == browser.RequestRelease {
		t.Fatalf("with its host not reached the strict session is %s (release asked: %t), %v; want it waiting",
			got.State, got.Request == browser.RequestRelease, err)
	}

	h.wire.mu.Lock()
	h.wire.offline = false
	h.wire.mu.Unlock()

	h.pass(t)

	if launch, _, asked := h.wire.lastOf(nodeapi.CommandBrowserLaunch); !asked || launch.Browser.EgressProbe == nil ||
		!launch.Browser.StrictEgress {
		t.Errorf("once its host was reached the strict start carried %+v (asked %t)", launch.Browser, asked)
	}
}
