package browserctl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/appevent"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

const (
	savedDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	savedSize   = 4096
	sealingKey  = "11111111111111111111111111111111"
)

// fakeProfiles carries profiles as the assembly does, recording what it was asked; a
// context's data key is recorded in the ledger under a registered key, as the assembly
// records one, its wrapping nothing that opens.
type fakeProfiles struct {
	a *alloc.Allocator

	mu     sync.Mutex
	pushed []string
	// restorable are the versions a start named to a node already holding them, written nothing.
	restorable []string
	pulled     []string
	removed    []string
	pullErr    error
	pushErr    error
	// refused are the objects a delete of fails, every time.
	refused  map[string]bool
	dataKeys int
	// pullBy and pushBy are each call's deadline, the zero time for one given none.
	pullBy, pushBy []time.Time
}

// deadlineOf is ctx's deadline, the zero time for a context with none or one already past as
// the call is made, which no bound a call is given may be.
func deadlineOf(ctx context.Context) time.Time {
	d, ok := ctx.Deadline()
	if !ok || !d.After(time.Now()) {
		return time.Time{}
	}

	return d
}

// boundedBy says each of got is a deadline, and none later than latest.
func boundedBy(got []time.Time, latest time.Time) bool {
	for _, d := range got {
		if d.IsZero() || d.After(latest) {
			return false
		}
	}

	return len(got) > 0
}

func (p *fakeProfiles) DataKey(ctx context.Context, contextID string) (string, error) {
	dk, err := p.a.ExistingDataKey(ctx, "browser-contexts", contextID)
	if err == nil {
		return dk.ID, nil
	}

	id, err := newID()
	if err != nil {
		return "", err
	}

	dk, err = p.a.RecordBrowserContextDataKey(ctx, contextID, alloc.DataKey{ID: id, Domain: "browser-contexts",
		Owner: contextID, KeyID: sealingKey, Wrapped: "wrapped"})
	if err == nil {
		p.mu.Lock()
		p.dataKeys++
		p.mu.Unlock()
	}

	return dk.ID, err
}

func (p *fakeProfiles) Store() string { return "test-store" }

func (p *fakeProfiles) ObjectKey(contextID, versionID string) (string, error) {
	return "objects/" + contextID + "/" + versionID, nil
}

func (p *fakeProfiles) Push(ctx context.Context, _ string, _ browser.Session, v browser.Version) (
	nodeapi.BrowserProfile, error,
) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.pushBy = append(p.pushBy, deadlineOf(ctx))

	if p.pushErr != nil {
		return nodeapi.BrowserProfile{}, p.pushErr
	}

	p.pushed = append(p.pushed, v.ID)

	return nodeapi.BrowserProfile{Size: v.PlainSize, Digest: v.PlainDigest}, nil
}

// Restorable answers as Push does, holding the version to the same refusal, and writes nothing.
func (p *fakeProfiles) Restorable(_ context.Context, _ browser.Session, v browser.Version) (
	nodeapi.BrowserProfile, error,
) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.restorable = append(p.restorable, v.ID)

	if p.pushErr != nil {
		return nodeapi.BrowserProfile{}, p.pushErr
	}

	return nodeapi.BrowserProfile{Size: v.PlainSize, Digest: v.PlainDigest}, nil
}

func (p *fakeProfiles) Pull(ctx context.Context, _ string, _ browser.Session, v browser.Version) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.pullBy = append(p.pullBy, deadlineOf(ctx))

	if p.pullErr != nil {
		return 0, p.pullErr
	}

	p.pulled = append(p.pulled, v.ID)

	return v.PlainSize + 100, nil
}

func (p *fakeProfiles) Remove(_ context.Context, objectKey string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.removed = append(p.removed, objectKey)

	if p.refused[objectKey] {
		return errors.New("the store refused the delete")
	}

	return nil
}

func (p *fakeProfiles) calls() (pushed, pulled, removed []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.pushed...), append([]string(nil), p.pulled...), append([]string(nil), p.removed...)
}

// aSavedProfile answers a save as the node kept its pack.
func aSavedProfile(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Saved: &nodeapi.BrowserSaved{
		Profile: &nodeapi.BrowserProfile{Size: savedSize, Digest: savedDigest}}}}
}

// contextHarness is the harness's controller keeping contexts, with a context of its
// application.
type contextHarness struct {
	*harness

	profiles *fakeProfiles
	context  browser.Context
}

func newContextHarness(t *testing.T) *contextHarness {
	t.Helper()

	return newContextHarnessOn(t, config.ProviderFirecracker)
}

// newContextHarnessOn is newContextHarness with its host, and so its golden, of provider.
func newContextHarnessOn(t *testing.T, provider config.ProviderKind) *contextHarness {
	t.Helper()

	h := newHarnessOn(t, provider)
	h.wire.answer[nodeapi.CommandBrowserSave] = aSavedProfile

	if err := h.a.RegisterSealingKey(t.Context(), sealingKey, strings.Repeat("a", 64), "operator test"); err != nil {
		t.Fatalf("RegisterSealingKey: %v", err)
	}

	profiles := &fakeProfiles{a: h.a}
	cfg := &config.BrowsersConfig{GoldenImages: []string{image}, Contexts: &config.BrowserContextsConfig{
		Store: config.BrowserContextStore{Directory: "/unused"}, SaveTimeout: "2m"}}

	c, err := New(h.a, h.wire, cfg, nil, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute),
		WithProfiles(profiles), WithDeny(harnessDeny))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c

	chosen, err := ContextIdentity(nil)
	if err != nil {
		t.Fatalf("ContextIdentity: %v", err)
	}

	ctx, err := h.a.CreateBrowserContext(t.Context(), alloc.BrowserContextRequest{ApplicationID: h.app.ID,
		ExternalID: "user-1", Chosen: chosen})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	return &contextHarness{harness: h, profiles: profiles, context: ctx}
}

// newController replaces the harness's controller with one keeping contexts that saw nothing yet.
func (h *contextHarness) newController(t *testing.T) {
	t.Helper()

	if err := h.c.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	c, err := New(h.a, h.wire, h.c.cfg, nil, WithClock(h.clock), WithAbsence(time.Minute, 2*time.Minute),
		WithProfiles(h.profiles), WithDeny(harnessDeny))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h.c = c
}

