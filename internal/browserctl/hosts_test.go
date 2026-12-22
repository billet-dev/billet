package browserctl

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// recordingHarness is a harness whose application's window is open for an hour, its node answering
// a hosts read with answer.
func recordingHarness(t *testing.T, answer func(nodeapi.WorkspaceCommand) nodeapi.CommandResult) *harness {
	t.Helper()

	h := newHarness(t)
	h.wire.answer[nodeapi.CommandBrowserHosts] = answer

	if err := h.a.SetHostRecording(t.Context(), h.app.ID, h.clock().Add(time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	return h
}

// startedAndReleased starts a session of h's application, releases it, and runs each step.
func startedAndReleased(t *testing.T, h *harness) browser.Session {
	t.Helper()

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)
	h.pass(t)

	return s
}

// kindsAsked is every command h's node was asked, in order.
func kindsAsked(h *harness) []nodeapi.CommandKind {
	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()

	return slices.Clone(h.wire.asked)
}

// A RECORDING SESSION STARTS RECORDING, AND ITS RELEASE READS ITS HOSTS ONCE, BEFORE ITS STOP
// (#1587): the start carries the ask and is held to a process that records; the read is asked of
// the launch the session started, at that wire, before the destroy; what it answered is the
// record; and nothing asks again.
func TestARecordingSessionsHostsAreReadOnceBeforeItsStop(t *testing.T) {
	t.Parallel()

	h := recordingHarness(t, func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Hosts: &nodeapi.BrowserHosts{
			Hosts: []nodeapi.BrowserHost{{Host: "www.example.com", Requests: 2, Answered: true}}, NotHostnames: 1}}}
	})

	s := startedAndReleased(t, h)

	if launch, fence, _ := h.wire.lastOf(nodeapi.CommandBrowserLaunch); !launch.Browser.RecordHosts ||
		fence.MinWire < nodeapi.VersionBrowserRecordHosts {
		t.Errorf("the start carried record %t at wire %d, want recording at %d", launch.Browser.RecordHosts,
			fence.MinWire, nodeapi.VersionBrowserRecordHosts)
	}

	read, fence, asked := h.wire.lastOf(nodeapi.CommandBrowserHosts)
	if !asked || read.Browser == nil || read.Browser.Session != s.ID || read.Browser.Launch != "launch-1" ||
		fence.MinWire != nodeapi.VersionBrowserRecordHosts {
		t.Fatalf("the read asked %+v at wire %d, want the session's launch at %d", read.Browser, fence.MinWire,
			nodeapi.VersionBrowserRecordHosts)
	}

	order := kindsAsked(h)
	if i, j := slices.Index(order, nodeapi.CommandBrowserHosts), slices.Index(order, nodeapi.CommandWorkspaceDestroy); i < 0 ||
		j < i {
		t.Errorf("the commands were %v, want the read before the destroy", order)
	}

	recs, err := h.a.SessionHostRecordsOf(t.Context(), h.app.ID, 10)
	if err != nil || len(recs) != 1 || recs[0].State != alloc.HostsRecorded || recs[0].NotHostnames != 1 ||
		!slices.Equal(recs[0].Hosts, []alloc.SessionHost{{Host: "www.example.com", Requests: 2, Answered: true}}) {
		t.Fatalf("the record is %+v, %v", recs, err)
	}

	h.pass(t)

	if n := h.wire.count(nodeapi.CommandBrowserHosts); n != 1 {
		t.Errorf("the hosts were asked %d times, want once", n)
	}

	if got := h.session(t, s.ID); got.State != browser.StateReleased {
		t.Errorf("the session reads %s, want released", got.State)
	}
}

// A READ THAT FAILS NEVER HOLDS THE RELEASE (#1587): its record says unread, and the session is
// stopped all the same; so is an answer that is not a record.
func TestAHostsReadThatFailsNeverHoldsTheRelease(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]func(nodeapi.WorkspaceCommand) nodeapi.CommandResult{
		"refused": func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{Error: "read the hosts of session: the browser is not running"}
		},
		"not a record": func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Hosts: &nodeapi.BrowserHosts{
				Hosts: []nodeapi.BrowserHost{{Host: "a.example.com", Requests: 0}}}}}
		},
		"silent": func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := recordingHarness(t, answer)
			s := startedAndReleased(t, h)

			if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok ||
				rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsUnread {
				t.Errorf("the record is %+v, %t, %v; want unrecorded, unread", rec, ok, err)
			}

			if got := h.session(t, s.ID); got.State != browser.StateReleased ||
				h.wire.count(nodeapi.CommandWorkspaceDestroy) == 0 {
				t.Errorf("the session reads %s after %v, want released", got.State, kindsAsked(h))
			}
		})
	}
}

