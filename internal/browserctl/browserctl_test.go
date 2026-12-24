package browserctl

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

const (
	host        = "browser-host"
	store       = "ceph:test-fsid/cache"
	image       = "chrome@g20261206"
	holder      = "incarnation-one"
	fingerprint = "sha256:fingerprint"
	deployment  = "deployment-under-test"
)

// fakeWire is a node that answers each command by its kind, as scripted, and records
// every command it was asked.
type fakeWire struct {
	mu      sync.Mutex
	asked   []nodeapi.CommandKind
	bodies  []nodeapi.WorkspaceCommand
	fences  []nodeplane.WorkspaceDispatch
	nodes   []string
	answer  map[nodeapi.CommandKind]func(nodeapi.WorkspaceCommand) nodeapi.CommandResult
	offline bool
	// wire, when set, is the wire every host's process speaks; nodeapi.Version otherwise.
	wire int
	// on, when set, is the store every host's process is registered on, "" being none; its goldens' otherwise.
	on *string
	// held is the hosts whose commands wait until their channel closes.
	held map[string]chan struct{}
	// launched, when set, is told each browser launch's compute as it arrives, which then waits
	// for letGo to close: a node starting several beside each other.
	launched chan string
	letGo    chan struct{}
}

func (w *fakeWire) WorkspaceTargetOf(name string) (nodeplane.WorkspaceTarget, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.offline || (name != host && !slices.Contains(w.nodes, name)) {
		return nodeplane.WorkspaceTarget{}, false
	}

	wire := nodeapi.Version
	if w.wire != 0 {
		wire = w.wire
	}

	on := store
	if w.on != nil {
		on = *w.on
	}

	return nodeplane.WorkspaceTarget{Node: name, Incarnation: holder, Wire: wire,
		Provider: config.ProviderFirecracker, Store: on}, true
}

func (w *fakeWire) WorkspaceCommand(ctx context.Context, node string, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand, fence nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	w.mu.Lock()
	held, launched, letGo := w.held[node], w.launched, w.letGo
	w.mu.Unlock()

	if launched != nil && kind == nodeapi.CommandBrowserLaunch {
		select {
		case launched <- body.Compute:
		case <-ctx.Done():
			return nodeapi.CommandResult{}, "", ctx.Err()
		}

		select {
		case <-letGo:
		case <-ctx.Done():
			return nodeapi.CommandResult{}, "", ctx.Err()
		}
	}

	// A HELD HOST ANSWERS NOTHING until it is let go, as a host whose loop is busy.
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return nodeapi.CommandResult{}, "", ctx.Err()
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.asked = append(w.asked, kind)
	w.bodies = append(w.bodies, body)
	w.fences = append(w.fences, fence)

	if answer, ok := w.answer[kind]; ok {
		return answer(body), holder, nil
	}

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}, holder, nil
}

// lastOf is the body and fence of the last command of kind.
func (w *fakeWire) lastOf(kind nodeapi.CommandKind) (nodeapi.WorkspaceCommand, nodeplane.WorkspaceDispatch, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	for i := len(w.asked) - 1; i >= 0; i-- {
		if w.asked[i] == kind {
			return w.bodies[i], w.fences[i], true
		}
	}

	return nodeapi.WorkspaceCommand{}, nodeplane.WorkspaceDispatch{}, false
}

func (w *fakeWire) count(kind nodeapi.CommandKind) int {
	w.mu.Lock()
	defer w.mu.Unlock()

	n := 0

	for _, k := range w.asked {
		if k == kind {
			n++
		}
	}

	return n
}

// aStartedBrowser answers a browser launch as started.
func aStartedBrowser(b nodeapi.WorkspaceCommand) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Browser: &nodeapi.BrowserStarted{
		Launch: "launch-1", Product: "Chrome/157.0.8103.78", Identity: b.Browser.Identity, RestoreMillis: 3900,
		StartMillis: 4600,
	}}}
}

// stoppedNow answers a destroy as stopped.
func stoppedNow(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Stopped: true}}
}

type harness struct {
	// golden is the published browser golden.
	golden string
	a      *alloc.Allocator
	wire   *fakeWire
	c      *Controller
	app    alloc.Application
	now    time.Time
	mu     sync.Mutex
	// db is the ledger, for a test that writes what billet would not.
	db *state.DB
	// provider is its host's backend, and so its golden's.
	provider config.ProviderKind
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.now = h.now.Add(d)
}

// newHarness is newHarnessWith the allocator's own placement.
func newHarness(t *testing.T) *harness {
	t.Helper()

	return newHarnessWith(t)
}

// newHarnessWith is a ledger with one host that runs browser sessions, a published browser
// golden it holds the fingerprint of, an application, and a controller over a fake wire
// under a clock the test moves.
func newHarnessWith(t *testing.T, opts ...alloc.Option) *harness {
	t.Helper()

	return newHarnessOn(t, config.ProviderFirecracker, opts...)
}