func (h *contextHarness) view(t *testing.T) alloc.BrowserContextView {
	t.Helper()

	v, err := h.a.BrowserContext(t.Context(), h.context.ID)
	if err != nil {
		t.Fatalf("BrowserContext: %v", err)
	}

	return v
}

// A PERSISTING SESSION SAVES BEFORE ITS STOP, AND THE NEXT STARTS FROM WHAT IT SAVED: the
// first learns from its context's own identity and starts fresh; its release asks its node
// to save, keeps the pack, makes it READY and only then destroys its VMM; the second is
// pushed the READY version before its start, and starts from it on the pinned golden,
// sending the pinned identity whole and learning nothing.
func TestAPersistingReleaseSavesBeforeItsStopAndTheNextStartsFromIt(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	// EVEN A FIRST START, which restores nothing, goes only to a node that can save it, and that
	// refuses it what a workspace is (#1469).
	launch, firstFence, _ := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if launch.Browser.Profile != nil || !launch.Browser.Learn || launch.Browser.Identity != h.context.Chosen ||
		firstFence.MinWire != max(nodeapi.VersionBrowserContexts, nodeapi.VersionBrowserPublic) ||
		launch.Network == nil || !launch.Network.Public || !slices.Equal(launch.Network.Deny, harnessDeny) {
		t.Fatalf("a context's first start carried %+v, network %+v, at wire %d; want its own identity, learning, "+
			"from no profile, refused the deny list", launch.Browser, launch.Network, firstFence.MinWire)
	}

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	save, fence, asked := h.wire.lastOf(nodeapi.CommandBrowserSave)
	if !asked || save.Browser == nil || save.Browser.Session != s.ID || fence.MinWire != nodeapi.VersionBrowserContexts {
		t.Fatalf("the release asked a save of %+v at wire %d", save.Browser, fence.MinWire)
	}

	// THE SAVE WAS ASKED, AND KEPT, BEFORE THE STOP.
	h.wire.mu.Lock()
	order := append([]nodeapi.CommandKind(nil), h.wire.asked...)
	h.wire.mu.Unlock()

	saveAt, destroyAt := -1, -1

	for i, k := range order {
		switch k {
		case nodeapi.CommandBrowserSave:
			saveAt = i
		case nodeapi.CommandWorkspaceDestroy:
			destroyAt = i
		}
	}

	if saveAt < 0 || destroyAt < saveAt {
		t.Fatalf("the commands were %v, want the save before the destroy", order)
	}

	v := h.view(t)
	if v.Status != browser.StatusReady || v.Ready == nil || v.Ready.PlainDigest != savedDigest ||
		v.Context.PinnedGoldenID != h.golden || v.Context.PinnedChrome != "157.0.8103.78" {
		t.Fatalf("after the save the context reads %s, %+v", v.Status, v.Context)
	}

	if _, pulled, _ := h.profiles.calls(); len(pulled) != 1 || pulled[0] != v.Ready.ID {
		t.Errorf("the controller kept %v, want the READY version once", pulled)
	}

	if got := h.session(t, s.ID); got.State != browser.StateReleased {
		t.Errorf("the saved session reads %s, want released", got.State)
	}

	next, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start from the saved context: %v", err)
	}

	h.pass(t)

	if pushed, _, _ := h.profiles.calls(); len(pushed) != 1 || pushed[0] != v.Ready.ID {
		t.Errorf("the next start was pushed %v, want the READY version", pushed)
	}

	// THE PUSH WAS HELD TO ITS SESSION'S START, and the pull to its save's bound.
	h.profiles.mu.Lock()
	pushBy, pullBy := slices.Clone(h.profiles.pushBy), slices.Clone(h.profiles.pullBy)
	h.profiles.mu.Unlock()

	if len(pushBy) != 1 || !boundedBy(pushBy, time.Now().Add(config.DefaultBrowserStartTimeout)) {
		t.Errorf("the push was given %v, want a deadline within its start's %s", pushBy, config.DefaultBrowserStartTimeout)
	}

	if len(pullBy) != 1 || !boundedBy(pullBy, time.Now().Add(2*time.Minute)) {
		t.Errorf("the pull was given %v, want a deadline within its save's 2m", pullBy)
	}

	launch, fence, _ = h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if launch.Browser.Profile == nil || launch.Browser.Profile.Digest != savedDigest || launch.Browser.Learn ||
		launch.Browser.Identity != v.Context.Pinned ||
		fence.MinWire != max(nodeapi.VersionBrowserContexts, nodeapi.VersionBrowserPublic) {
		t.Errorf("the next start carried %+v", launch.Browser)
	}

	if got := h.session(t, next.ID); got.State != browser.StateRunning || got.FromVersion != v.Ready.ID {
		t.Errorf("the next session reads %s from %q", got.State, got.FromVersion)
	}
}

// A SAVE THAT NEVER SETTLES NEVER HOLDS THE SESSION: until its bound the stop waits for
// it, and past it the version fails, the session says it was released without its save,
// and its VMM is destroyed all the same.
func TestASaveThatNeverSettlesReleasesWithoutIt(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)
	h.profiles.pullErr = errors.New("the store did not answer")

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// THE BOUND RUNS FROM THE RELEASE'S ASKING, not from the pass that first sees it.
	h.advance(30 * time.Second)

	if err := h.passed(t); err == nil || !strings.Contains(err.Error(), "the store did not answer") {
		t.Fatalf("a pass whose save could not be kept met %v, want the store's silence", err)
	}

	if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != 0 {
		t.Fatalf("the VMM was destroyed %d times while its save was in flight", n)
	}

	if v := h.view(t); v.Status != browser.StatusSaving {
		t.Fatalf("a context mid-save reads %s", v.Status)
	}

	// A SECOND SHORT OF ITS BOUND, THE STOP STILL WAITS.
	h.advance(time.Minute + 29*time.Second)

	if err := h.passed(t); err == nil {
		t.Fatal("a pass short of the save's bound met nothing")
	}

	if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != 0 {
		t.Fatalf("a second short of its bound the VMM was destroyed %d times", n)
	}

	h.profiles.mu.Lock()
	last := h.profiles.pullBy[len(h.profiles.pullBy)-1]
	h.profiles.mu.Unlock()

	if !boundedBy([]time.Time{last}, time.Now().Add(time.Second)) {
		t.Errorf("a second short of its bound the pull was given a deadline of %v, want at most that second", last)
	}

	h.advance(2 * time.Second)
	h.pass(t)

	if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != 1 {
		t.Fatalf("past its bound the VMM was destroyed %d times, want once", n)
	}

	got := h.session(t, s.ID)
	if got.State != browser.StateReleased || !strings.Contains(got.Detail, "released without its save") {
		t.Errorf("the session reads %s (%q)", got.State, got.Detail)
	}

	v := h.view(t)
	if v.Status != browser.StatusFailed || v.Context.ReadyVersion != "" || v.Newest == nil ||
		!strings.Contains(v.Newest.Reason, "save_timeout") {
		t.Errorf("the context reads %s with %+v", v.Status, v.Newest)
	}
}

