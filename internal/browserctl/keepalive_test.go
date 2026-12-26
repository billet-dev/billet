package browserctl

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/appevent"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// keepAliveProbe is the probe the tests' keep-alives ask.
var keepAliveProbe = browser.KeepAliveProbe{URL: "https://app.example/account", SignedIn: "#account",
	SignedOut: "form#login"}

// probedAs answers a probe with answer and reason.
func probedAs(answer browser.SignIn, reason browser.RunReason) func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
	return func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{
			Probed: &nodeapi.BrowserProbed{Answer: string(answer), Reason: string(reason)}}}
	}
}

// newKeepAliveHarness is the context harness keeping its contexts alive, its context READY
// from a person's persisting session, and its keep-alive set.
func newKeepAliveHarness(t *testing.T, opts ...Option) *contextHarness {
	t.Helper()

	h := newContextHarness(t)

	cfg := &config.BrowsersConfig{GoldenImages: []string{image}, Contexts: &config.BrowserContextsConfig{
		Store: config.BrowserContextStore{Directory: "/unused"}, SaveTimeout: "2m",
		KeepAlive: &config.BrowserKeepAliveConfig{}}}

	c, err := New(h.a, h.wire, cfg, nil, append(opts, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute),
		WithProfiles(h.profiles))...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if v := h.view(t); v.Status != browser.StatusReady {
		t.Fatalf("the context reads %s before its keep-alive, want READY", v.Status)
	}

	if _, err := h.c.SetKeepAlive(t.Context(), KeepAliveRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Every: 6 * time.Hour, Probe: keepAliveProbe, By: "application test"}); err != nil {
		t.Fatalf("SetKeepAlive: %v", err)
	}

	return h
}

// keepAlive is the harness's context's keep-alive and its newest run.
func (h *contextHarness) keepAlive(t *testing.T) (browser.KeepAlive, *browser.KeepAliveRun) {
	t.Helper()

	k, run, err := h.c.KeepAliveOf(t.Context(), h.app.ID, h.context.ID)
	if err != nil {
		t.Fatalf("KeepAliveOf: %v", err)
	}

	return k, run
}

// runSlot moves the clock to the keep-alive's slot and passes until its run's session has
// ended, answering the session its run started.
func (h *contextHarness) runSlot(t *testing.T) browser.Session {
	t.Helper()

	k, _ := h.keepAlive(t)
	if d := k.NextAt.Sub(h.clock()); d > 0 {
		h.advance(d)
	}

	h.pass(t)

	_, run := h.keepAlive(t)
	if run == nil || run.SessionID == "" {
		t.Fatalf("the slot started no session: %+v", run)
	}

	for range 6 {
		if s := h.session(t, run.SessionID); !s.Open() {
			return s
		}

		h.pass(t)
	}

	t.Fatalf("the keep-alive session %s did not end", run.SessionID)

	return browser.Session{}
}

// needsSignIn is how many context.needs_sign_in the application's log holds.
func (h *contextHarness) needsSignIn(t *testing.T) int {
	t.Helper()

	return h.eventsOfType(t, appevent.ContextNeedsSignIn)
}

// eventsOfType is how many events of kind the application's log holds.
func (h *contextHarness) eventsOfType(t *testing.T, kind appevent.Type) int {
	t.Helper()

	logged, err := h.a.ApplicationEventsAfter(t.Context(), h.app.ID, 0, 1000)
	if err != nil {
		t.Fatalf("ApplicationEventsAfter: %v", err)
	}

	n := 0

	for _, e := range logged {
		if e.Type == kind {
			n++
		}
	}

	return n
}