// newHarnessOn is newHarnessWith with its host, and so its golden, of provider.
func newHarnessOn(t *testing.T, provider config.ProviderKind, opts ...alloc.Option) *harness {
	t.Helper()

	h := &harness{provider: provider, now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), wire: &fakeWire{answer: map[nodeapi.CommandKind]func(nodeapi.WorkspaceCommand) nodeapi.CommandResult{
		nodeapi.CommandBrowserLaunch:    aStartedBrowser,
		nodeapi.CommandWorkspaceDestroy: stoppedNow,
		nodeapi.CommandWorkspaceFind: func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Found: true, Running: true}}
		},
	}}}

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil,
		append([]alloc.Option{alloc.WithClock(h.clock)}, opts...)...)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	h.a, h.db = a, db

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: provider, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsBrowsers: true, BuildsGoldens: true,
		GoldenStore: store,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	cfg := &config.BrowsersConfig{GoldenImages: []string{image}}

	c, err := New(a, h.wire, cfg, nil, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute),
		WithDeny(harnessDeny))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c

	// EVERY WORKER A PASS STARTED IS WAITED FOR before the ledger closes, a test that
	// failed part-way included.
	t.Cleanup(func() {
		if err := h.c.Wait(); err != nil {
			t.Logf("what the workers met: %v", err)
		}
	})

	g, err := c.BuildGolden(t.Context(), image, 2, 4*config.GiB, "test")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	b, err := a.WorkspaceCompute(t.Context(), g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, holder)
	if err == nil {
		next, err = a.MarkComputeRunning(t.Context(), b.ID, next)
	}

	if err == nil {
		err = a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = a.PublishGolden(t.Context(), g.ID)
	}

	if err == nil {
		err = a.MarkGoldenCopy(t.Context(), g.ID, host, workspace.CopyPresent)
	}

	if err == nil {
		err = a.RecordNodeFingerprint(t.Context(), host, epoch, image, fingerprint)
	}

	if err != nil {
		t.Fatalf("publish the browser golden: %v", err)
	}

	h.golden = g.ID

	// ASKED OF ITS PASSKEYS ALREADY (#2452), so a start asks nothing of the wire that carries it; a
	// test of the asking forgets it.
	h.goldenPasskeys(t, g.ID, workspace.GoldenPasskeysRefused)

	h.app, err = a.CreateApplication(t.Context(), alloc.NewApplication{Name: "app",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 3, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	return h
}

func (h *harness) session(t *testing.T, id string) browser.Session {
	t.Helper()

	s, err := h.a.BrowserSession(t.Context(), id)
	if err != nil {
		t.Fatalf("BrowserSession: %v", err)
	}

	return s
}

// pass is one pass and every worker it started, answering what any of them met.
func (h *harness) passed(t *testing.T) error {
	t.Helper()

	if err := h.c.Pass(t.Context()); err != nil {
		return err
	}

	return h.c.Wait()
}

func (h *harness) pass(t *testing.T) {
	t.Helper()

	if err := h.passed(t); err != nil {
		t.Fatalf("a pass: %v", err)
	}
}

// harnessDeny is the operator's deny list the harness's controller is given.
var harnessDeny = []string{"198.51.100.0/24", "203.0.113.0/24"}

// A SESSION IS STARTED, RECORDED WITH WHAT ITS ENGINE VERIFIED, RELEASED ON ITS
// APPLICATION'S ASKING, AND ENDED ONLY ON ITS COMPUTE'S PROOF.
func TestASessionRunsAndEndsOnItsComputesProof(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	got := h.session(t, s.ID)
	if got.State != browser.StateRunning || got.Launch != "launch-1" || got.Product != "Chrome/157.0.8103.78" ||
		got.RestoreMillis != 3900 || got.StartMillis != 4600 {
		t.Fatalf("after its start the session reads %+v", got)
	}

	// THE START CARRIED THE SESSION AND ITS IDENTITY, LEARNING, AND A FULL WORKSPACE'S EGRESS
	// WITH THE OPERATOR'S DENY LIST (#1469), only to a process that applies them.
	body, fence, ok := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if !ok {
		t.Fatal("no start was sent")
	}

	if body.Browser == nil || body.Browser.Session != s.ID || !body.Browser.Learn || body.Browser.Open ||
		body.Browser.Identity != got.Asked {
		t.Errorf("the start carried %+v", body.Browser)
	}

	if body.Network == nil || !body.Network.Public || len(body.Network.Allow) != 0 ||
		len(body.Network.PreviewPorts) != 0 || !slices.Equal(body.Network.Deny, harnessDeny) {
		t.Errorf("the start's network is %+v, want every public destination refusing %v", body.Network, harnessDeny)
	}

	if fence.MinWire != nodeapi.VersionBrowserPublic {
		t.Errorf("the start went to a process at wire %d or newer, want %d", fence.MinWire,
			nodeapi.VersionBrowserPublic)
	}

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application "+h.app.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateReleased {
		t.Errorf("after its release and its compute's proof the session reads %s, want released", got.State)
	}

	if h.wire.count(nodeapi.CommandWorkspaceDestroy) != 1 {
		t.Errorf("the host was asked to destroy %d times, want once", h.wire.count(nodeapi.CommandWorkspaceDestroy))
	}

	// A SESSION'S VMM IS DESTROYED ONLY BY A PROCESS THAT KNOWS ONE.
	destroy, fence, _ := h.wire.lastOf(nodeapi.CommandWorkspaceDestroy)
	if destroy.Compute != got.ComputeID || fence.MinWire != nodeapi.VersionBrowserSessions {
		t.Errorf("the destroy named %s at wire %d, want %s at %d", destroy.Compute, fence.MinWire, got.ComputeID,
			nodeapi.VersionBrowserSessions)
	}
}

// A RELEASE ASKED IS NOT ENDED: while the host answers neither stopped nor gone, the
// session releases and stays charged.
func TestAReleaseWaitsForItsProof(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.wire.answer[nodeapi.CommandWorkspaceDestroy] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
	}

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

	got := h.session(t, s.ID)
	cmp, err := h.a.WorkspaceCompute(t.Context(), got.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if got.State != browser.StateReleasing || !cmp.Phase.Charged() {
		t.Errorf("a release with no proof left the session %s and its compute %s, want releasing and charged",
			got.State, cmp.Phase)
	}
}

// TIME ASKS AND NEVER DESTROYS: an idle session, one past its deadline and a start
// never proved by its bound each have their release asked, for its reason, and are
// destroyed only by the same stop an application's release takes.
func TestATimeoutAsksForTheRelease(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		started bool
		wait    time.Duration
		want    browser.ReleaseReason
		// ended is the state the session ends in: released when it ran, failed when it
		// never did.
		ended browser.State
	}{
		"idle": {true, config.DefaultBrowserIdleTimeout + time.Second, browser.ReleaseIdleTimeout,
			browser.StateReleased},
		"past its life": {true, config.DefaultBrowserLifetime + time.Second, browser.ReleaseAbsoluteTimeout,
			browser.StateReleased},
		"never started": {false, config.DefaultBrowserStartTimeout + time.Second, browser.ReleaseFailedStart,
			browser.StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			if !tc.started {
				// A NODE THAT NEVER ANSWERS WHETHER IT STARTED.
				h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
					return nodeapi.CommandResult{Error: "the guest did not answer", Workspace: &nodeapi.WorkspaceResult{}}
				}
			}

			s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			// A START THAT NEVER ANSWERS IS A PASS THAT SAYS SO; one that started is not.
			if err := h.passed(t); (err != nil) == tc.started {
				t.Fatalf("the first pass answered %v, for a start that answered %t", err, tc.started)
			}

			h.advance(tc.wait)

			h.pass(t)

			got := h.session(t, s.ID)
			if got.Reason != tc.want || got.RequestedBy != controllerName {
				t.Fatalf("after %s the session's release reads %q by %q, want %q by the controller", tc.wait,
					got.Reason, got.RequestedBy, tc.want)
			}

			if got.State != tc.ended || h.wire.count(nodeapi.CommandWorkspaceDestroy) == 0 {
				t.Errorf("the timed-out session reads %s after %d destroys; want %s, stopped and ended on the "+
					"host's proof", got.State, h.wire.count(nodeapi.CommandWorkspaceDestroy), tc.ended)
			}
		})
	}
}

// A SESSION OF A REMOVED APPLICATION HAS ITS RELEASE ASKED.
func TestARemovedApplicationsSessionsAreReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if _, err := h.a.RemoveApplication(t.Context(), h.app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.Reason != browser.ReleaseApplicationRemoved || got.State != browser.StateReleased {
		t.Errorf("a removed application's session reads %s for %q, want released for application_removed",
			got.State, got.Reason)
	}
}

// A START WHOSE NODE PROVED NOTHING STARTED FAILS THE SESSION, its compute refused.
func TestAStartThatProvedNothingFailsTheSession(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{Error: "chrome_absent", Workspace: &nodeapi.WorkspaceResult{NothingStarted: true}}
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateFailed || !strings.Contains(got.Detail, "chrome_absent") {
		t.Errorf("a session whose start proved nothing reads %s (%q), want failed with why", got.State, got.Detail)
	}
}

// A START WHOSE SESSION WAS NOT RECORDED IS ASKED AGAIN OF ITS NODE, which answers with
// its first answer; the same start, the same bytes.
func TestAStartRecordedRunningIsAskedForItsAnswerAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// THE COMPUTE RECORDED RUNNING AND THE SESSION NOT, as a controller that stopped
	// between the two leaves it.
	cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateRunning || got.Launch != "launch-1" {
		t.Errorf("a start asked again reads %+v, want running with its launch", got)
	}

	again, fence, ok := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if !ok || again.Browser == nil || again.Browser.Identity != s.Asked || again.Compute != s.ComputeID ||
		fence.Provider != config.ProviderFirecracker || fence.MinWire != nodeapi.VersionBrowserPublic {
		t.Errorf("the start asked again sent %+v fenced %+v, want the session's own identity, its compute and "+
			"its backend", again.Browser, fence)
	}
}