// aways are the ways a node leaves the plane's contact while its VMs run on.
var aways = map[string]func(context.Context, *harness, int64) error{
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

// A SLOW UPGRADE LOSES NO SIGN-IN (#2557): a save begun, or only asked for, as its node goes away is
// neither asked nor failed while it is away, past its timeout and through a second restart, whoever
// judges it; and the node back, it has its whole timeout again and is kept. Meanwhile another
// persisting start is told whose return it waits for.
func TestASaveOutlivesItsNodesAbsence(t *testing.T) {
	t.Parallel()

	for name, away := range aways {
		for _, begun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, its save begun %t", name, begun), func(t *testing.T) {
				t.Parallel()

				h := newContextHarness(t)
				s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
				if err != nil {
					t.Fatalf("Start: %v", err)
				}

				h.pass(t)

				epoch := h.registerAgain(t)

				if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
					t.Fatalf("Release: %v", err)
				}

				if begun {
					h.profiles.pullErr = errors.New("the store did not answer")

					if err := h.passed(t); err == nil {
						t.Fatal("a pass whose save could not be kept met nothing")
					}
				}

				asked := h.wire.count(nodeapi.CommandBrowserSave)

				for _, restart := range []string{"the first restart", "a second"} {
					if err := away(t.Context(), h.harness, epoch); err != nil {
						t.Fatalf("away: %v", err)
					}

					h.advance(15 * time.Minute)
					h.pass(t)

					got := h.session(t, s.ID)
					if v := h.view(t); v.Status != browser.StatusSaving || got.SaveLost() {
						t.Fatalf("away in %s, the context reads %s and its session %q", restart, v.Status, got.Detail)
					}

					if n := h.wire.count(nodeapi.CommandBrowserSave); n != asked {
						t.Fatalf("away in %s, its node was asked to save %d times", restart, n-asked)
					}

					if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != 0 {
						t.Fatalf("away in %s, the VMM was destroyed %d times", restart, n)
					}

					_, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
					if notReady, ok := errors.AsType[*alloc.ContextNotReady](err); !ok || !notReady.HostAway {
						t.Fatalf("away in %s, another persisting start = %v, want one waiting for the host", restart, err)
					}

					if v := h.view(t); (v.Newest != nil) != begun {
						t.Fatalf("away in %s, its save begun %t, the newest version is %+v", restart, begun, v.Newest)
					}

					h.advance(5 * time.Minute)

					epoch = h.registerAgain(t)
					h.newController(t)
				}

				// JUST BACK, before any pass, the wait told is the save's whole timeout's.
				_, err = h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
				if notReady, ok := errors.AsType[*alloc.ContextNotReady](err); !ok || notReady.HostAway ||
					notReady.RetryAfter != 30*time.Second {
					t.Fatalf("its node back, another persisting start = %v, want one mid-save told to wait 30s", err)
				}

				h.profiles.pullErr = nil

				// A SECOND SHORT OF ITS TIMEOUT FROM THE RETURN IT IS STILL KEPT.
				h.advance(2*time.Minute - time.Second)
				h.pass(t)

				v := h.view(t)
				if v.Status != browser.StatusReady || v.Newest == nil || v.Newest.SessionID != s.ID {
					t.Fatalf("its node back, the context reads %s with %+v", v.Status, v.Newest)
				}

				if got := h.session(t, s.ID); got.State != browser.StateReleased || got.SaveLost() {
					t.Errorf("the session reads %s (%q), want released with its save", got.State, got.Detail)
				}
			})
		}
	}
}

// A SIGN-IN ITS STORE ALREADY HOLDS NEEDS NO NODE (#2557): its version is made READY while the node is
// away, past the bound it began with, and is asked of the store no more than every half minute.
func TestASaveItsStoreHoldsIsKeptWhileItsNodeIsAway(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	epoch := h.registerAgain(t)
	h.profiles.pullErr = errors.New("the store did not answer")

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if err := h.passed(t); err == nil {
		t.Fatal("a pass whose save could not be read back met nothing")
	}

	if err := h.a.NodeWithdrawn(t.Context(), host, epoch, "first"); err != nil {
		t.Fatalf("NodeWithdrawn: %v", err)
	}

	pulls := func() int {
		h.profiles.mu.Lock()
		defer h.profiles.mu.Unlock()

		return len(h.profiles.pullBy)
	}

	h.advance(5 * time.Minute)

	before := pulls()

	h.pass(t)
	h.pass(t)

	if n := pulls() - before; n != 1 {
		t.Fatalf("two passes in one moment asked the store %d times, want once", n)
	}

	// ITS BOUND MOVED BY ITS TIMEOUT FROM NOW, never past what its node's return would give it.
	if v := h.view(t); v.Newest == nil || !v.Newest.SaveBy.Equal(h.clock().Add(2*time.Minute)) {
		t.Fatalf("looked for in its store, its node away, the save reads %+v, want its bound two minutes from %s",
			v.Newest, h.clock())
	}

	h.profiles.pullErr = nil

	h.advance(storeAskedEvery)

	h.pass(t)

	if v := h.view(t); v.Ready == nil || v.Ready.SessionID != s.ID {
		t.Fatalf("a save its store holds, its node away, leaves the context %s", v.Status)
	}
}

// A CONTROLLER THAT KEEPS NO CONTEXTS HOLDS NO SAVE (#2557), its node away or not: nothing it waits for
// could save it.
func TestAControllerWithoutContextsHoldsNoSaveForAnAbsentNode(t *testing.T) {
	t.Parallel()

	for _, begun := range []bool{true, false} {
		h := newContextHarness(t)

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		h.profiles.pullErr = errors.New("the store did not answer")

		if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		if begun {
			if err := h.passed(t); err == nil {
				t.Fatal("a pass whose save could not be kept met nothing")
			}
		}

		if err := h.a.ForgetEveryNode(t.Context()); err != nil {
			t.Fatalf("ForgetEveryNode: %v", err)
		}

		h.c.profiles = nil
		h.pass(t)

		if got := h.session(t, s.ID); !got.SaveLost() || !strings.Contains(got.Detail, "keeps no browser contexts") {
			t.Errorf("its save begun %t, the session reads %s (%q), want its save lost at once", begun, got.State, got.Detail)
		}
	}
}