// A KEEP-ALIVE SAVES ONLY A PROVED SIGN-IN (#1032): its session is billet's (no key),
// started and probed only on a node that probes, within the probe's bound; a sign-in is
// saved as a new READY version and the session released for the keep-alive.
func TestAKeepAliveSavesAProvedSignIn(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInSignedIn, "")

	before := h.view(t).Ready.ID
	s := h.runSlot(t)

	if s.KeyID != "" || s.KeepAliveRun == "" || s.Reason != browser.ReleaseKeepAlive || !s.Persist {
		t.Errorf("the keep-alive's session reads key %q, run %q, released for %q, persisting %t", s.KeyID,
			s.KeepAliveRun, s.Reason, s.Persist)
	}

	_, launchFence, _ := h.wire.lastOf(nodeapi.CommandBrowserLaunch)

	probe, fence, asked := h.wire.lastOf(nodeapi.CommandBrowserProbe)
	if !asked || probe.Browser == nil || probe.Browser.Probe == nil || probe.Browser.Session != s.ID ||
		*probe.Browser.Probe != (nodeapi.BrowserProbe{URL: keepAliveProbe.URL, SignedIn: keepAliveProbe.SignedIn,
			SignedOut: keepAliveProbe.SignedOut, Within: config.DefaultKeepAliveProbeTimeout.Milliseconds()}) ||
		fence.MinWire != nodeapi.VersionBrowserProbe ||
		fence.ProbeBy.Sub(h.clock()) != time.Duration(probe.Browser.Probe.Within)*time.Millisecond+30*time.Second ||
		launchFence.MinWire != nodeapi.VersionBrowserProbe {
		t.Fatalf("the probe asked %+v at %+v, its launch at wire %d", probe.Browser, fence, launchFence.MinWire)
	}

	if v := h.view(t); v.Ready == nil || v.Ready.ID == before || v.Ready.SessionID != s.ID {
		t.Errorf("a proved sign-in saved %+v, want a new READY version of the keep-alive's session", v.Ready)
	}

	if k, run := h.keepAlive(t); k.SignIn != browser.SignInSignedIn || run.Answer != browser.SignInSignedIn ||
		run.EndedAt.IsZero() || h.needsSignIn(t) != 0 {
		t.Errorf("after a sign-in the keep-alive reads %+v, its run %+v", k, run)
	}
}

// A SIGN-OUT IS NEVER SAVED, AND SAID ONCE: the READY version its end user signed in to is
// kept, context.needs_sign_in is raised, and the next slot waits for a newer version
// rather than starting a session that would find the same.
func TestAKeepAliveNeverSavesASignOutAndSaysItOnce(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInSignedOut, "")

	before := h.view(t).Ready.ID
	saves := h.wire.count(nodeapi.CommandBrowserSave)
	s := h.runSlot(t)

	if h.wire.count(nodeapi.CommandBrowserSave) != saves || h.view(t).Ready.ID != before ||
		!strings.Contains(s.Detail, "proved no sign-in") {
		t.Errorf("a sign-out asked %d saves and left READY %s (was %s); the session says %q",
			h.wire.count(nodeapi.CommandBrowserSave)-saves, h.view(t).Ready.ID, before, s.Detail)
	}

	if n := h.needsSignIn(t); n != 1 {
		t.Fatalf("a sign-out told context.needs_sign_in %d times, want once", n)
	}

	// A SAVE DECLINED IS NO SAVE LOST: the session does not say it lost one, and nothing
	// is told failed.
	if s.SaveLost() || h.eventsOfType(t, appevent.ContextSaveFailed) != 0 {
		t.Errorf("a declined save reads lost (%t), or was told failed %d times", s.SaveLost(),
			h.eventsOfType(t, appevent.ContextSaveFailed))
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	if k, run := h.keepAlive(t); run.SessionID != "" || run.Reason != browser.RunSignedOutWait ||
		!k.NextAt.After(h.clock()) || h.needsSignIn(t) != 1 {
		t.Errorf("the slot after a sign-out ran %+v, the keep-alive %+v", run, k)
	}
}

// A KEEP-ALIVE WITH NOTHING TO SAVE HOLDS ITS CONTEXT FOR NO HOST (#2557): its host away as it is
// released, its save is declined all the same, and its end user can sign in again.
func TestAKeepAliveWithNothingToSaveWaitsForNoHost(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInSignedOut, "")

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	_, run := h.keepAlive(t)
	if run.SessionID == "" {
		t.Fatalf("the slot started no session: %+v", run)
	}

	if err := h.a.ForgetEveryNode(t.Context()); err != nil {
		t.Fatalf("ForgetEveryNode: %v", err)
	}

	if err := h.c.Release(t.Context(), run.SessionID, browser.ReleaseExplicit, "a test"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if s := h.session(t, run.SessionID); s.Persist || s.SaveLost() {
		t.Fatalf("a keep-alive with nothing to save, its host away, still holds its context: persist %t, %q", s.Persist,
			s.Detail)
	}
}