// AN IDENTITY IS CHECKED AS ITS ENGINE READS IT, and one that names a guest's own field
// is refused: a session learns those, never takes them.
func TestAnIdentityIsCheckedBeforeAnythingIsRecorded(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	chosen := DefaultIdentity()
	chosen.Locale, chosen.Languages, chosen.Timezone = "de-DE", []string{"de-DE", "de"}, "Europe/Berlin"

	raw, err := json.Marshal(chosen)
	if err != nil {
		t.Fatal(err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Identity: raw})
	if err != nil {
		t.Fatalf("Start with a chosen identity: %v", err)
	}

	asked, err := guestbrowser.DecodeChosenIdentity([]byte(s.Asked))
	if err != nil || asked.Timezone != "Europe/Berlin" {
		t.Errorf("the session asks %q (%v), want the identity chosen", s.Asked, err)
	}

	withGuest := chosen
	withGuest.CPUs = 64

	raw, err = json.Marshal(withGuest)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Identity: raw}); !errors.Is(err,
		alloc.ErrBrowserRefused) || !strings.Contains(err.Error(), "cpus") {
		t.Errorf("a start naming a guest's field = %v, want ErrBrowserRefused naming cpus", err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: 48 * time.Hour}); !errors.Is(
		err, alloc.ErrBrowserRefused) {
		t.Errorf("a start past the idle ceiling = %v, want ErrBrowserRefused", err)
	}

	// AND BELOW THE CONFIGURATION'S FLOOR, which would end it before its start was proved.
	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Lifetime: 10 * time.Second}); !errors.Is(
		err, alloc.ErrBrowserRefused) {
		t.Errorf("a start of a 10s lifetime = %v, want ErrBrowserRefused", err)
	}

	// NOTHING A REFUSAL ASKED WAS RECORDED: the one session is the one admitted.
	if open, err := h.a.OpenBrowserSessions(t.Context()); err != nil || len(open) != 1 {
		t.Errorf("after the refusals %d sessions are open (%v), want the one admitted", len(open), err)
	}

	unconfigured, err := NewRequests(h.a, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := unconfigured.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); !errors.Is(err,
		ErrNotConfigured) {
		t.Errorf("a start of an unconfigured plane = %v, want ErrNotConfigured", err)
	}
}

// A HOST WHOSE PROCESS IS BELOW THE START'S WIRE IS ASKED NOTHING FOR IT (#1469): a session
// placed there before the plane's upgrade is fetched no golden (its golden shared through its
// store and its host holding no copy, so one would be fetched) and sent no start, and waits
// charged for its start_timeout.
func TestAHostBelowTheStartsWireIsAskedNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	err := h.a.MarkGoldenShared(t.Context(), h.golden)
	if err == nil {
		err = h.a.MarkGoldenCopy(t.Context(), h.golden, host, workspace.CopyRemoved)
	}

	if err != nil {
		t.Fatalf("share the golden and remove its host's copy: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.wire.mu.Lock()
	h.wire.wire = nodeapi.VersionBrowserPublic - 1
	h.wire.mu.Unlock()

	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("runs node wire %d, and its "+
		"start needs %d", nodeapi.VersionBrowserPublic-1, nodeapi.VersionBrowserPublic)) {
		t.Errorf("a pass over a host below the start's wire = %v, want it said", err)
	}

	h.wire.mu.Lock()
	asked := len(h.wire.bodies)
	h.wire.mu.Unlock()

	if asked != 0 {
		t.Errorf("a host below the start's wire was asked %d commands", asked)
	}

	if got := h.session(t, s.ID); got.State != browser.StateStarting {
		t.Errorf("its session reads %s, want starting", got.State)
	}

	// NOR ASKED AGAIN FOR A START RECORDED RUNNING whose session was not, on a host rolled below
	// the start's wire since.
	cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), "runs node wire") {
		t.Errorf("a pass asking a start again of a host below its wire = %v, want it said", err)
	}

	// ITS PRESENCE IS STILL ASKED, which an older process answers; never its start.
	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("a host below the start's wire was asked its start again %d times", n)
	}

	if n := h.wire.count(nodeapi.CommandWorkspaceFind); n == 0 {
		t.Error("a running compute's presence was not asked of a host below the start's wire")
	}
}

// A HOST THAT DOES NOT ANSWER HOLDS UP ONLY ITS OWN SESSIONS: nothing is asked of it,
// and its session waits charged.
func TestAnUnreachableHostIsAskedNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.wire.offline = true

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("an unreachable host was asked %d launches", n)
	}

	if got := h.session(t, s.ID); got.State != browser.StateStarting {
		t.Errorf("a session on an unreachable host reads %s, want starting", got.State)
	}
}

// addHost registers another host on the same store, holding the golden and its
// fingerprint, that the wire reaches.
func (h *harness) addHost(t *testing.T, name string) {
	t.Helper()

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: name, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsBrowsers: true, GoldenStore: store,
	})
	if err == nil {
		err = h.a.RecordNodeFingerprint(t.Context(), name, epoch, image, fingerprint)
	}

	if err == nil {
		err = h.a.MarkGoldenCopy(t.Context(), h.golden, name, workspace.CopyPresent)
	}

	if err != nil {
		t.Fatalf("add host %s: %v", name, err)
	}

	h.wire.mu.Lock()
	h.wire.nodes = append(h.wire.nodes, name)
	h.wire.mu.Unlock()
}

// A HOST THAT DOES NOT ANSWER HOLDS UP ONLY ITS OWN SESSIONS: another host's session
// starts while it is held, a later pass hands the held host nothing more, and the held
// host's start finishes once it answers.
func TestASlowHostHoldsUpOnlyItsOwnSessions(t *testing.T) {
	t.Parallel()

	h := newHarnessWith(t, alloc.WithPlacement(config.PlacementSpread))

	held := make(chan struct{})

	h.wire.mu.Lock()
	h.wire.held = map[string]chan struct{}{host: held}
	h.wire.mu.Unlock()

	first, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start on the held host: %v", err)
	}

	h.addHost(t, "browser-host-2")

	second, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start on the other host: %v", err)
	}

	if cmp, err := h.a.WorkspaceCompute(t.Context(), second.ComputeID); err != nil || cmp.Node != "browser-host-2" {
		t.Fatalf("the second session was placed on %s (%v), want the other host", cmp.Node, err)
	}

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	// A FAILURE GUARD, never the condition: the other host's start is asked at once.
	deadline := time.Now().Add(10 * time.Second)
	for h.session(t, second.ID).State != browser.StateRunning {
		if time.Now().After(deadline) {
			t.Fatal("the other host's session did not start while the first host was held")
		}

		time.Sleep(10 * time.Millisecond)
	}

	if got := h.session(t, first.ID).State; got != browser.StateStarting {
		t.Fatalf("the held host's session reads %s, want starting", got)
	}

	// A LATER PASS LEAVES THE HELD HOST TO ITS WORKER: it is asked nothing more.
	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	close(held)

	if err := h.c.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 2 {
		t.Errorf("%d launches were asked, want one a host: a busy host was handed its session again", n)
	}

	if got := h.session(t, first.ID).State; got != browser.StateRunning {
		t.Errorf("the held host's session reads %s once it answered, want running", got)
	}
}