// sessionPhase is s's compute's phase.
func sessionPhase(t *testing.T, h *harness, id string) workspace.Phase {
	t.Helper()

	cmp, err := h.a.WorkspaceCompute(t.Context(), h.session(t, id).ComputeID)
	if err != nil {
		t.Fatal(err)
	}

	return cmp.Phase
}

// setOffline takes h's node away, or brings it back.
func setOffline(h *harness, away bool) {
	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()

	h.wire.offline = away
}

// A READ WHOSE NODE IS AWAY STAYS OWED (#2316): a session released while its node restarts is not
// asked, nor settled unread, its compute left running, and is read once its node is back; past
// hostsAwaitNode from its release's request (never its start's) with its node still away, it is
// settled unread and the release goes on.
func TestAReadWhoseNodeIsAwayStaysOwed(t *testing.T) {
	t.Parallel()

	answer := func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Hosts: &nodeapi.BrowserHosts{
			Hosts: []nodeapi.BrowserHost{{Host: "www.example.com", Requests: 1, Answered: true}}}}}
	}

	// RELEASED WHILE ITS NODE RESTARTS, then the node is back.
	h := recordingHarness(t, answer)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)
	setOffline(h, true)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)
	h.pass(t)

	if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok || rec.State != alloc.HostsToRead {
		t.Fatalf("the record while its node is away is %+v, %t, %v; want still to read", rec, ok, err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserHosts); n != 0 {
		t.Fatalf("a node away was asked the hosts %d times", n)
	}

	if phase := sessionPhase(t, h, s.ID); phase != workspace.PhaseRunning {
		t.Fatalf("the compute while its read is owed is %s, want running", phase)
	}

	setOffline(h, false)
	h.pass(t)
	h.pass(t)

	if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok || rec.State != alloc.HostsRecorded {
		t.Errorf("the record once its node is back is %+v, %t, %v; want recorded", rec, ok, err)
	}

	// STILL AWAY PAST ITS BOUND, counted from the release: a session that ran a while first.
	away := recordingHarness(t, answer)

	gone, err := away.c.Start(t.Context(), StartRequest{ApplicationID: away.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	away.pass(t)
	away.advance(hostsAwaitNode)
	setOffline(away, true)

	if err := away.c.Release(t.Context(), gone.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	away.pass(t)
	away.advance(hostsAwaitNode - time.Second)
	away.pass(t)

	if rec, ok, err := away.a.SessionHostRecordOf(t.Context(), gone.ID); err != nil || !ok || rec.State != alloc.HostsToRead {
		t.Fatalf("the record a second short of its bound is %+v, %t, %v; want still to read", rec, ok, err)
	}

	if phase := sessionPhase(t, away, gone.ID); phase != workspace.PhaseRunning {
		t.Fatalf("the compute a second short of its bound is %s, want running", phase)
	}

	away.advance(2 * time.Second)
	away.pass(t)

	if rec, ok, err := away.a.SessionHostRecordOf(t.Context(), gone.ID); err != nil || !ok ||
		rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsUnread {
		t.Errorf("the record with its node away past its bound is %+v, %t, %v; want unrecorded, unread", rec, ok, err)
	}

	if phase := sessionPhase(t, away, gone.ID); phase != workspace.PhaseStopping {
		t.Errorf("the compute past its bound is %s, want stopping: the release goes on", phase)
	}
}

// A READ ITS NODE WAS NEVER HANDED IS GIVEN BACK (#2316): a node that withdrew between the target
// check and the dispatch answers, by the plane, that it never took the command, and is away; the
// read is owed again, not spent, and asked once the node is back.
func TestAReadItsNodeWasNeverHandedIsGivenBack(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		h      *harness
		handed bool
	)

	// The fake calls an answer under its own lock, so the node goes away here as it would
	// between the target check and the dispatch.
	h = recordingHarness(t, func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		mu.Lock()
		defer mu.Unlock()

		if !handed {
			handed = true
			h.wire.offline = true

			return nodeapi.CommandResult{Error: "no node process took the command",
				Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}
		}

		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Hosts: &nodeapi.BrowserHosts{
			Hosts: []nodeapi.BrowserHost{{Host: "www.example.com", Requests: 1, Answered: true}}}}}
	})

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok || rec.State != alloc.HostsToRead {
		t.Fatalf("the record after a read its node never took is %+v, %t, %v; want to read again", rec, ok, err)
	}

	setOffline(h, false)
	h.pass(t)
	h.pass(t)

	if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok || rec.State != alloc.HostsRecorded {
		t.Errorf("the record once its node took the read is %+v, %t, %v; want recorded", rec, ok, err)
	}
}