// AN UNKNOWN NEITHER SAVES NOR ASKS THE END USER: it backs off and tries again; a reason
// no asking again changes (an engine that does not probe) pauses the keep-alive.
func TestAKeepAlivesUnknownBacksOffAndNotOfferedPauses(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInUnknown, browser.RunNeither)

	before := h.view(t).Ready.ID
	h.runSlot(t)

	k, run := h.keepAlive(t)
	if run.Answer != browser.SignInUnknown || run.Reason != browser.RunNeither || k.Attempts != 1 ||
		k.Paused != "" || k.NextAt.After(h.clock().Add(browser.RetryAfter(0, k.Every))) ||
		h.view(t).Ready.ID != before || h.needsSignIn(t) != 0 {
		t.Fatalf("after an unknown the keep-alive reads %+v, its run %+v", k, run)
	}

	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInUnknown, browser.RunNotOffered)
	h.runSlot(t)

	if k, _ := h.keepAlive(t); k.Paused != browser.RunNotOffered || h.needsSignIn(t) != 0 {
		t.Fatalf("after not_offered the keep-alive reads %+v", k)
	}

	// PAUSED, NOTHING FIRES.
	h.advance(30 * 24 * time.Hour)

	launches := h.wire.count(nodeapi.CommandBrowserLaunch)
	h.pass(t)

	if h.wire.count(nodeapi.CommandBrowserLaunch) != launches {
		t.Error("a paused keep-alive started a session")
	}
}

// AN ANSWER THAT IS NOT A PROBE'S IS NO ANSWER: asked again within its bound, then the
// session released and its run ended unknown, never signed in, and nothing saved.
func TestAKeepAliveProbeThatNeverAnswersEndsUnknown(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs("maybe", "")

	before := h.view(t).Ready.ID

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)
	h.pass(t)

	// WITHIN ITS BOUND, ASKED AGAIN AND NOT RELEASED.
	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), "not one a probe gives") {
		t.Fatalf("a probe answered with no answer: %v", err)
	}

	_, run := h.keepAlive(t)
	if s := h.session(t, run.SessionID); s.Request == browser.RequestRelease {
		t.Fatal("a keep-alive session was released while its probe was still within its bound")
	}

	h.advance(2 * config.DefaultKeepAliveProbeTimeout)

	// EACH PASS MAY ANSWER THE PROBE'S REFUSAL until the session is released.
	for range 4 {
		if err := h.passed(t); err != nil {
			t.Logf("a pass past the probe's bound: %v", err)
		}
	}

	_, run = h.keepAlive(t)
	if s := h.session(t, run.SessionID); s.Open() || run.Answer != browser.SignInUnknown ||
		run.Reason != browser.RunNotRun || h.view(t).Ready.ID != before {
		t.Errorf("a probe that never answered left its session %s and its run %+v", s.State, run)
	}
}

// outlastSlots gives h a controller whose sessions are still open at the keep-alive's slot, its
// whole interval away: with the default idle timeout, start bound and lifetime they would be due
// for release by then, and the pass hands their release to its host workers beside the
// keep-alive's firing (#1597), so whether they still stand when the slot fires would be a race
// the tests do not mean to stage. In a deployment either answer is right.
func outlastSlots(t *testing.T, h *contextHarness, opts ...Option) {
	t.Helper()

	cfg := &config.BrowsersConfig{GoldenImages: []string{image}, StartTimeout: "24h", Lifetime: "24h",
		IdleTimeout: "24h", MaxIdleTimeout: "24h",
		Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: "/unused"},
			SaveTimeout: "2m", KeepAlive: &config.BrowserKeepAliveConfig{}}}

	c, err := New(h.a, h.wire, cfg, nil, append(opts, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute),
		WithProfiles(h.profiles))...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c
}

// A SLOT WHOSE CONTEXT IS HELD BY ITS WRITER IS SKIPPED, recorded with why, and the next is
// counted from it; nothing is started beside the writer. The writer is still open at the slot
// (outlastSlots), so the context is held when the slot fires, whatever the pass's workers do first.
func TestAKeepAliveSkipsASlotItsContextsWriterHolds(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	outlastSlots(t, h)

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	after, run := h.keepAlive(t)
	if run == nil || run.SessionID != "" || run.Reason != browser.RunLocked || !after.NextAt.After(k.NextAt) {
		t.Errorf("a slot under its context's writer ran %+v, the keep-alive %+v", run, after)
	}
}

// A KEEP-ALIVE IS SET ONLY WITHIN THE CONFIGURATION, OF A PROBE OVER HTTPS, and not at all
// where none is configured.
func TestAKeepAliveIsSetOnlyAsConfigured(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)

	for _, req := range []KeepAliveRequest{
		{Every: time.Hour, Probe: keepAliveProbe},
		{Every: 31 * 24 * time.Hour, Probe: keepAliveProbe},
		{Every: 6 * time.Hour, Probe: browser.KeepAliveProbe{URL: "http://app.example/", SignedIn: "a", SignedOut: "b"}},
		{Every: 6 * time.Hour, Probe: browser.KeepAliveProbe{URL: "https://app.example/", SignedIn: "a", SignedOut: "a"}},
	} {
		req.ApplicationID, req.ContextID, req.By = h.app.ID, h.context.ID, "application test"

		if _, err := h.c.SetKeepAlive(t.Context(), req); !errors.Is(err, alloc.ErrKeepAliveRefused) {
			t.Errorf("SetKeepAlive(%s, %s) = %v, want refused", req.Every, req.Probe.URL, err)
		}
	}

	bare, err := New(h.a, h.wire, &config.BrowsersConfig{GoldenImages: []string{image}}, nil, WithClock(h.clock))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := bare.SetKeepAlive(t.Context(), KeepAliveRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Every: 6 * time.Hour, Probe: keepAliveProbe, By: "application test"}); !errors.Is(err,
		ErrKeepAliveNotConfigured) {
		t.Errorf("a keep-alive with none configured = %v", err)
	}
}