// A SESSION STARTS FROM THE NEWEST GOLDEN THAT CAN BE PLACED: one published since, whose
// fingerprint no host has, is passed over for the older one a host can restore.
func TestASessionFallsBackToAGoldenThatCanBePlaced(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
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

	// A FINGERPRINT NO HOST HAS.
	if err == nil {
		err = h.a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g2", Fingerprint: "sha256:other",
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(t.Context(), g.ID)
	}

	if err != nil {
		t.Fatalf("publish the newer golden: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if s.GoldenID != h.golden {
		t.Errorf("the session starts from golden %s, want the older %s a host can restore", s.GoldenID, h.golden)
	}
}

// ACTIVITY MOVES THE IDLE TIMEOUT: a session used four minutes in is not idle five
// minutes after it started, and is once five minutes pass without use.
func TestActivityMovesTheIdleTimeout(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	h.advance(4 * time.Minute)

	if err := h.a.RecordBrowserActivity(t.Context(), s.ID, h.clock()); err != nil {
		t.Fatalf("RecordBrowserActivity: %v", err)
	}

	h.advance(config.DefaultBrowserIdleTimeout - 4*time.Minute + time.Second)
	h.pass(t)

	if got := h.session(t, s.ID); got.Request != browser.RequestNone {
		t.Fatalf("a session used a minute ago has its release asked for %q", got.Reason)
	}

	h.advance(4 * time.Minute)
	h.pass(t)

	if got := h.session(t, s.ID); got.Reason != browser.ReleaseIdleTimeout {
		t.Errorf("a session unused for its idle timeout reads %q, want idle_timeout", got.Reason)
	}
}

// newController replaces the harness's controller with one that has seen nothing.
func (h *harness) newController(t *testing.T) {
	t.Helper()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	c, err := New(h.a, h.wire, &config.BrowsersConfig{GoldenImages: []string{image}}, nil, WithClock(h.clock),
		WithAbsence(time.Minute, 2*time.Minute), WithDeny(harnessDeny))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c
}

// registerAgain is the harness's host registering under another process, as it does once it is back.
func (h *harness) registerAgain(t *testing.T, process string) int64 {
	t.Helper()

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: h.provider, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12, Incarnation: process,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsBrowsers: true, BuildsGoldens: true,
		GoldenStore: store,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return epoch
}

// A SESSION IS NEVER RELEASED AS IDLE FOR TIME ITS NODE WAS AWAY (#2318): whether its node stopped,
// went silent or its control plane restarted, it is given its whole idle timeout from its node's
// return, again at a second restart, from the ledger by a controller that saw none of it. An
// abandoned one ends that one idle timeout after the last return, so a host may then sleep, and
// its lifetime ends it wherever its node is.
func TestANodesRestartGivesASessionItsIdleTimeoutAgain(t *testing.T) {
	t.Parallel()

	const idle = config.DefaultBrowserIdleTimeout

	aways := map[string]func(context.Context, *harness, int64) error{
		"its node stopped": func(ctx context.Context, h *harness, epoch int64) error {
			return h.a.NodeWithdrawn(ctx, host, epoch, "first")
		},
		"its node went silent": func(ctx context.Context, h *harness, epoch int64) error {
			return h.a.NodeGone(ctx, host, epoch)
		},
		"its control plane restarted": func(ctx context.Context, h *harness, _ int64) error {
			return h.a.ForgetEveryNode(ctx)
		},
	}

	for name, away := range aways {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)

			s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			h.pass(t)

			held := func(when string) {
				t.Helper()
				h.pass(t)

				// AND THE LEDGER REFUSES THE ASK ITSELF, whoever judged it due.
				if err := h.a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseIdleTimeout, "controller"); err != nil {
					t.Fatalf("RequestBrowserRelease: %v", err)
				}

				if got := h.session(t, s.ID); got.State != browser.StateRunning || got.Request != browser.RequestNone {
					t.Fatalf("%s, the session is %s with a release asked for %q, want running and none", when, got.State,
						got.Reason)
				}
			}

			epoch := h.registerAgain(t, "first")

			for _, restart := range []string{"the first restart", "a second right after"} {
				if err := away(t.Context(), h, epoch); err != nil {
					t.Fatalf("away: %v", err)
				}

				h.advance(idle + time.Minute)
				held("away in " + restart)

				epoch = h.registerAgain(t, "first")
				h.newController(t)
				held("just back from " + restart)

				h.advance(idle - time.Second)
				held("short of its idle timeout after " + restart)
			}

			h.advance(time.Second)
			h.pass(t)

			if got := h.session(t, s.ID); got.Reason != browser.ReleaseIdleTimeout {
				t.Fatalf("unused for its idle timeout since its node's return, the session's release reads %q", got.Reason)
			}

			h.pass(t)

			ledger, err := h.a.IdleLedger(t.Context())
			if err != nil {
				t.Fatalf("IdleLedger: %v", err)
			}

			if ledger.OpenSessions != 0 || ledger.OpenComputes != 0 {
				t.Errorf("released, it still keeps its host up: %d open sessions and %d computes", ledger.OpenSessions,
					ledger.OpenComputes)
			}
		})
	}
}

// A SESSION'S LIFETIME ENDS IT WHILE ITS NODE IS AWAY, so a node that never returns holds none open
// for ever.
func TestALifetimeEndsASessionWhoseNodeIsAway(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.a.ForgetEveryNode(t.Context()); err != nil {
		t.Fatalf("ForgetEveryNode: %v", err)
	}

	h.advance(config.DefaultBrowserLifetime)
	h.pass(t)

	if got := h.session(t, s.ID); got.Reason != browser.ReleaseAbsoluteTimeout {
		t.Errorf("past its lifetime with its node away, the session's release reads %q, want absolute_timeout", got.Reason)
	}
}

// A HOST THAT RESTARTED UNDER A SESSION, FINDING NO VMM FOR IT TWICE ACROSS THE GRACE,
// PROVES IT GONE: the compute is recorded gone on that absence, and the session ends.
func TestASessionWhoseVMMVanishedEnds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// AN IDLE TIMEOUT PAST THE TEST, so only the absence can end it.
	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: 30 * time.Minute})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandWorkspaceFind] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
	}
	h.wire.mu.Unlock()

	// ONE ABSENCE PROVES NOTHING, and a second inside the grace proves nothing either.
	h.advance(time.Minute)
	h.pass(t)

	h.advance(time.Minute)
	h.pass(t)

	if got := h.session(t, s.ID); got.State != browser.StateRunning {
		t.Fatalf("after two absences inside the grace the session reads %s, want running", got.State)
	}

	// THE SECOND, ACROSS THE GRACE, IS THE PROOF.
	h.advance(3 * time.Minute)
	h.pass(t)

	got := h.session(t, s.ID)

	cmp, err := h.a.WorkspaceCompute(t.Context(), got.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if got.State != browser.StateReleased || cmp.GoneProof != workspace.ProofInventoryAbsent {
		t.Errorf("a session whose VMM vanished reads %s with its compute %s (%s), want released on the absence",
			got.State, cmp.Phase, cmp.GoneProof)
	}
}