// A READ GIVEN BACK OUTLIVES ITS PASS'S CANCELLATION (#2316): a controller stopping gracefully
// cancels the pass whose read the plane then proves undelivered, and the give-back is still
// written, so the next controller asks the read rather than settling it unread.
func TestAReadGivenBackOutlivesItsPasssCancellation(t *testing.T) {
	t.Parallel()

	var (
		h      *harness
		cancel context.CancelFunc
	)

	h = recordingHarness(t, func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		h.wire.offline = true

		cancel()

		return nodeapi.CommandResult{Error: "no node process took the command",
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}
	})

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	ctx, stop := context.WithCancel(t.Context())
	cancel = stop

	if err := h.c.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	_ = h.c.Wait() //nolint:errcheck // the pass was cancelled, which is the test's

	if n := h.wire.count(nodeapi.CommandBrowserHosts); n != 1 {
		t.Fatalf("the read was asked %d times, want once", n)
	}

	if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok || rec.State != alloc.HostsToRead {
		t.Errorf("the record after a cancelled pass's undelivered read is %+v, %t, %v; want to read again", rec, ok, err)
	}
}

// persistingReleasedAway is a recording, persisting session released while its node is away.
func persistingReleasedAway(t *testing.T) (*contextHarness, browser.Session) {
	t.Helper()

	h := newContextHarness(t)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserHosts] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Hosts: &nodeapi.BrowserHosts{
			Hosts: []nodeapi.BrowserHost{{Host: "www.example.com", Requests: 1, Answered: true}}}}}
	}
	h.wire.mu.Unlock()

	if err := h.a.SetHostRecording(t.Context(), h.app.ID, h.clock().Add(time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)
	setOffline(h.harness, true)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if n := h.wire.count(nodeapi.CommandBrowserSave); n != 0 {
		t.Fatalf("a save was asked %d times while its session's read was owed", n)
	}

	if phase := sessionPhase(t, h.harness, s.ID); phase != workspace.PhaseRunning {
		t.Fatalf("the compute while its read is owed is %s, want running", phase)
	}

	return h, s
}