// THE CONFIGURATION'S BOUND ON A PROBE IS THE ENGINE'S: a probe_timeout the configuration
// takes is one every node and engine runs.
func TestTheProbeTimeoutsBoundIsTheEngines(t *testing.T) {
	t.Parallel()

	if config.MaxBrowserProbeTimeout != guestbrowser.MaxProbeWithin ||
		config.MinBrowserProbeTimeout != guestbrowser.MinProbeWithin ||
		config.DefaultKeepAliveProbeTimeout < guestbrowser.MinProbeWithin {
		t.Errorf("the configuration bounds a probe at %s (default %s), the engine at %s to %s",
			config.MaxBrowserProbeTimeout, config.DefaultKeepAliveProbeTimeout, guestbrowser.MinProbeWithin,
			guestbrowser.MaxProbeWithin)
	}
}

// A SLOT A QUOTA REFUSED IS TRIED AGAIN AFTER THE BACK-OFF, not a whole interval later, and
// counts toward it: the application's concurrent sessions taken, its keep-alive's slot is
// skipped for the quota, its next slot ten minutes on and a jitter's quarter of it at most.
func TestAKeepAliveSlotAQuotaRefusedIsTriedAgainSoon(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)

	// THE SESSIONS THAT TAKE THE QUOTA ARE STILL OPEN AT THE SLOT (outlastSlots): the test is of the
	// quota's.
	outlastSlots(t, h)

	for range 3 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	after, run := h.keepAlive(t)
	retry := browser.RetryAfter(0, k.Every)

	if run == nil || run.SessionID != "" || run.Reason != browser.RunQuota || after.Attempts != 1 ||
		after.NextAt.Before(h.clock().Add(retry)) || after.NextAt.After(h.clock().Add(retry+retry/4)) {
		t.Errorf("a slot the quota refused ran %+v; the keep-alive is %+v, want its next slot %s on", run, after,
			retry)
	}
}

// A KEEP-ALIVE WHOSE PROBE ITS LIST DOES NOT ALLOW IS NOT RUN (#1031), where a node enforces the list:
// its page would be blocked and its run could only end unknown. One whose probe its list allows runs.
func TestAKeepAliveWhoseProbeItsListBlocksIsNotRun(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)

	if _, err := h.a.SetApplicationAllowedHosts(t.Context(), h.app.ID, []string{"www.amazon.com"},
		"operator test"); err != nil {
		t.Fatal(err)
	}

	before, err := h.a.BrowserSessionsOf(t.Context(), h.app.ID, true, 100)
	if err != nil {
		t.Fatal(err)
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	after, run := h.keepAlive(t)
	if run == nil || run.SessionID != "" || run.Reason != browser.RunNotRun || !after.NextAt.After(k.NextAt) {
		t.Errorf("a slot whose probe its list blocks ran %+v, the keep-alive %+v", run, after)
	}

	if got, err := h.a.BrowserSessionsOf(t.Context(), h.app.ID, true, 100); err != nil || len(got) != len(before) {
		t.Errorf("a keep-alive whose probe its list blocks left %d sessions, %v; want the %d before", len(got), err,
			len(before))
	}

	// ITS PROBE'S HOST LISTED, the next slot runs, held to the list.
	if _, err := h.a.SetApplicationAllowedHosts(t.Context(), h.app.ID, []string{"app.example", "www.amazon.com"},
		"operator test"); err != nil {
		t.Fatal(err)
	}

	h.advance(after.NextAt.Sub(h.clock()))
	h.pass(t)

	if _, run := h.keepAlive(t); run == nil || run.SessionID == "" {
		t.Fatalf("a slot whose probe its list allows ran %+v, want a session", run)
	} else if got := h.session(t, run.SessionID); !slices.Equal(got.AllowedHosts, []string{"app.example",
		"www.amazon.com"}) {
		t.Errorf("the keep-alive's session was held to %v, want the application's list", got.AllowedHosts)
	}
}