// A SESSION STARTS ONLY FROM A BROWSER GOLDEN OF AN IMAGE SERVER.BROWSERS NAMES: a
// repository's golden of the same image is never one, and with none published a start
// says so.
func TestASessionStartsOnlyFromAConfiguredBrowserGolden(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	// A REPOSITORY'S GOLDEN OF THE SAME IMAGE, published after the browser golden.
	h.advance(time.Minute)

	g, b, err := h.a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 77, Image: image, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, holder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(t.Context(), b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(t.Context(), b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@r1", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(t.Context(), g.ID)
	}

	if err != nil {
		t.Fatalf("publish the repository's golden: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil || s.GoldenID != h.golden {
		t.Errorf("the session starts from golden %s (%v), want the browser golden %s", s.GoldenID, err, h.golden)
	}

	// AN IMAGE NO LONGER NAMED: no golden a session may start from.
	other, err := NewRequests(h.a, &config.BrowsersConfig{GoldenImages: []string{"other@verified"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := other.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); !errors.Is(err, ErrNoGolden) {
		t.Errorf("a start with no configured image's golden = %v, want ErrNoGolden", err)
	}
}

// THE NEWEST GOLDEN WINS WHERE EVERY ONE CAN BE PLACED.
func TestTheNewestPlaceableGoldenIsChosen(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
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
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g3", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(t.Context(), b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(t.Context(), g.ID)
	}

	if err == nil {
		err = h.a.MarkGoldenCopy(t.Context(), g.ID, host, workspace.CopyPresent)
	}

	if err != nil {
		t.Fatalf("publish the newer golden: %v", err)
	}

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil || s.GoldenID != g.ID {
		t.Errorf("the session starts from golden %s (%v), want the newest %s", s.GoldenID, err, g.ID)
	}
}

// AN ANSWER THAT CARRIES NO OBSERVATION IS NO ABSENCE: a find answered OK with nothing
// in it starts the run of absences again, so two absences around it, across the grace,
// prove nothing.
func TestAFindThatSaysNothingIsNoAbsence(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: 30 * time.Minute})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	var answers []nodeapi.CommandResult

	absent := nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
	answers = append(answers, absent, nodeapi.CommandResult{OK: true}, absent)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandWorkspaceFind] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		next := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}

		return next
	}
	h.wire.mu.Unlock()

	for range 3 {
		h.advance(90 * time.Second)

		_ = h.passed(t) //nolint:errcheck // the find that says nothing is a pass that says so
	}

	if got := h.session(t, s.ID); got.State != browser.StateRunning {
		t.Errorf("absences around a find that said nothing ended the session: %s", got.State)
	}
}

// A START'S ANSWER THAT SAYS NOTHING OF ITS BROWSER IS NO START: the session stays
// starting, charged, and is asked again.
func TestAStartThatSaysNothingOfItsBrowserIsNoStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Browser: &nodeapi.BrowserStarted{}}}
	}
	h.wire.mu.Unlock()

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := h.passed(t); err == nil {
		t.Error("a start that said nothing of its browser was a pass that said nothing")
	}

	if got := h.session(t, s.ID); got.State != browser.StateStarting {
		t.Errorf("a start that said nothing of its browser left the session %s, want starting", got.State)
	}
}

// A RELEASE ASKED WHILE A START IS IN FLIGHT KEEPS THE START IT PROVED: the session ran,
// so it ends released, with what its engine verified, and never as failed.
func TestAReleaseDuringAStartKeepsTheStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var id string

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(b nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		// THE APPLICATION ASKS FOR ITS RELEASE while the node is starting its browser.
		if err := h.a.RequestBrowserRelease(t.Context(), id, browser.ReleaseExplicit, "application"); err != nil {
			t.Errorf("RequestBrowserRelease: %v", err)
		}

		return aStartedBrowser(b)
	}
	h.wire.mu.Unlock()

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	id = s.ID

	h.pass(t)
	h.pass(t)

	got := h.session(t, s.ID)
	if got.State != browser.StateReleased || got.Launch != "launch-1" || got.Reason != browser.ReleaseExplicit {
		t.Errorf("a session released during its start reads %s launch %q for %q, want released with its launch",
			got.State, got.Launch, got.Reason)
	}
}

// A GOLDEN BUILT BEFORE THE SHAPE'S LIMITS WERE LOWERED STARTS NO NEW SESSION.
func TestAGoldenPastTheShapesLimitsStartsNoSession(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	narrower, err := NewRequests(h.a, &config.BrowsersConfig{GoldenImages: []string{image}, MaxVCPU: 1})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := narrower.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); !errors.Is(err, ErrNoGolden) {
		t.Errorf("a start under a lowered max_vcpu = %v, want ErrNoGolden", err)
	}
}

// AN INTERACTIVE SESSION'S IDLE TIMEOUT IS ITS OWN: it defaults to the interactive one,
// and may name up to its own ceiling, which another session may not.
func TestAnInteractiveSessionsIdleTimeoutIsItsOwn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if s.IdleTimeout != config.DefaultBrowserInteractiveIdleTimeout {
		t.Errorf("an interactive session idles for %s, want %s", s.IdleTimeout,
			config.DefaultBrowserInteractiveIdleTimeout)
	}

	long := config.DefaultBrowserMaxIdleTimeout + time.Minute

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true,
		IdleTimeout: long}); err != nil {
		t.Errorf("an interactive session of %s idle was refused: %v", long, err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, IdleTimeout: long}); !errors.Is(err,
		alloc.ErrBrowserRefused) {
		t.Errorf("a session of %s idle that is not interactive = %v, want refused", long, err)
	}

	past := config.DefaultBrowserMaxInteractiveIdleTimeout + time.Minute

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true,
		IdleTimeout: past}); !errors.Is(err, alloc.ErrBrowserRefused) {
		t.Errorf("an interactive session of %s idle = %v, want refused", past, err)
	}
}

// A SESSION NOT YET RECORDED RUNNING AT A SITE server.browsers.sites NO LONGER NAMES IS RELEASED
// (site_not_offered) and sent no start: one only placed ends failed with nothing asked of its
// node, and one whose start its node took (its compute recorded running, the session not) is
// stopped on its node's proof. One recorded running runs on until something else releases it.
func TestASessionAtASiteNoLongerOfferedIsReleasedBeforeItsStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	running, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if got := h.session(t, running.ID); got.State != browser.StateRunning {
		t.Fatalf("the first session reads %s, want running", got.State)
	}

	placed, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	taken, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// ITS START TAKEN: the compute recorded running, the session not, as a controller that
	// stopped between the two leaves it.
	cmp, err := h.a.WorkspaceCompute(t.Context(), taken.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	launches := h.wire.count(nodeapi.CommandBrowserLaunch)
	stops := h.wire.count(nodeapi.CommandWorkspaceDestroy)

	// THE HOST'S SITE ("", it names none) LEAVES THE LIST: the configuration now offers aws alone.
	h.c.cfg.Sites = []string{"aws"}

	h.pass(t)
	h.pass(t)

	for what, id := range map[string]string{"placed": placed.ID, "taken": taken.ID} {
		if got := h.session(t, id); got.Request != browser.RequestRelease ||
			got.Reason != browser.ReleaseSiteNotOffered {
			t.Errorf("the session %s at a site no longer offered reads %s, %q, want released as %s", what,
				got.Request, got.Reason, browser.ReleaseSiteNotOffered)
		}
	}

	if got := h.session(t, placed.ID); got.State != browser.StateFailed {
		t.Errorf("the session only placed reads %s once released, want failed", got.State)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != launches {
		t.Errorf("sessions at a site no longer offered were sent %d starts", n-launches)
	}

	// ONE STOP, the taken start's, on its node; the placed one needed none.
	if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != stops+1 {
		t.Errorf("%d stops were asked, want the taken start's alone", n-stops)
	}

	if got := h.session(t, running.ID); got.Request == browser.RequestRelease || got.State != browser.StateRunning {
		t.Errorf("the session running at a site no longer offered reads %s, %s, want it running on", got.State,
			got.Request)
	}
}

// A HOST'S STARTING SESSIONS ARE ASKED OF IT AT ONCE (#1132): a node starts several beside each
// other, and one worker asking them in turn would hold each start behind the last one's answer.
// Each here is asked again, its compute already handed to its node.
func TestAHostsStartingSessionsAreAskedAtOnce(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.wire.mu.Lock()
	h.wire.launched, h.wire.letGo = make(chan string, 2), make(chan struct{})
	h.wire.mu.Unlock()

	letGo := sync.OnceFunc(func() { close(h.wire.letGo) })
	t.Cleanup(letGo)

	for range 2 {
		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		// ITS COMPUTE ALREADY HANDED TO ITS NODE, as a start asked again after a lost answer is.
		cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
		if err == nil {
			_, err = h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
		}

		if err != nil {
			t.Fatalf("mark the session's compute launching: %v", err)
		}
	}

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	asked := map[string]bool{}

	for len(asked) < 2 {
		select {
		case compute := <-h.wire.launched:
			asked[compute] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("one host was asked %d of its two starts before either was answered", len(asked))
		}
	}

	letGo()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}
}