// A PERSISTING SESSION'S READ IS HELD FOR HALF ITS SAVE'S BOUND AT MOST (#2316): its profile, its end
// user's sign-in, outranks a record that decides nothing. With its node away past the first half of
// save_timeout, the read is settled unread and the save is asked, keeping the second half; with its
// node back within it, the read is asked first, then the save, which is kept; and with its node back
// only past it, the read is never asked.
func TestAPersistingSessionsReadIsHeldForHalfItsSavesBoundAtMost(t *testing.T) {
	t.Parallel()

	// AWAY PAST HALF THE BOUND (save_timeout is 2m in the harness).
	h, s := persistingReleasedAway(t)

	h.advance(time.Minute - time.Second)
	h.pass(t)

	if n := h.wire.count(nodeapi.CommandBrowserSave); n != 0 {
		t.Fatalf("a second short of half its save's bound, a save was asked %d times", n)
	}

	h.advance(2 * time.Second)
	h.pass(t)

	if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok ||
		rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsUnread {
		t.Errorf("the record past half its save's bound is %+v, %t, %v; want unrecorded, unread", rec, ok, err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserSave); n == 0 {
		t.Errorf("past half its save's bound the save was not asked: %v", kindsAsked(h.harness))
	}

	// BACK WITHIN IT.
	back, kept := persistingReleasedAway(t)

	back.advance(30 * time.Second)
	setOffline(back.harness, false)
	back.pass(t)
	back.pass(t)

	if rec, ok, err := back.a.SessionHostRecordOf(t.Context(), kept.ID); err != nil || !ok ||
		rec.State != alloc.HostsRecorded {
		t.Errorf("the record once its node is back is %+v, %t, %v; want recorded", rec, ok, err)
	}

	order := kindsAsked(back.harness)
	read, save := slices.Index(order, nodeapi.CommandBrowserHosts), slices.Index(order, nodeapi.CommandBrowserSave)

	if read < 0 || save < 0 || save < read {
		t.Errorf("the commands were %v, want the hosts read before the save", order)
	}

	if v := back.view(t); v.Status != browser.StatusReady {
		t.Errorf("the context once its node is back reads %s with %+v, want ready", v.Status, v.Newest)
	}

	// BACK ONLY PAST IT, no pass between: the read is never asked, so the save keeps the rest.
	late, missed := persistingReleasedAway(t)

	late.advance(time.Minute + time.Second)
	setOffline(late.harness, false)
	late.pass(t)

	if n := late.wire.count(nodeapi.CommandBrowserHosts); n != 0 {
		t.Errorf("a node back past half its session's save's bound was asked the hosts %d times", n)
	}

	if rec, ok, err := late.a.SessionHostRecordOf(t.Context(), missed.ID); err != nil || !ok ||
		rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsUnread {
		t.Errorf("the record of a node back past its bound is %+v, %t, %v; want unrecorded, unread", rec, ok, err)
	}

	if n := late.wire.count(nodeapi.CommandBrowserSave); n == 0 {
		t.Errorf("a node back past its bound was not asked the save: %v", kindsAsked(late.harness))
	}
}

// A CONTROLLER THAT KEEPS NO CONTEXTS LETS A WRITER GO WHILE A READ IS OWED (#2316): as its save
// would at once, asking the node nothing, so the context is not held for the read's bound.
func TestAControllerThatKeepsNoContextsLetsAWriterGoWhileAReadIsOwed(t *testing.T) {
	t.Parallel()

	h, s := persistingReleasedAway(t)

	c, err := New(h.a, h.wire, &config.BrowsersConfig{GoldenImages: []string{image}}, nil, WithClock(h.clock),
		WithAbsence(time.Minute, 2*time.Minute), WithDeny(harnessDeny))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c
	h.pass(t)

	if got := h.session(t, s.ID); got.Persist || !strings.Contains(got.Detail, "keeps no browser contexts") {
		t.Errorf("the session after a controller keeping no contexts reads persist %t (%q), want its save let go",
			got.Persist, got.Detail)
	}

	if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok || rec.State != alloc.HostsToRead {
		t.Errorf("the record is %+v, %t, %v; want still to read", rec, ok, err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserSave); n != 0 {
		t.Errorf("a save was asked %d times", n)
	}

	if phase := sessionPhase(t, h.harness, s.ID); phase != workspace.PhaseRunning {
		t.Errorf("the compute while its read is owed is %s, want running", phase)
	}
}

// A READ A PRESENT NODE NEVER TOOK IS SPENT, NOT OWED (#2316): a node still registered that never
// took the read (its queue's bound passed on a busy node, or a process at a wire that records no
// hosts) is answered not attempted by the plane, and the read is settled unread at once, the release
// going on, never held for it, so its save is not held either.
func TestAReadAPresentNodeNeverTookIsSpent(t *testing.T) {
	t.Parallel()

	for _, wire := range []int{0, nodeapi.VersionBrowserRecordHosts - 1} {
		h := recordingHarness(t, func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{Error: "no node process took the command",
				Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}}
		})

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		h.wire.mu.Lock()
		h.wire.wire = wire
		h.wire.mu.Unlock()

		if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		h.pass(t)

		if rec, ok, err := h.a.SessionHostRecordOf(t.Context(), s.ID); err != nil || !ok ||
			rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsUnread {
			t.Errorf("wire %d: the record a present node never took is %+v, %t, %v; want unrecorded, unread",
				wire, rec, ok, err)
		}

		if phase := sessionPhase(t, h, s.ID); phase == workspace.PhaseRunning {
			t.Errorf("wire %d: the compute after a read a present node never took is still running", wire)
		}
	}
}