// A KEEP-ALIVE WHOSE SESSION WOULD RUN UNDER A LIST NO NODE ENFORCES SKIPS ITS SLOT AS NOT RUN
// (#1031), records no session, and is tried again after its back-off, never as no capacity.
func TestAKeepAliveUnderAListNoNodeEnforcesIsNotRun(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t)
	h.registerAt(t, nodeapi.VersionBrowserHosts-1)

	if _, err := h.a.SetApplicationAllowedHosts(t.Context(), h.app.ID, []string{"www.amazon.com"},
		"operator test"); err != nil {
		t.Fatal(err)
	}

	before, err := h.a.BrowserSessionsOf(t.Context(), h.app.ID, true, 100)
	if err != nil {
		t.Fatal(err)
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	after, run := h.keepAlive(t)
	if run == nil || run.SessionID != "" || run.Reason != browser.RunNotRun || !after.NextAt.After(k.NextAt) {
		t.Errorf("a slot under a list no node enforces ran %+v, the keep-alive %+v", run, after)
	}

	if got, err := h.a.BrowserSessionsOf(t.Context(), h.app.ID, true, 100); err != nil || len(got) != len(before) {
		t.Errorf("a keep-alive under a list left %d sessions, %v; want the %d before its slot", len(got), err,
			len(before))
	}
}

// SHARED SLOTS COME DUE TOGETHER WHENEVER THEY WERE SET (#2256): a host that stops when idle is woken
// for its slots, so on one interval, or on ones dividing each other, every context's slot falls within
// the bound of the same moment; none is more than an interval on, and each is its last plus one.
func TestSharedSlotsComeDueTogether(t *testing.T) {
	t.Parallel()

	const within = 10 * time.Minute

	at := time.Date(2026, 12, 23, 3, 17, 5, 123, time.UTC)
	offsets := map[time.Duration]bool{}

	for i := range 200 {
		id := fmt.Sprintf("context-%d", i)

		for _, every := range []time.Duration{6 * time.Hour, 12 * time.Hour, 720 * time.Hour, 7*time.Hour + time.Second} {
			after := at.Add(time.Duration(i) * 13 * time.Minute)
			slot := sharedSlot(id, after, every, within)

			if !slot.After(after) || slot.After(after.Add(every)) {
				t.Fatalf("from %s every %s the slot is %s", after, every, slot)
			}

			if next := sharedSlot(id, slot, every, within); !next.Equal(slot.Add(every)) {
				t.Fatalf("after %s every %s the slot is %s", slot, every, next)
			}

			// FROM THE EPOCH, whatever the interval, so contexts agree without reading each other.
			offset := time.Duration(slot.Unix()) * time.Second % every
			if offset >= within {
				t.Fatalf("every %s from %s the slot is %s, not within %s of the others", every, after, slot, within)
			}

			offsets[offset] = true
		}
	}

	// A BASE BEFORE THE EPOCH, and the longest interval a duration holds, are counted as any other.
	early := time.Unix(-1, 0)
	if slot := sharedSlot("c", early, 6*time.Hour, within); !slot.After(early) || slot.After(early.Add(within+time.Second)) {
		t.Errorf("a second before the epoch the slot is %s", slot)
	}

	if slot := sharedSlot("c", at, 6*time.Hour, time.Millisecond); slot.Unix()%int64((6*time.Hour)/time.Second) != 0 {
		t.Errorf("within less than a second the slot is %s", slot)
	}

	const longest = time.Duration(1<<63-1) / time.Second * time.Second
	if slot := sharedSlot("c", at, longest, within); !slot.After(at) || slot.After(at.Add(longest)) {
		t.Errorf("on the longest interval the slot is %s", slot)
	}

	if len(offsets) < 100 {
		t.Errorf("200 contexts fall at %d moments, so they start at once", len(offsets))
	}
}