// A HOST IS ASKED NO MORE STARTS AT ONCE THAN IT RUNS (#1132): past StartsPerHost the rest wait
// for a later pass, so a burst never queues on a host's loop what it would run in turn, holding
// up every command behind it.
func TestAHostIsAskedNoMoreStartsAtOnceThanItRuns(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.startsPerHost = 1
	h.wire.mu.Lock()
	h.wire.launched, h.wire.letGo = make(chan string, 2), make(chan struct{})
	h.wire.mu.Unlock()

	letGo := sync.OnceFunc(func() { close(h.wire.letGo) })
	t.Cleanup(letGo)

	for range 2 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	var first string

	select {
	case first = <-h.wire.launched:
	case <-time.After(time.Minute):
		t.Fatal("the first start was never asked")
	}

	// A SECOND PASS while the first start is out asks the host nothing more: Pass decides whom it
	// gives a worker before it returns.
	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	h.c.mu.Lock()
	onHost, carried := h.c.startingOn[host], len(h.c.busySessions)
	h.c.mu.Unlock()

	if onHost != 1 || carried != 1 {
		t.Fatalf("with one start out on a host held to one, %d starts are counted on it and %d sessions carried, "+
			"want one of each", onHost, carried)
	}

	letGo()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}

	h.pass(t)

	select {
	case second := <-h.wire.launched:
		if second == first {
			t.Fatalf("the later pass asked %s again, want the other session's start", second)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session left for a later pass was never asked")
	}
}

// A WORKER ENDING KICKS THE CONTROLLER ONLY FOR A HOST THAT TURNED A SESSION AWAY, AT MOST ONCE A
// SECOND (#1132): a start that ends at once would otherwise have it pass without pause.
func TestAStartsEndKicksOnlyForAHostThatHeldOneBack(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.startsPerHost = 1

	// AN APPLICATION WITH ROOM for every session this test starts.
	app, err := h.a.CreateApplication(t.Context(), alloc.NewApplication{Name: "roomy",
		Owner:    alloc.ApplicationOwner{ID: 4243, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 10, SessionsPerMinute: 60},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	kicked := func() bool {
		select {
		case <-h.c.kick:
			return true
		default:
			return false
		}
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: app.ID}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	kicked() // the start's own kick

	h.pass(t)

	if kicked() {
		t.Error("a start's end kicked the controller with nothing held back")
	}

	// TWO STARTING, ONE HELD BACK while the other's start is held at its node.
	h.wire.mu.Lock()
	h.wire.launched, h.wire.letGo = make(chan string, 2), make(chan struct{})
	h.wire.mu.Unlock()

	letGo := sync.OnceFunc(func() { close(h.wire.letGo) })
	t.Cleanup(letGo)

	for range 2 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	kicked()

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	select {
	case <-h.wire.launched:
	case <-time.After(time.Minute):
		t.Fatal("the first start was never asked")
	}

	h.c.mu.Lock()
	held := h.c.heldBack[host]
	h.c.mu.Unlock()

	if !held {
		t.Fatal("a host at its bound did not hold the second start back")
	}

	letGo()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}

	if !kicked() {
		t.Error("a start's end did not kick the controller for the session its host held back")
	}

	// A SECOND WITHIN THE SAME SECOND (the harness's clock does not move) is left to the tick:
	// another start held back behind the one let go, and its end sends nothing.
	h.wire.mu.Lock()
	h.wire.launched, h.wire.letGo = make(chan string, 2), make(chan struct{})
	h.wire.mu.Unlock()

	letGoAgain := sync.OnceFunc(func() { close(h.wire.letGo) })
	t.Cleanup(letGoAgain)

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: app.ID}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	kicked()

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	select {
	case <-h.wire.launched:
	case <-time.After(time.Minute):
		t.Fatal("the held session's start was never asked")
	}

	h.c.mu.Lock()
	held = h.c.heldBack[host]
	h.c.mu.Unlock()

	if !held {
		t.Fatal("a host at its bound did not hold the newest start back")
	}

	letGoAgain()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}

	if kicked() {
		t.Error("the controller was kicked twice within a second")
	}
}

// A HOST THAT HELD A START BACK IN AN EARLIER PASS AND HOLDS NONE NOW sends no kick when a start
// ends there (#1132): each pass finds again which hosts hold one back.
func TestAHostThatHeldNoneBackThisPassIsNotKickedFor(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.startsPerHost = 1

	h.c.mu.Lock()
	h.c.heldBack[host] = true
	h.c.mu.Unlock()

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case <-h.c.kick: // the start's own kick
	default:
	}

	h.pass(t)

	select {
	case <-h.c.kick:
		t.Error("a start's end kicked the controller for a host that held nothing back in this pass")
	default:
	}
}

// heldOnWire has the harness's wire hold every start until the function it answers is called,
// telling launched of each as it is asked.
func heldOnWire(t *testing.T, h *harness) (launched <-chan string, letGo func()) {
	t.Helper()

	ch := make(chan string, 4)

	h.wire.mu.Lock()
	h.wire.launched, h.wire.letGo = ch, make(chan struct{})
	release := h.wire.letGo
	h.wire.mu.Unlock()

	letGo = sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)

	return ch, letGo
}

// A START ASKED AGAIN OF A COMPUTE RECORDED RUNNING COUNTS AGAINST ITS HOST'S BOUND (#1132): it
// takes one of its node's start slots as a first start does, and a node asked one more than
// it runs holds its whole loop until a slot frees.
func TestAStartAskedAgainCountsAgainstItsHostsBound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.startsPerHost = 1

	var sessions []browser.Session

	for range 2 {
		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		sessions = append(sessions, s)
	}

	// THE SECOND'S COMPUTE RECORDED RUNNING AND ITS SESSION NOT: its step asks its start again.
	cmp, err := h.a.WorkspaceCompute(t.Context(), sessions[1].ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	launched, letGo := heldOnWire(t, h)

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	select {
	case <-launched:
	case <-time.After(time.Minute):
		t.Fatal("no start was asked")
	}

	h.c.mu.Lock()
	onHost, held := h.c.startingOn[host], h.c.heldBack[host]
	h.c.mu.Unlock()

	if onHost != 1 || !held {
		t.Errorf("with a first start and one asked again on a host held to one, %d are counted on it and one "+
			"held back %t, want one counted and the other held back", onHost, held)
	}

	letGo()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}
}