// A SESSION WHOSE ENGINE OR HOST CANNOT RECORD RUNS UNRECORDED AND SAYS WHY (#1587): an engine
// that answers its start too old is recorded so, and a host whose process is older than the
// recording's wire is started without asking, recorded as the node's age; neither is asked its
// hosts at its release.
func TestASessionThatCannotRecordRunsUnrecordedAndSaysWhy(t *testing.T) {
	t.Parallel()

	engine := recordingHarness(t, nil)
	engine.wire.answer[nodeapi.CommandBrowserLaunch] = func(b nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		res := aStartedBrowser(b)
		res.Workspace.Browser.HostsUnrecorded = nodeapi.HostsUnrecordedEngineTooOld

		return res
	}

	s := startedAndReleased(t, engine)

	if rec, _, err := engine.a.SessionHostRecordOf(t.Context(), s.ID); err != nil ||
		rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsEngineTooOld {
		t.Errorf("an engine too old left record %+v, %v; want unrecorded, %s", rec, err, alloc.HostsEngineTooOld)
	}

	if n := engine.wire.count(nodeapi.CommandBrowserHosts); n != 0 {
		t.Errorf("a session its engine records nothing of was asked its hosts %d times", n)
	}

	node := recordingHarness(t, nil)
	node.wire.wire = nodeapi.VersionBrowserRecordHosts - 1

	s = startedAndReleased(t, node)

	if launch, _, asked := node.wire.lastOf(nodeapi.CommandBrowserLaunch); !asked || launch.Browser.RecordHosts {
		t.Errorf("a start on an older host carried record %t, want none", launch.Browser.RecordHosts)
	}

	if rec, _, err := node.a.SessionHostRecordOf(t.Context(), s.ID); err != nil ||
		rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsNodeTooOld {
		t.Errorf("an older host left record %+v, %v; want unrecorded, %s", rec, err, alloc.HostsNodeTooOld)
	}

	if n := node.wire.count(nodeapi.CommandBrowserHosts); n != 0 {
		t.Errorf("a session on an older host was asked its hosts %d times", n)
	}
}

// A PERSISTING SESSION'S HOSTS ARE READ BEFORE ITS SAVE (#1587), since the save stops its
// browser: a read after it could only be unread.
func TestAPersistingSessionsHostsAreReadBeforeItsSave(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	if err := h.a.SetHostRecording(t.Context(), h.app.ID, h.clock().Add(time.Hour), "operator ops"); err != nil {
		t.Fatalf("SetHostRecording: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	order := kindsAsked(h.harness)
	read, save := slices.Index(order, nodeapi.CommandBrowserHosts), slices.Index(order, nodeapi.CommandBrowserSave)

	if read < 0 || save < 0 || save < read {
		t.Errorf("the commands were %v, want the hosts read before the save", order)
	}
}

// A RECORDING SESSION NEVER HANDED TO ITS HOST NEVER STARTED, AND ONE THAT MAY HAVE IS UNREAD
// (#1587): a release before any start settles never_started; one whose start was asked and
// recorded nothing (a host that did not answer it) settles unread, since its browser may run.
func TestARecordWhoseBrowserCannotBeAskedSaysWhetherItCouldHaveRun(t *testing.T) {
	t.Parallel()

	placed := recordingHarness(t, nil)

	s, err := placed.c.Start(t.Context(), StartRequest{ApplicationID: placed.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := placed.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	placed.pass(t)

	if rec, _, err := placed.a.SessionHostRecordOf(t.Context(), s.ID); err != nil ||
		rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsNeverStarted {
		t.Errorf("a session released before its start left record %+v, %v; want never_started", rec, err)
	}

	asked := recordingHarness(t, nil)
	asked.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{Error: "no node process took the command: node did not answer"}
	}

	s, err = asked.c.Start(t.Context(), StartRequest{ApplicationID: asked.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// THE START'S PASS SAYS IT COULD NOT TELL, which is the case under test.
	if err := asked.passed(t); err == nil {
		t.Fatal("a start no host answered was taken as started")
	}

	cmp, err := asked.a.WorkspaceCompute(t.Context(), asked.session(t, s.ID).ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if err := asked.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	_ = asked.passed(t) //nolint:errcheck // the release's own pass may still say its start was not told; the record is the assertion

	if rec, _, err := asked.a.SessionHostRecordOf(t.Context(), s.ID); err != nil ||
		rec.State != alloc.HostsNotRecord || rec.Reason != alloc.HostsUnread {
		t.Errorf("a session whose start was asked (compute %s) left record %+v, %v; want unread", cmp.Phase, rec, err)
	}
}