// THE CONTROL PLANE'S SLOTS ARE SHARED FROM THE FIRST, and a slot fired off its time, long overdue, is
// followed by a shared one.
func TestAKeepAlivesSlotsAreSharedWhereAskedFor(t *testing.T) {
	t.Parallel()

	const every, within = 6 * time.Hour, 10 * time.Minute

	h := newKeepAliveHarness(t, WithSharedSlots(within))

	k, _ := h.keepAlive(t)
	if want := sharedSlot(h.context.ID, h.clock(), every, within); !k.NextAt.Equal(want) {
		t.Fatalf("the first slot is %s, want %s", k.NextAt, want)
	}

	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	fired, run := h.keepAlive(t)
	if run == nil || run.SessionID == "" || !fired.NextAt.Equal(k.NextAt.Add(every)) {
		t.Fatalf("the slot ran %+v and the next is %s, want %s", run, fired.NextAt, k.NextAt.Add(every))
	}

	// AND THROUGH THE EDGE'S OWN REQUEST SIDE, which is where an application sets one.
	requests, err := NewRequests(h.a, h.c.cfg, WithClock(h.clock), WithSharedSlots(within))
	if err != nil {
		t.Fatalf("NewRequests: %v", err)
	}

	set, err := requests.SetKeepAlive(t.Context(), KeepAliveRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Every: 2 * every, Probe: keepAliveProbe, By: "application test"})
	if want := sharedSlot(h.context.ID, h.clock(), 2*every, within); err != nil || !set.NextAt.Equal(want) {
		t.Errorf("set through the edge the slot is %s, %v; want %s", set.NextAt, err, want)
	}

	// LONG OVERDUE, as after a control plane that was down: the next is the first shared one from now.
	h = newKeepAliveHarness(t, WithSharedSlots(within))

	k, _ = h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()) + 2*every + 37*time.Minute)
	h.pass(t)

	late, run := h.keepAlive(t)
	if want := sharedSlot(h.context.ID, h.clock(), every, within); run == nil || !late.NextAt.Equal(want) {
		t.Errorf("an overdue slot ran %+v and the next is %s, want %s", run, late.NextAt, want)
	}
}

// crowd is n contexts of one application, each READY and kept alive every 6 hours, on a controller
// whose slots are shared, whose host has room for four sessions.
func crowd(t *testing.T, n int) (*contextHarness, []string) {
	t.Helper()

	h := newKeepAliveHarness(t, WithSharedSlots(10*time.Minute))
	if err := h.c.ClearKeepAlive(t.Context(), h.app.ID, h.context.ID); err != nil {
		t.Fatalf("ClearKeepAlive: %v", err)
	}

	// AN HOUR BEFORE THE SHARED SLOTS, which fall within ten minutes of 18:00.
	h.advance(5 * time.Hour)

	var ids []string

	h.app, ids = h.keptContexts(t, "crowd", n)

	return h, ids
}

// keptContexts is an application with n contexts, each READY and kept alive every 6 hours.
func (h *contextHarness) keptContexts(t *testing.T, name string, n int) (alloc.Application, []string) {
	t.Helper()

	quotas := application.Quotas{Contexts: 100, ConcurrentSessions: 100, SessionsPerMinute: 100}

	app, err := h.a.CreateApplication(t.Context(), alloc.NewApplication{Name: name,
		Owner:  alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: quotas, Ceilings: quotas, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	var ids []string

	for i := range n {
		made, err := h.a.CreateBrowserContext(t.Context(), alloc.BrowserContextRequest{ApplicationID: app.ID,
			ExternalID: fmt.Sprintf("user-%d", i), Chosen: h.context.Chosen})
		if err != nil {
			t.Fatalf("CreateBrowserContext: %v", err)
		}

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: app.ID, ContextID: made.ID, Persist: true})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		h.pass(t)

		if _, err := h.c.SetKeepAlive(t.Context(), KeepAliveRequest{ApplicationID: app.ID, ContextID: made.ID,
			Every: 6 * time.Hour, Probe: keepAliveProbe, By: "application test"}); err != nil {
			t.Fatalf("SetKeepAlive: %v", err)
		}

		ids = append(ids, made.ID)
	}

	return app, ids
}