// A START DUE FOR RELEASE IS NOT HELD BACK BEHIND ITS HOST'S STARTS (#1132): its start_timeout
// passed while its host held every slot, it is released by its host's worker, its compute never
// delivered, without waiting for a slot.
func TestAHeldBackStartPastItsTimeoutIsReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.startsPerHost = 1

	launched, letGo := heldOnWire(t, h)

	var sessions []browser.Session

	for range 2 {
		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		sessions = append(sessions, s)
	}

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	var first string

	select {
	case first = <-launched:
	case <-time.After(time.Minute):
		t.Fatal("no start was asked")
	}

	h.advance(config.DefaultBrowserStartTimeout + time.Second)

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	// THE HELD-BACK SESSION'S RELEASE IS ASKED while its host's one slot is still taken.
	held := sessions[0]
	if held.ComputeID == first {
		held = sessions[1]
	}

	deadline := time.Now().Add(time.Minute)

	for h.session(t, held.ID).Request != browser.RequestRelease {
		if time.Now().After(deadline) {
			t.Fatalf("a held-back session past its start_timeout reads %+v, want its release asked while its "+
				"host's slot is taken", h.session(t, held.ID))
		}

		time.Sleep(10 * time.Millisecond)
	}

	if got := h.session(t, held.ID).Reason; got != browser.ReleaseFailedStart {
		t.Errorf("its release is for %q, want %q", got, browser.ReleaseFailedStart)
	}

	letGo()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}
}

// ONE HOST'S KICK NEVER SPACES ANOTHER'S (#1132): a host whose starts end at once (its node gone)
// kicks at most once a second, and a healthy host's freed slot is taken at once all the same.
func TestAnotherHostsKickDoesNotHoldBackThisHostsKick(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.startsPerHost = 1

	_, letGo := heldOnWire(t, h)

	for range 2 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	// ANOTHER HOST KICKED THIS SECOND (the harness's clock does not move).
	h.c.mu.Lock()
	h.c.kicked["another-host"] = h.clock()
	h.c.mu.Unlock()

	select {
	case <-h.c.kick:
	default:
	}

	letGo()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}

	select {
	case <-h.c.kick:
	default:
		t.Error("a freed slot on a host holding a start back sent no kick because another host had kicked")
	}
}

// KICKS FOR FREED SLOTS ARE HELD APART ACROSS HOSTS (#1132): many hosts whose starts end at once
// (an outage) never have the controller pass as fast as its ledger answers.
func TestKicksAreHeldApartAcrossHosts(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.c.startsPerHost = 1

	_, letGo := heldOnWire(t, h)

	for range 2 {
		if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("a pass: %v", err)
	}

	// ANOTHER HOST'S KICK THIS MOMENT (the harness's clock does not move).
	h.c.mu.Lock()
	h.c.lastKick = h.clock()
	h.c.mu.Unlock()

	select {
	case <-h.c.kick:
	default:
	}

	letGo()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("the workers met: %v", err)
	}

	select {
	case <-h.c.kick:
		t.Error("a freed slot kicked the controller within the floor of another host's kick")
	default:
	}
}

// A STEP NOT COUNTED AGAINST ITS HOST'S BOUND ASKS NO START (#1132): a session a pass found due
// whose release the ledger then did not record is left to a later pass, which counts its start.
func TestAStepNotCountedAsksNoStart(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := h.c.freshStep(t.Context(), s.ID, s.ComputeID, false); err != nil {
		t.Fatalf("a step: %v", err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("a step not counted against its host asked %d starts, want none", n)
	}

	if err := h.c.freshStep(t.Context(), s.ID, s.ComputeID, true); err != nil {
		t.Fatalf("a step: %v", err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 1 {
		t.Errorf("a counted step asked %d starts, want one", n)
	}
}

// A STEP NOT COUNTED ASKS NO START AGAIN EITHER (#1132): a session starting on a compute recorded
// running is asked its start again only by a step counted against its host's bound.
func TestAStepNotCountedAsksNoStartAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// THE COMPUTE RECORDED RUNNING AND THE SESSION NOT.
	cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
	}

	if err != nil {
		t.Fatalf("mark the compute running: %v", err)
	}

	if err := h.c.freshStep(t.Context(), s.ID, s.ComputeID, false); err != nil {
		t.Fatalf("a step: %v", err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("a step not counted against its host asked its start again %d times, want none", n)
	}

	if err := h.c.freshStep(t.Context(), s.ID, s.ComputeID, true); err != nil {
		t.Fatalf("a step: %v", err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 1 {
		t.Errorf("a counted step asked its start again %d times, want once", n)
	}
}

// registerAt registers the harness's host again at wire, its fingerprint recorded again, and has
// the wire say its process speaks it.
func (h *harness) registerAt(t *testing.T, wire int) {
	t.Helper()

	epoch, err := h.a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: h.provider, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: wire, WireVersion: wire, RunsBrowsers: true, BuildsGoldens: true, GoldenStore: store,
	})
	if err == nil {
		err = h.a.RecordNodeFingerprint(t.Context(), host, epoch, image, fingerprint)
	}

	if err != nil {
		t.Fatalf("register %s at wire %d: %v", host, wire, err)
	}

	h.wire.mu.Lock()
	h.wire.wire = wire
	h.wire.mu.Unlock()
}

// A SESSION'S START CARRIES ITS LIST OF ALLOWED HOSTS (#1031), its first start and a start asked
// again of a compute recorded running alike: its network names its hosts, never every public
// destination, with the operator's deny list, and goes only to a process that enforces it.
func TestASessionsStartCarriesItsList(t *testing.T) {
	t.Parallel()

	for _, running := range []bool{false, true} {
		h := newHarness(t)

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID,
			AllowedHosts: []string{"www.amazon.com", "amazon.com"}})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		if running {
			cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
			if err != nil {
				t.Fatalf("WorkspaceCompute: %v", err)
			}

			next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
			if err == nil {
				_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
			}

			if err != nil {
				t.Fatalf("mark the compute running: %v", err)
			}
		}

		if err := h.passed(t); err != nil {
			t.Fatalf("running %v: a pass: %v", running, err)
		}

		body, fence, ok := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
		if !ok {
			t.Fatalf("running %v: no start was sent", running)
		}

		if body.Network == nil || body.Network.Public || len(body.Network.Allow) != 0 ||
			!slices.Equal(body.Network.Hosts, []string{"amazon.com", "www.amazon.com"}) ||
			!slices.Equal(body.Network.Deny, harnessDeny) {
			t.Errorf("running %v: the start's network is %+v, want its hosts refusing %v", running, body.Network,
				harnessDeny)
		}

		if fence.MinWire != nodeapi.VersionBrowserHosts {
			t.Errorf("running %v: the start went to a process at wire %d or newer, want %d", running, fence.MinWire,
				nodeapi.VersionBrowserHosts)
		}

		if got := h.session(t, s.ID); got.State != browser.StateRunning {
			t.Errorf("running %v: its session reads %s, want running", running, got.State)
		}
	}
}

// A SESSION'S START IS NEVER SENT TO A PROCESS BELOW THE WIRE THAT ENFORCES ITS LIST (#1031): its
// host, at the wire below, is asked nothing at all, and it waits for its start bound.
func TestAListedStartGoesToNoProcessBelowItsWire(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, AllowedHosts: []string{"www.amazon.com"}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.wire.mu.Lock()
	h.wire.wire = nodeapi.VersionBrowserHosts - 1
	h.wire.mu.Unlock()

	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("runs node wire %d, and its "+
		"start needs %d", nodeapi.VersionBrowserHosts-1, nodeapi.VersionBrowserHosts)) {
		t.Errorf("a pass over a host below the list's wire = %v, want it said", err)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 0 {
		t.Errorf("a host below the list's wire was asked to start %d times", n)
	}

	if got := h.session(t, s.ID); got.State != browser.StateStarting {
		t.Errorf("its session reads %s, want starting", got.State)
	}
}