// A CONTACT THAT CANNOT BE READ LOSES NO SAVE EARLY AND HOLDS NONE FOR EVER (#2557): the last bound
// judges it.
func TestAnUnreadableContactLeavesTheLastBound(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE nodes SET last_seen_at = 'unreadable' WHERE name = $1`, host)

		return err
	}); err != nil {
		t.Fatalf("make the contact unreadable: %v", err)
	}

	h.advance(browser.MaxSaveHold - time.Second)
	h.pass(t)

	if got := h.session(t, s.ID); got.SaveLost() {
		t.Fatalf("a second short of the last bound the save was given up: %q", got.Detail)
	}

	h.advance(time.Second)
	h.pass(t)

	if got := h.session(t, s.ID); !got.SaveLost() {
		t.Fatalf("past the last bound the session reads %s (%q), want its save lost", got.State, got.Detail)
	}
}

// A SAVE IS NOT HELD FOR EVER (#2557): its node away an hour from the release, or back and unable to
// keep it for its timeout, it is lost, and its application is told so.
func TestASaveWhoseNodeStaysAwayIsLostAndTold(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		begun, back bool
		why         string
	}{
		"away for good, before its save began": {why: "its host was away"},
		"away for good, its save begun":        {begun: true, why: "its host was away"},
		"back, and its store never answers":    {begun: true, back: true, why: "save_timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newContextHarness(t)
			s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			h.pass(t)

			epoch := h.registerAgain(t)
			h.profiles.pullErr = errors.New("the store did not answer")

			if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
				t.Fatalf("Release: %v", err)
			}

			if tc.begun {
				if err := h.passed(t); err == nil {
					t.Fatal("a pass whose save could not be kept met nothing")
				}
			}

			if err := h.a.NodeWithdrawn(t.Context(), host, epoch, "first"); err != nil {
				t.Fatalf("NodeWithdrawn: %v", err)
			}

			if tc.back {
				h.advance(20 * time.Minute)
				h.registerAgain(t)
				h.advance(2*time.Minute - time.Second)

				err := h.passed(t)
				if got := h.session(t, s.ID); err == nil || got.SaveLost() {
					t.Fatalf("short of its timeout from its node's return, a pass met %v", err)
				}
			} else {
				h.advance(browser.MaxSaveHold - time.Second)
				h.pass(t)

				if got := h.session(t, s.ID); got.SaveLost() {
					t.Fatal("a second short of the last bound the save was given up")
				}
			}

			h.advance(time.Second)
			h.pass(t)

			if got := h.session(t, s.ID); !got.SaveLost() || !strings.Contains(got.Detail, tc.why) {
				t.Fatalf("the session reads %s (%q), want its save lost: %s", got.State, got.Detail, tc.why)
			}

			events, err := h.a.ApplicationEventsAfter(t.Context(), h.app.ID, 0, 50)
			if err != nil {
				t.Fatalf("ApplicationEventsAfter: %v", err)
			}

			told := 0
			for _, e := range events {
				if e.Type == appevent.ContextSaveFailed {
					told++
				}
			}

			if told != 1 {
				t.Errorf("its application was told of the lost save %d times, want once", told)
			}
		})
	}
}

// A SAVE THE NODE PROVED KEPT NOTHING FAILS AT ONCE, and the stop follows in the same
// pass; a pull that failed is asked again on the next pass, and its stop waits for it.
func TestASaveFailsOnTheNodesProofAndAFailedPullIsAskedAgain(t *testing.T) {
	t.Parallel()

	t.Run("nothing kept", func(t *testing.T) {
		t.Parallel()

		h := newContextHarness(t)
		h.wire.answer[nodeapi.CommandBrowserSave] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
			return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{
				Saved: &nodeapi.BrowserSaved{NothingKept: true}}}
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

		if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != 1 {
			t.Errorf("a save that kept nothing left the VMM destroyed %d times, want once", n)
		}

		if v := h.view(t); v.Newest == nil || v.Newest.State != browser.VersionFailed ||
			!strings.Contains(v.Newest.Reason, "kept nothing new") {
			t.Errorf("the version reads %+v", v.Newest)
		}

		if _, pulled, _ := h.profiles.calls(); len(pulled) != 0 {
			t.Errorf("a save that kept nothing was pulled: %v", pulled)
		}
	})

	// AN OBJECT PROVED NOT THE VERSION'S PACK fails the save at once, and its stop follows.
	t.Run("another object at its key", func(t *testing.T) {
		t.Parallel()

		h := newContextHarness(t)
		h.profiles.pullErr = fmt.Errorf("version: %w", ErrNotThePack)

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		h.pass(t)

		if n := h.wire.count(nodeapi.CommandWorkspaceDestroy); n != 1 {
			t.Errorf("a save whose key holds another object left the VMM destroyed %d times, want once", n)
		}

		if v := h.view(t); v.Newest == nil || v.Newest.State != browser.VersionFailed ||
			!strings.Contains(v.Newest.Reason, "another object at its key") {
			t.Errorf("the version reads %+v", v.Newest)
		}

		if got := h.session(t, s.ID); !strings.Contains(got.Detail, "released without its save") {
			t.Errorf("the session reads %q", got.Detail)
		}
	})

	t.Run("a pull asked again", func(t *testing.T) {
		t.Parallel()

		h := newContextHarness(t)
		h.profiles.pullErr = errors.New("the store did not answer")

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		if err := h.passed(t); err == nil || !strings.Contains(err.Error(), "the store did not answer") {
			t.Fatalf("a pass whose pull failed met %v, want the store's silence", err)
		}

		h.profiles.mu.Lock()
		h.profiles.pullErr = nil
		h.profiles.mu.Unlock()

		h.pass(t)

		if v := h.view(t); v.Status != browser.StatusReady {
			t.Errorf("after its pull was asked again the context reads %s", v.Status)
		}

		// THE NODE WAS ASKED TO SAVE ONCE: its answer was recorded, and only the pull was
		// asked again.
		if n := h.wire.count(nodeapi.CommandBrowserSave); n != 1 {
			t.Errorf("the node was asked to save %d times, want once", n)
		}
	})
}

// A CONTEXT'S SESSION TAKES ITS CONTEXT'S IDENTITY, AND A CONTROL PLANE THAT KEEPS NO
// CONTEXTS STARTS NONE: an identity beside a context is refused, and a persist without
// one.
func TestAContextsSessionIsAskedOnlyAsBilletOffersIt(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Identity: []byte(`{"locale":"fr-FR"}`)}); !errors.Is(err, alloc.ErrBrowserRefused) {
		t.Errorf("a context's session with an identity of its own = %v, want ErrBrowserRefused", err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Persist: true}); !errors.Is(err,
		alloc.ErrBrowserRefused) {
		t.Errorf("a persist of no context = %v, want ErrBrowserRefused", err)
	}

	// ANOTHER APPLICATION'S CONTEXT IS NONE, and nothing of it is started.
	other, err := h.a.CreateApplication(t.Context(), alloc.NewApplication{Name: "other",
		Owner:    alloc.ApplicationOwner{ID: 4243, Login: "other", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 3, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: other.ID, ContextID: h.context.ID,
		Persist: true}); !errors.Is(err, alloc.ErrBrowserContextNotFound) {
		t.Errorf("a session of another application's context = %v, want ErrBrowserContextNotFound", err)
	}

	if v := h.view(t); v.Writer != nil {
		t.Errorf("another application's start made itself the context's writer: %+v", v.Writer)
	}

	plain := newHarness(t)

	if _, err := plain.c.Start(t.Context(), StartRequest{ApplicationID: plain.app.ID,
		ContextID: h.context.ID}); !errors.Is(err, ErrContextsNotConfigured) {
		t.Errorf("a context's session where none are kept = %v, want ErrContextsNotConfigured", err)
	}
}

// A SUPERSEDED VERSION'S OBJECT IS REMOVED BY A SWEEP once no session started from it is
// open, and only then.
func TestASweepRemovesTheObjectsNothingNeeds(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	saveOnce := func() {
		t.Helper()

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
			Persist: true})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		h.pass(t)
	}

	saveOnce()
	first := h.view(t).Ready

	saveOnce()

	if h.view(t).Ready.ID == first.ID {
		t.Fatal("the second save did not become READY")
	}

	h.advance(time.Minute)
	h.pass(t)

	if _, _, removed := h.profiles.calls(); len(removed) != 1 || removed[0] != first.ObjectKey {
		t.Fatalf("the sweep removed %v, want the superseded version's object", removed)
	}

	// ONCE PROVED GONE, AN OBJECT IS NEVER ASKED FOR AGAIN.
	h.advance(time.Minute)
	h.pass(t)

	if _, _, removed := h.profiles.calls(); len(removed) != 1 {
		t.Errorf("a second sweep removed %v, want nothing more", removed)
	}
}

// A PROFILE IS PUSHED AGAIN ONLY WHEN ITS NODE LACKS IT (#1187): a start whose answer is lost is
// asked again naming the pack its node verified, the version held again to everything a push is,
// and pushes nothing; a node that answers it holds no such pack is pushed it on the next asking.
func TestAProfileIsPushedAgainOnlyWhenItsNodeLacksIt(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	saver, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), saver.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	ready := h.view(t).Ready
	if ready == nil {
		t.Fatal("the save did not become READY")
	}

	want := nodeapi.BrowserProfile{Size: ready.PlainSize, Digest: ready.PlainDigest}

	answer := func(res nodeapi.CommandResult) {
		h.wire.mu.Lock()
		h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult { return res }
		h.wire.mu.Unlock()
	}

	counts := func() (int, int) {
		h.profiles.mu.Lock()
		defer h.profiles.mu.Unlock()

		return len(h.profiles.pushed), len(h.profiles.restorable)
	}

	// THE START'S ANSWER LOST: asked again and again, it is pushed once.
	answer(nodeapi.CommandResult{Error: "the start's answer was lost", Workspace: &nodeapi.WorkspaceResult{}})

	next, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start from the saved context: %v", err)
	}

	for range 3 {
		h.advance(time.Second)

		if err := h.passed(t); err == nil {
			t.Fatal("a pass whose start's answer was lost said nothing")
		}
	}

	if pushed, named := counts(); pushed != 1 || named != 2 {
		t.Fatalf("three askings pushed %d and named %d, want one push and two askings naming it", pushed, named)
	}

	if body, _, ok := h.wire.lastOf(nodeapi.CommandBrowserLaunch); !ok || body.Browser == nil ||
		body.Browser.Profile == nil || *body.Browser.Profile != want {
		t.Errorf("the start asked again named %+v, want the pack its node verified %+v", body.Browser, want)
	}

	// NOT ATTEMPTED FOR ANOTHER REASON, ITS NODE STILL HOLDING THE PACK: named again, not pushed.
	answer(nodeapi.CommandResult{Error: "the engine is not ready",
		Workspace: &nodeapi.WorkspaceResult{NotAttempted: true}})
	h.advance(time.Second)
	h.pass(t)

	if pushed, named := counts(); pushed != 1 || named != 3 {
		t.Fatalf("a start not attempted for another reason pushed %d and named %d in all, want 1 and 3", pushed,
			named)
	}

	// A NODE THAT TOOK THE START AND NO LONGER HOLDS THE PACK (its engine lost the launch, its spool
	// gone once the engine started) says so beside an error, and is pushed it again.
	answer(nodeapi.CommandResult{Error: "this node holds no verified pack of the profile",
		Workspace: &nodeapi.WorkspaceResult{ProfileAbsent: true}})
	h.advance(time.Second)

	if err := h.passed(t); err == nil {
		t.Fatal("a start whose node holds no pack was taken as one")
	}

	// ITS ASKING NAMED THE PACK, AND ITS ANSWER FORGOT IT.
	if pushed, named := counts(); pushed != 1 || named != 4 {
		t.Fatalf("a start answered ProfileAbsent pushed %d and named %d in all, want 1 and 4", pushed, named)
	}

	h.c.mu.Lock()
	_, remembered := h.c.pushed[next.ID]
	h.c.mu.Unlock()

	if remembered {
		t.Fatal("a pack its node said it no longer holds is still remembered")
	}

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserLaunch] = aStartedBrowser
	h.wire.mu.Unlock()
	h.advance(time.Second)
	h.pass(t)

	if pushed, _ := counts(); pushed != 2 {
		t.Errorf("after its node said it held no such pack, it was pushed %d times in all, want 2", pushed)
	}
}

// A RUNNING START'S PROCESS THAT HOLDS NO SUCH PACK IS PUSHED IT AGAIN (#1187): a start its node
// took and whose answer said nothing of its browser is asked again of the process that runs the
// host, naming the pack; that process answering it holds none is pushed it on the next asking.
func TestARunningStartsProcessWithoutThePackIsPushedItAgain(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	saver, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), saver.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	answer := func(f func(nodeapi.WorkspaceCommand) nodeapi.CommandResult) {
		h.wire.mu.Lock()
		h.wire.answer[nodeapi.CommandBrowserLaunch] = f
		h.wire.mu.Unlock()
	}

	pushes := func() int {
		h.profiles.mu.Lock()
		defer h.profiles.mu.Unlock()

		return len(h.profiles.pushed)
	}

	// TAKEN, AND SAYING NOTHING OF ITS BROWSER: its compute runs, its session still starts.
	answer(func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
	})

	next, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start from the saved context: %v", err)
	}

	h.advance(time.Second)

	if err := h.passed(t); err == nil {
		t.Fatal("a start that said nothing of its browser was taken as one")
	}

	before := pushes()

	// ITS PROCESS HOLDS NO SUCH PACK.
	answer(func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{Error: "this node holds no verified pack of the profile",
			Workspace: &nodeapi.WorkspaceResult{NotAttempted: true, ProfileAbsent: true}}
	})
	h.advance(time.Second)

	if err := h.passed(t); err == nil {
		t.Fatal("a process without the pack answered the start as taken")
	}

	if got := pushes(); got != before {
		t.Fatalf("asking the running start again pushed %d more, want it named", got-before)
	}

	answer(aStartedBrowser)
	h.advance(time.Second)
	h.pass(t)

	if got := pushes(); got != before+1 {
		t.Errorf("after its process said it held no such pack, %d more pushes, want 1", got-before)
	}

	if got := h.session(t, next.ID); got.State != browser.StateRunning {
		t.Errorf("the session reads %s, want running", got.State)
	}
}

// A START ASKED AGAIN WITHOUT A PUSH IS STILL HELD TO EVERYTHING A PUSH IS (#1187): its version
// found kept in another store since releases it, though its node holds the pack; and what was
// pushed for a session is forgotten once it is no longer open.
func TestAStartAskedAgainWithoutAPushIsHeldToItsVersion(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	saver, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), saver.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	h.wire.mu.Lock()
	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		return nodeapi.CommandResult{Error: "the start's answer was lost", Workspace: &nodeapi.WorkspaceResult{}}
	}
	h.wire.mu.Unlock()

	next, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start from the saved context: %v", err)
	}

	h.advance(time.Second)

	if err := h.passed(t); err == nil {
		t.Fatal("a pass whose start's answer was lost said nothing")
	}

	h.c.mu.Lock()
	_, remembered := h.c.pushed[next.ID]
	h.c.mu.Unlock()

	if !remembered {
		t.Fatal("the push of a start whose answer was lost was not remembered")
	}

	h.profiles.mu.Lock()
	h.profiles.pushErr = fmt.Errorf("version: %w", ErrAnotherStore)
	h.profiles.mu.Unlock()

	h.advance(time.Second)

	if err := h.passed(t); err == nil || !errors.Is(err, ErrAnotherStore) {
		t.Errorf("a start asked again of another store's version met %v, want ErrAnotherStore", err)
	}

	if got := h.session(t, next.ID); got.Request != browser.RequestRelease ||
		got.Reason != browser.ReleaseContextUnavailable {
		t.Errorf("the start reads request %q reason %q, want a release as its context unavailable", got.Request,
			got.Reason)
	}

	// ONCE IT IS NO LONGER OPEN, WHAT WAS PUSHED FOR IT IS FORGOTTEN.
	h.wire.mu.Lock()
	delete(h.wire.answer, nodeapi.CommandBrowserLaunch)
	h.wire.mu.Unlock()

	for range 4 {
		h.advance(time.Minute)

		if err := h.passed(t); err != nil {
			t.Logf("a pass ending the released start: %v", err)
		}
	}

	if got := h.session(t, next.ID); got.State == browser.StateStarting || got.State == browser.StateReleasing ||
		got.State == browser.StateRunning {
		t.Fatalf("the released start reads %s, want it ended", got.State)
	}

	h.c.mu.Lock()
	_, remembered = h.c.pushed[next.ID]
	h.c.mu.Unlock()

	if remembered {
		t.Error("what was pushed for a session no longer open is still remembered")
	}
}

// A DELETE THAT KEEPS FAILING NEVER STARVES THE SWEEP (#1186): a version whose object the store
// refuses to delete goes behind the others, so a sweep whose whole batch it fills still removes
// what is behind it the next time, and asks it again only once nothing else waits; its failures
// are counted, and a version proved gone is no longer.
func TestAFailingDeleteNeverStarvesTheSweep(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)
	h.c.sweepBatch = 1

	saveOnce := func() browser.Version {
		t.Helper()

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
			Persist: true})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		h.pass(t)

		// EACH VERSION AFTER THE LAST: the list orders by when a version was made, then by its id.
		defer h.advance(time.Second)

		return *h.view(t).Ready
	}

	// TWO SUPERSEDED VERSIONS, the older one's object refused for good.
	first := saveOnce()
	second := saveOnce()
	saveOnce()

	h.profiles.mu.Lock()
	h.profiles.refused = map[string]bool{first.ObjectKey: true}
	h.profiles.removed = nil
	h.profiles.mu.Unlock()

	sweep := func() []string {
		t.Helper()

		h.advance(time.Minute)

		if err := h.passed(t); err != nil && !strings.Contains(err.Error(), "refused the delete") {
			t.Fatalf("a pass: %v", err)
		}

		_, _, removed := h.profiles.calls()

		return removed
	}

	if got := sweep(); !slices.Equal(got, []string{first.ObjectKey}) {
		t.Fatalf("the first sweep asked %v, want the oldest version's object", got)
	}

	if n, err := h.a.ContextBlobsFailing(t.Context(), h.profiles.Store()); err != nil || n != 1 {
		t.Errorf("after its delete failed, %d, %v versions are counted failing; want 1", n, err)
	}

	// THE NEXT SWEEP ASKS WHAT WAS BEHIND IT, not the one that failed again.
	if got := sweep(); !slices.Equal(got, []string{first.ObjectKey, second.ObjectKey}) {
		t.Fatalf("the second sweep asked %v, want the next version's object after the failed one", got)
	}

	// AND ONCE NOTHING ELSE WAITS, THE FAILED ONE AGAIN.
	if got := sweep(); !slices.Equal(got, []string{first.ObjectKey, second.ObjectKey, first.ObjectKey}) {
		t.Fatalf("the third sweep asked %v, want the failed version's object again", got)
	}

	h.profiles.mu.Lock()
	h.profiles.refused = nil
	h.profiles.mu.Unlock()

	sweep()

	if n, err := h.a.ContextBlobsFailing(t.Context(), h.profiles.Store()); err != nil || n != 0 {
		t.Errorf("once its object is proved gone, %d, %v versions are counted failing; want 0", n, err)
	}
}

// A CONTEXT'S SESSION IS NEVER CARRIED BEHIND ITS HOST'S OTHER SESSIONS: with its host busy
// with another session's step, a pass still carries its save, which would otherwise spend
// its bound waiting.
func TestAContextsSaveIsNeverBehindItsHost(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	cmp, err := h.a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	// ITS HOST HELD BY ANOTHER SESSION'S STEP.
	h.c.mu.Lock()
	h.c.busy[cmp.Node] = true
	h.c.mu.Unlock()

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if n := h.wire.count(nodeapi.CommandBrowserSave); n != 1 {
		t.Errorf("with its host busy, the session's save was asked %d times, want once", n)
	}

	// THE SAVE CARRIES WHAT IS LEFT OF ITS BOUND, all of it on a clock that has not moved.
	body, fence, ok := h.wire.lastOf(nodeapi.CommandBrowserSave)
	if !ok || body.Browser == nil || body.Browser.SaveWithin != (2*time.Minute).Milliseconds() ||
		fence.MinWire != nodeapi.VersionBrowserContexts {
		t.Errorf("the save was sent %+v fenced %+v, want its whole bound at the contexts' wire", body.Browser, fence)
	}

	v := h.view(t)
	if v.Ready == nil {
		t.Errorf("with its host busy, the context reads %s with no READY version", v.Status)
	}

	// AND ITS BOUND FOR THE PLANE, which hands the node only what is left of it when taken.
	if v.Ready == nil || fence.SaveBy.IsZero() || !fence.SaveBy.Equal(v.Ready.SaveBy) {
		t.Errorf("the save's dispatch carried SaveBy %v, want its version's", fence.SaveBy)
	}
}

// A START FROM A VERSION KEPT IN ANOTHER STORE IS RELEASED, ITS CONTEXT UNAVAILABLE, rather
// than asked again until its start's deadline: this control plane can never restore it.
func TestAStartFromAnotherStoresVersionIsReleased(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	first, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), first.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if v := h.view(t); v.Ready == nil {
		t.Fatalf("the first save is not READY: %s", v.Status)
	}

	h.profiles.mu.Lock()
	h.profiles.pushErr = fmt.Errorf("version: %w", ErrAnotherStore)
	h.profiles.mu.Unlock()

	next, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := h.passed(t); err == nil || !errors.Is(err, ErrAnotherStore) {
		t.Errorf("a pass pushing another store's version met %v, want ErrAnotherStore", err)
	}

	got := h.session(t, next.ID)
	if got.Request != browser.RequestRelease || got.Reason != browser.ReleaseContextUnavailable {
		t.Errorf("the start reads request %q reason %q, want a release as its context unavailable", got.Request, got.Reason)
	}

	if n := h.wire.count(nodeapi.CommandBrowserLaunch); n != 1 {
		t.Errorf("%d launches were sent, want the first session's alone", n)
	}
}

// THE EDGE RECORDS A CONTEXT'S SESSION WITHOUT ITS PROFILES: its requests hold no store
// and no key, which only the controller that pushes and saves a profile holds, and the
// configuration alone says contexts are kept.
func TestTheEdgeRecordsAContextsSessionWithoutItsProfiles(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	edge, err := NewRequests(h.a, &config.BrowsersConfig{GoldenImages: []string{image},
		Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: "/unused"},
			SaveTimeout: "2m"}})
	if err != nil {
		t.Fatalf("NewRequests: %v", err)
	}

	s, err := edge.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("a context's session from the edge = %v, want it recorded", err)
	}

	if s.ContextID != h.context.ID || !s.Persist {
		t.Errorf("the session recorded is %+v, want its context and persist", s)
	}

	if v := h.view(t); v.Writer == nil || v.Writer.SessionID != s.ID {
		t.Errorf("the context's writer is %+v, want the session the edge recorded", v.Writer)
	}
}

// WHAT A CONFIGURATION NO LONGER OFFERS IS NO FAULT OF THE REQUEST'S: a context pinned to a
// golden still published, which the configuration offers no more, starts nothing here,
// answered as no golden rather than as a refusal of what was asked; and a writer that runs
// refuses a second persisting start as locked, whatever goldens are offered.
func TestAContextsStartIsNotBlamedForWhatIsNotOffered(t *testing.T) {
	t.Parallel()

	h := newContextHarness(t)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	if err := h.c.Release(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	h.pass(t)

	if v := h.view(t); v.Context.PinnedGoldenID != h.golden {
		t.Fatalf("the context is pinned to %q, want the golden it was saved on", v.Context.PinnedGoldenID)
	}

	// A NEWER GOLDEN THIS CONFIGURATION OFFERS, AND THE PINNED ONE IT OFFERS NO MORE: its
	// shape is past the configuration's bound, while it stays published.
	h.advance(time.Minute)
	publishOneVCPUGolden(t, h)

	elsewhere, err := NewRequests(h.a, &config.BrowsersConfig{GoldenImages: []string{image}, MaxVCPU: 1,
		Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: "/unused"},
			SaveTimeout: "2m"}})
	if err != nil {
		t.Fatalf("NewRequests: %v", err)
	}

	if _, err := elsewhere.Start(t.Context(), StartRequest{ApplicationID: h.app.ID,
		ContextID: h.context.ID}); !errors.Is(err, ErrNoGolden) || errors.Is(err, alloc.ErrBrowserRefused) {
		t.Errorf("a start of a context whose golden is not offered = %v, want ErrNoGolden", err)
	}

	writer, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true})
	if err != nil {
		t.Fatalf("Start the writer: %v", err)
	}

	h.pass(t)

	if _, err := elsewhere.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true}); !errors.Is(err, alloc.ErrContextLocked) {
		t.Errorf("a second persisting start beside writer %s = %v, want ErrContextLocked", writer.ID, err)
	}

	// A START THAT DOES NOT PERSIST RUNS BESIDE THE WRITER, from the READY version.
	beside, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
	if err != nil || beside.Persist || beside.FromVersion == "" {
		t.Errorf("a start beside the writer = %+v, %v; want one from the READY version, not persisting", beside, err)
	}

	// ANOTHER APPLICATION'S START OF THE HELD CONTEXT IS OF ONE THAT DOES NOT EXIST, never
	// told it is held.
	other, err := h.a.CreateApplication(t.Context(), alloc.NewApplication{Name: "other",
		Owner:    alloc.ApplicationOwner{ID: 4243, Login: "other", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 3, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	if _, err := elsewhere.Start(t.Context(), StartRequest{ApplicationID: other.ID, ContextID: h.context.ID,
		Persist: true}); !errors.Is(err, alloc.ErrBrowserContextNotFound) {
		t.Errorf("another application's persisting start of the held context = %v, want not found", err)
	}

	if _, err := h.a.DeleteBrowserContextOf(t.Context(), other.ID, h.context.ID, "application"); !errors.Is(err,
		alloc.ErrBrowserContextNotFound) {
		t.Errorf("another application's deletion of the held context = %v, want not found", err)
	}

	// ONCE ITS SAVE IS IN FLIGHT, A PERSISTING START IS TOLD WHEN TO ASK AGAIN, whatever
	// goldens are offered.
	if err := h.c.Release(t.Context(), writer.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	_, err = elsewhere.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
		Persist: true})
	if notReady, ok := errors.AsType[*alloc.ContextNotReady](err); !ok || notReady.RetryAfter <= 0 {
		t.Errorf("a persisting start while the writer's save is in flight = %v, want ContextNotReady", err)
	}
}

// publishOneVCPUGolden builds and publishes a browser golden of one vCPU, newer than the
// harness's own, whose fingerprint no host has.
func publishOneVCPUGolden(t *testing.T, h *contextHarness) {
	t.Helper()

	g, err := h.c.BuildGolden(t.Context(), image, 1, 4*config.GiB, "test")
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
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g3", Fingerprint: "sha256:other",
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
		t.Fatalf("publish the one-vCPU golden: %v", err)
	}
}

// NOTHING IS ASKED OF A HOST REGISTERED ON ANOTHER STORE THAN THE SESSION'S GOLDEN, OR ON NONE (#2397), whose process
// would never be delivered the start: no golden fetched, no profile pushed and no start, first or asked again once its
// compute runs; on the golden's store each is.
func TestNothingIsAskedOfAHostOffTheGoldensStore(t *testing.T) {
	t.Parallel()

	for _, replayed := range []bool{false, true} {
		h := newContextHarness(t)

		saver, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID,
			Persist: true})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		h.pass(t)

		if err := h.c.Release(t.Context(), saver.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("Release: %v", err)
		}

		h.pass(t)

		next, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		// TAKEN, AND SAYING NOTHING OF ITS BROWSER: its compute runs, its session still starts, and what was pushed
		// for it is forgotten, as by a controller that restarted.
		if replayed {
			h.wire.mu.Lock()
			h.wire.answer[nodeapi.CommandBrowserLaunch] = func(nodeapi.WorkspaceCommand) nodeapi.CommandResult {
				return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{}}
			}
			h.wire.mu.Unlock()

			if err := h.passed(t); err == nil {
				t.Fatal("a start that said nothing of its browser was taken as one")
			}

			h.c.forgetPushed(next.ID)
		} else {
			// A FIRST START'S HOST HOLDS NO COPY, so its golden would be fetched there.
			err := h.a.MarkGoldenShared(t.Context(), h.golden)
			if err == nil {
				err = h.a.MarkGoldenCopy(t.Context(), h.golden, host, workspace.CopyRemoved)
			}

			if err != nil {
				t.Fatalf("share the golden and remove its host's copy: %v", err)
			}
		}

		want, phase := []nodeapi.CommandKind{nodeapi.CommandGoldenFetch, nodeapi.CommandBrowserLaunch},
			workspace.PhasePlaced
		if replayed {
			want, phase = []nodeapi.CommandKind{nodeapi.CommandBrowserLaunch}, workspace.PhaseRunning
		}

		if cmp, err := h.a.WorkspaceCompute(t.Context(), next.ComputeID); err != nil || cmp.Phase != phase {
			t.Fatalf("replayed %t: the session's compute is %s (%v), want %s", replayed, cmp.Phase, err, phase)
		}

		h.wire.mu.Lock()
		h.wire.answer[nodeapi.CommandBrowserLaunch] = aStartedBrowser
		h.wire.mu.Unlock()

		on := func(store string) (asked []nodeapi.CommandKind, pushes int, err error) {
			before, _, _ := h.profiles.calls()

			h.wire.mu.Lock()
			h.wire.on, h.wire.asked = &store, nil
			h.wire.mu.Unlock()

			h.advance(time.Second)
			err = h.passed(t)

			h.wire.mu.Lock()
			defer h.wire.mu.Unlock()

			for _, k := range h.wire.asked {
				if k == nodeapi.CommandBrowserLaunch || k == nodeapi.CommandGoldenFetch {
					asked = append(asked, k)
				}
			}

			after, _, _ := h.profiles.calls()

			return asked, len(after) - len(before), err
		}

		for _, off := range []string{"ceph:elsewhere/cache", ""} {
			if asked, pushes, err := on(off); len(asked) != 0 || pushes != 0 || err == nil ||
				!strings.Contains(err.Error(), "is registered on store") {
				t.Errorf("replayed %t, on store %q: asked %v and pushed %d profiles (%v), want nothing", replayed, off,
					asked, pushes, err)
			}
		}

		if asked, pushes, err := on(store); err != nil || pushes != 1 || !slices.Equal(asked, want) {
			t.Errorf("replayed %t, on the golden's store: asked %v and pushed %d profiles (%v), want %v and one",
				replayed, asked, pushes, err, want)
		}

		if got := h.session(t, next.ID); got.State != browser.StateRunning {
			t.Errorf("replayed %t: the session reads %s, want running", replayed, got.State)
		}
	}
}