// MORE CONTEXTS DUE ON ONE WAKE THAN THE HOST HAS ROOM FOR RUN IN TURN: every one runs once, none is
// skipped, one whose probe never answers costs no other its slot, and the idle judge never lets
// the host stop before the last has run.
func TestContextsSharingAWakeRunInTurn(t *testing.T) {
	t.Parallel()

	const contexts, room, step = 50, 4, 30 * time.Second

	h, ids := crowd(t, contexts)

	// ONE CONTEXT'S PROBE FAILS, every time it is asked.
	failing := ids[contexts/2]

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserProbe] = func(c nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		if s, err := h.a.BrowserSession(t.Context(), c.Browser.Session); err != nil || s.ContextID == failing {
			return nodeapi.CommandResult{Error: "it did not answer"}
		}

		return probedAs(browser.SignInSignedIn, "")(c)
	}
	h.wire.mu.Unlock()

	// ALL DUE AT ONCE, the worst a shared wake brings: past every offset.
	h.advance(time.Hour + 10*time.Minute)

	// first is each context's first run that ended: the failing one's own retry, later, may meet a full
	// host and back off, which is no other's business.
	began, most, first := h.clock(), 0, map[string]*browser.KeepAliveRun{}

	for {
		// THE FAILING PROBE IS WHAT A PASS MAY MEET, and nothing else.
		if err := h.passed(t); err != nil && !strings.Contains(err.Error(), "it did not answer") {
			t.Fatalf("a pass: %v", err)
		}

		f, err := h.a.IdleLedger(t.Context())
		if err != nil {
			t.Fatalf("IdleLedger: %v", err)
		}

		most = max(most, f.OpenSessions)

		for _, id := range ids {
			_, run, err := h.c.KeepAliveOf(t.Context(), h.app.ID, id)
			if err != nil {
				t.Fatalf("KeepAliveOf: %v", err)
			}

			if run != nil && !run.EndedAt.IsZero() && first[id] == nil {
				first[id] = run
			}
		}

		left := len(ids) - len(first)
		if left == 0 {
			break
		}

		// WHAT KEEPS THE HOST UP: an open session, or a slot due too soon to stop for.
		if f.OpenSessions == 0 && (f.NextKeepAlive.IsZero() || f.NextKeepAlive.Sub(h.clock()) >= idlestop.StartupLead+idlestop.MinWakeLead) {
			t.Fatalf("%s in, %d contexts have not run and nothing keeps the host up; the next slot is %s", h.clock().Sub(began),
				left, f.NextKeepAlive)
		}

		if h.clock().Sub(began) > turnWait {
			t.Fatalf("%d contexts have not run after %s", left, turnWait)
		}

		h.advance(step)
	}

	t.Logf("%d contexts, room for %d: %s", contexts, most, h.clock().Sub(began))

	if most != room {
		t.Errorf("at most %d sessions ran at once, want the host's %d: the test does not crowd it", most, room)
	}

	for _, id := range ids {
		run := first[id]

		k, _, err := h.c.KeepAliveOf(t.Context(), h.app.ID, id)
		if err != nil {
			t.Fatalf("KeepAliveOf: %v", err)
		}

		if run.SessionID == "" || run.Slot.After(began) {
			t.Errorf("context %s ran %+v, want its shared slot run by a session", id, run)
		}

		want := browser.SignInSignedIn
		if id == failing {
			want = browser.SignInUnknown
		}

		if run.Answer != want {
			t.Errorf("context %s answered %q, want %q", id, run.Answer, want)
		}

		if id != failing && !k.NextAt.Equal(run.Slot.Add(6*time.Hour)) {
			t.Errorf("context %s's next slot is %s, want an interval past %s", id, k.NextAt, run.Slot)
		}
	}
}

// A SLOT WAITS ITS TURN FOR AN HOUR AND NO LONGER, and only once: crowded for good, it is skipped and
// backs off, so it does not hold its host up; and one with no golden to run never waits.
func TestASlotWaitsItsTurnForAnHourAtMost(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t, WithSharedSlots(10*time.Minute))
	outlastSlots(t, h, WithSharedSlots(10*time.Minute))

	for range 3 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	k, _ := h.keepAlive(t)

	// FIRST TRIED LONG AFTER IT WAS DUE, as one the deployment's cap held is: its hour begins there.
	h.advance(k.NextAt.Sub(h.clock()) + 2*turnWait)
	h.pass(t)
	h.advance(time.Hour - time.Second)
	h.pass(t)

	if waiting, _ := h.keepAlive(t); !waiting.NextAt.Equal(k.NextAt) || waiting.Attempts != 0 {
		t.Fatalf("within the hour the slot is %+v, want it still due at %s", waiting, k.NextAt)
	}

	h.advance(time.Second)
	h.pass(t)

	skipped, run := h.keepAlive(t)
	if run == nil || run.Reason != browser.RunQuota || skipped.Attempts != 1 ||
		skipped.NextAt.Before(h.clock().Add(browser.RetryAfter(0, k.Every))) {
		t.Fatalf("after the hour the slot ran %+v and is %+v, want it skipped to its back-off", run, skipped)
	}

	// ITS SECOND TRY WAITS FOR NOTHING.
	h.advance(skipped.NextAt.Sub(h.clock()))
	h.pass(t)

	if again, _ := h.keepAlive(t); again.Attempts != 2 || !again.NextAt.After(h.clock()) {
		t.Errorf("its second try left it %+v, want it skipped at once", again)
	}

	c := &Controller{Requests: &Requests{now: h.clock, shareSlots: time.Minute}}
	old := browser.KeepAlive{NextAt: h.clock().Add(-24 * time.Hour)}

	if c.waitsItsTurn(old, browser.RunNoCapacity, fmt.Errorf("%w: %w", ErrNoGolden, alloc.ErrNoCapacity)) {
		t.Error("a slot with no golden to run waits its turn")
	}

	// REFUSED BY A CLOCK SET BACK SINCE.
	old.RefusedAt = h.clock().Add(time.Second)
	if c.waitsItsTurn(old, browser.RunNoCapacity, alloc.ErrNoCapacity) {
		t.Error("a slot refused at a time still to come waits for it")
	}
}