// A SESSION WHOSE LIST BILLET DID NOT WRITE IS NEVER STARTED (#1031), neither its first start nor
// a start asked again of a compute recorded running: what it would reach cannot be told, so its
// host is asked nothing but a running compute's presence, and it waits for its start bound.
func TestASessionWithAnUnreadableListIsNeverStarted(t *testing.T) {
	t.Parallel()

	for _, running := range []bool{false, true} {
		h := newHarness(t)

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		if running {
			cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
			if err != nil {
				t.Fatalf("WorkspaceCompute: %v", err)
			}

			next, err := h.a.MarkComputeLaunching(t.Context(), cmp.ID, cmp.Epoch, holder)
			if err == nil {
				_, err = h.a.MarkComputeRunning(t.Context(), cmp.ID, next)
			}

			if err != nil {
				t.Fatalf("mark the compute running: %v", err)
			}
		}

		if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE browser_sessions SET allowed_hosts = $1 WHERE id = $2`,
				"*.amazon.com", s.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		if err := h.passed(t); err == nil || !strings.Contains(err.Error(), "list of allowed hosts") {
			t.Errorf("running %v: a pass over a session with an unreadable list = %v, want it said", running, err)
		}

		// ONLY A RUNNING COMPUTE'S PRESENCE IS ASKED, as any running compute's is; never its start,
		// a profile or a golden.
		h.wire.mu.Lock()
		asked := len(h.wire.bodies)
		h.wire.mu.Unlock()

		if asked -= h.wire.count(nodeapi.CommandWorkspaceFind); asked != 0 ||
			(!running && h.wire.count(nodeapi.CommandWorkspaceFind) != 0) {
			t.Errorf("running %v: the host of a session with an unreadable list was asked %d commands beyond its "+
				"presence", running, asked)
		}

		if got := h.session(t, s.ID); got.State != browser.StateStarting {
			t.Errorf("running %v: its session reads %s, want starting", running, got.State)
		}
	}
}

// A START ASKING FOR A LIST CARRIES IT TO THE LEDGER (#1031), with a context and without, where a
// host enforces one; where none does it is refused as not enforced and records nothing; and a
// list the grammar refuses is refused as one the request may not name.
func TestAStartsListReachesTheLedger(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	for name, req := range map[string]StartRequest{
		"fresh":       {ApplicationID: h.app.ID, AllowedHosts: []string{"www.amazon.com"}},
		"its context": {ApplicationID: h.app.ID, ContextID: h.context.ID, AllowedHosts: []string{"www.amazon.com"}},
	} {
		s, err := h.c.Start(t.Context(), req)
		if err != nil {
			t.Fatalf("%s: a start asking for a list = %v", name, err)
		}

		if !slices.Equal(h.session(t, s.ID).AllowedHosts, []string{"www.amazon.com"}) {
			t.Errorf("%s: the session recorded %v, want its list", name, h.session(t, s.ID).AllowedHosts)
		}

		req.AllowedHosts = []string{"*.amazon.com"}

		if _, err := h.c.Start(t.Context(), req); !errors.Is(err, alloc.ErrAllowedHosts) {
			t.Errorf("%s: a start asking for a wildcard = %v, want ErrAllowedHosts", name, err)
		}
	}

	before, err := h.a.BrowserSessionsOf(t.Context(), h.app.ID, true, 10)
	if err != nil {
		t.Fatal(err)
	}

	// NO HOST AT THE WIRE THAT ENFORCES ONE: refused, and nothing recorded.
	h.registerAt(t, nodeapi.VersionBrowserHosts-1)

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID,
		AllowedHosts: []string{"www.amazon.com"}}); !errors.Is(err, alloc.ErrAllowedHostsNotEnforced) {
		t.Errorf("a start asking for a list no host enforces = %v, want ErrAllowedHostsNotEnforced", err)
	}

	if got, err := h.a.BrowserSessionsOf(t.Context(), h.app.ID, true, 10); err != nil || len(got) != len(before) {
		t.Errorf("a refused start was recorded: %d sessions, %v; want the %d before", len(got), err, len(before))
	}

	// THE LIST IS JUDGED BEFORE THE CONTEXT'S WRITER: a persisting start asking for a list while
	// another holds the context is told its list is not enforced, never to wait for the writer.
	h.registerAt(t, nodeapi.Version)

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true}); err != nil {
		t.Fatalf("the context's writer: %v", err)
	}

	h.registerAt(t, nodeapi.VersionBrowserHosts-1)

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true}); !errors.Is(err, alloc.ErrContextLocked) {
		t.Fatalf("a second persisting start = %v; the writer does not hold here", err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true, AllowedHosts: []string{"www.amazon.com"}}); !errors.Is(err, alloc.ErrAllowedHostsNotEnforced) {
		t.Errorf("a listed persisting start under a held writer = %v, want ErrAllowedHostsNotEnforced", err)
	}

	// THE GRAMMAR IS JUDGED BEFORE A CONTEXT IS READ: a wildcard naming a context that does not
	// exist is refused for its list, never answered as a missing context.
	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID,
		ContextID: "0123456789abcdef0123456789abcdef", AllowedHosts: []string{"*.amazon.com"}}); !errors.Is(err,
		alloc.ErrAllowedHosts) {
		t.Errorf("a wildcard naming a context that does not exist = %v, want ErrAllowedHosts", err)
	}
}

// A LISTED START IS TOLD ITS LIST BEFORE ITS GOLDEN (#1031): with no browser golden of an image
// the configuration allows and no host that enforces a list, a start asking for one is told the
// list is not enforced, never that no golden is published, which a retry might change.
func TestAListedStartIsJudgedBeforeItsGolden(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.registerAt(t, nodeapi.VersionBrowserHosts-1)

	c, err := New(h.a, h.wire, &config.BrowsersConfig{GoldenImages: []string{"another-image@verified"}}, nil,
		WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute), WithDeny(harnessDeny))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); !errors.Is(err, ErrNoGolden) {
		t.Fatalf("a start with no golden of an allowed image = %v; a golden is found here", err)
	}

	if _, err := c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID,
		AllowedHosts: []string{"www.amazon.com"}}); !errors.Is(err, alloc.ErrAllowedHostsNotEnforced) ||
		errors.Is(err, ErrNoGolden) {
		t.Errorf("a listed start with no golden = %v, want ErrAllowedHostsNotEnforced alone", err)
	}

	// WHERE A HOST ENFORCES ONE, THE GOLDEN IS WHAT IS MISSING.
	h.registerAt(t, nodeapi.Version)

	if _, err := c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID,
		AllowedHosts: []string{"www.amazon.com"}}); !errors.Is(err, ErrNoGolden) {
		t.Errorf("a listed start with no golden where a host enforces one = %v, want ErrNoGolden", err)
	}
}

// A RUNNING SESSION WITH A LIST IS CARRIED AS ANY OTHER (#1031): it was started with its list,
// and the guard that keeps a start from going without one never stops its compute's presence
// from being asked.
func TestARunningSessionWithAListIsCarried(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := h.passed(t); err != nil {
		t.Fatalf("the start's pass: %v", err)
	}

	if got := h.session(t, s.ID); got.State != browser.StateRunning {
		t.Fatalf("the session reads %s, want running", got.State)
	}

	if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE browser_sessions SET allowed_hosts = $1 WHERE id = $2`,
			"www.amazon.com", s.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	finds := h.wire.count(nodeapi.CommandWorkspaceFind)

	if err := h.passed(t); err != nil {
		t.Errorf("a pass over a running session with a list = %v, want it carried", err)
	}

	if h.wire.count(nodeapi.CommandWorkspaceFind) == finds {
		t.Error("a running session with a list was not asked its presence")
	}
}