// A SLOT'S HOUR IS COUNTED ONCE (#2535): a control plane begun again within it gives it no other, nor does
// the same keep-alive set again once the slot has been skipped.
func TestASlotsHourIsCountedOnce(t *testing.T) {
	t.Parallel()

	h := newKeepAliveHarness(t, WithSharedSlots(10*time.Minute))
	outlastSlots(t, h, WithSharedSlots(10*time.Minute))

	for range 3 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	k, _ := h.keepAlive(t)
	h.advance(k.NextAt.Sub(h.clock()))
	h.pass(t)

	refused := h.clock()
	if waiting, _ := h.keepAlive(t); !waiting.NextAt.Equal(k.NextAt) || !waiting.RefusedAt.Equal(refused) {
		t.Fatalf("the slot with no room is %+v, want it due still and refused at %s", waiting, refused)
	}

	// BEGUN AGAIN HALF AN HOUR IN: the ledger holds when it was refused.
	h.advance(30 * time.Minute)
	outlastSlots(t, h, WithSharedSlots(10*time.Minute))
	h.pass(t)

	if waiting, _ := h.keepAlive(t); !waiting.NextAt.Equal(k.NextAt) || !waiting.RefusedAt.Equal(refused) {
		t.Fatalf("half an hour in the slot is %+v, want it due still and refused at %s", waiting, refused)
	}

	h.advance(30 * time.Minute)
	h.pass(t)

	skipped, run := h.keepAlive(t)
	if run == nil || run.Reason != browser.RunQuota || skipped.Attempts != 1 {
		t.Fatalf("an hour after its first refusal the slot ran %+v and is %+v, want it skipped", run, skipped)
	}

	// SET AGAIN AS IT WAS, which forgets its attempts.
	if _, err := h.c.SetKeepAlive(t.Context(), KeepAliveRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Every: skipped.Every, Probe: skipped.Probe, By: "application test"}); err != nil {
		t.Fatalf("SetKeepAlive: %v", err)
	}

	if again, _ := h.keepAlive(t); again.Attempts != 0 || !again.NextAt.Equal(skipped.NextAt) {
		t.Fatalf("set again it is %+v, want no attempts and its slot kept", again)
	}

	h.advance(skipped.NextAt.Sub(h.clock()))
	h.pass(t)

	if again, _ := h.keepAlive(t); again.Attempts != 1 || !again.NextAt.After(h.clock()) {
		t.Errorf("its retry, set again, is %+v, want it skipped at once", again)
	}
}

// ONE APPLICATION'S CONTEXTS WAITING FOR ITS QUOTA HOLD UP NO OTHER'S, however many of them are more
// overdue: with room on the host, the other's runs in the first pass.
func TestAnApplicationAtItsQuotaHoldsUpNoOther(t *testing.T) {
	t.Parallel()

	h, _ := crowd(t, keepAlivesAPass+4)
	other, ids := h.keptContexts(t, "other", 1)

	one := 1
	if _, err := h.a.SetApplicationQuotas(t.Context(), h.app.ID, alloc.QuotaChange{ConcurrentSessions: &one},
		h.app.Quotas, "operator ops"); err != nil {
		t.Fatalf("SetApplicationQuotas: %v", err)
	}

	h.advance(time.Hour + 10*time.Minute)

	// THE OTHER'S IS THE LEAST OVERDUE of them all.
	if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE browser_keepalive_schedules SET next_at = (SELECT MAX(next_at)
			FROM browser_keepalive_schedules) WHERE context_id = $1`, ids[0])
		if err == nil {
			_, err = tx.ExecContext(t.Context(), `UPDATE browser_keepalive_schedules SET next_at = (SELECT MIN(next_at)
				FROM browser_keepalive_schedules) WHERE context_id <> $1`, ids[0])
		}

		return err
	}); err != nil {
		t.Fatalf("order the slots: %v", err)
	}

	h.pass(t)

	if _, run, err := h.c.KeepAliveOf(t.Context(), other.ID, ids[0]); err != nil || run == nil || run.SessionID == "" {
		t.Errorf("the other application's context ran %+v, %v; want its session in the first pass", run, err)
	}

	if f, err := h.a.IdleLedger(t.Context()); err != nil || f.OpenSessions != 2 {
		t.Errorf("%d sessions are open, %v; want one of each application", f.OpenSessions, err)
	}
}
