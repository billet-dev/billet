package browserctl

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// goldenPasskeys records passkeys on golden as an earlier session's start would have.
func (h *harness) goldenPasskeys(t *testing.T, golden string, passkeys workspace.GoldenPasskeys) {
	t.Helper()

	if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE goldens SET passkeys = $1 WHERE id = $2`, string(passkeys), golden)

		return err
	}); err != nil {
		t.Fatalf("record golden %s's passkeys: %v", golden, err)
	}
}

// goldenSays is what golden records of its Chrome's passkeys.
func (h *harness) goldenSays(t *testing.T, golden string) workspace.GoldenPasskeys {
	t.Helper()

	g, err := h.a.Golden(t.Context(), golden)
	if err != nil {
		t.Fatalf("Golden: %v", err)
	}

	return g.Passkeys
}

// answersPasskeys has every start answer passkeys.
func (h *harness) answersPasskeys(passkeys string) {
	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()

	h.wire.answer[nodeapi.CommandBrowserLaunch] = func(b nodeapi.WorkspaceCommand) nodeapi.CommandResult {
		res := aStartedBrowser(b)
		res.Workspace.Browser.Passkeys = passkeys

		return res
	}
}

// startAndPass starts a session, passes until its start was asked, and answers it with what its
// start carried.
func (h *harness) startAndPass(t *testing.T, req StartRequest) (browser.Session, bool, int) {
	t.Helper()

	req.ApplicationID = h.app.ID

	s, err := h.c.Start(t.Context(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	h.pass(t)

	body, fence, ok := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
	if !ok || body.Browser.Session != s.ID {
		t.Fatalf("the session's start was not asked")
	}

	return h.session(t, s.ID), body.Browser.Passkeys, fence.MinWire
}

// THE FIRST SESSION OF A GOLDEN ASKS ITS CHROME, AND NO LATER ONE (#2452): its start carries the
// question to a process at VersionBrowserPasskeys alone, its answer is the golden's, and the next
// start carries none and is held to no such process.
func TestAGoldensFirstStartAsksItsPasskeysOnce(t *testing.T) {
	h := newHarness(t)
	h.goldenPasskeys(t, h.golden, "")
	h.answersPasskeys(nodeapi.BrowserPasskeysRefused)

	s, asked, wire := h.startAndPass(t, StartRequest{Interactive: true})
	if !asked || wire != nodeapi.VersionBrowserPasskeys || s.State != browser.StateRunning {
		t.Errorf("the first start asked %t at wire %d and reads %s, want asked at %d and running", asked, wire, s.State,
			nodeapi.VersionBrowserPasskeys)
	}

	if got := h.goldenSays(t, h.golden); got != workspace.GoldenPasskeysRefused {
		t.Fatalf("the golden records %q", got)
	}

	if _, asked, wire := h.startAndPass(t, StartRequest{}); asked || wire >= nodeapi.VersionBrowserPasskeys {
		t.Errorf("the next start asked %t at wire %d, want nothing asked", asked, wire)
	}
}

// AN OLDER NODE IS ASKED NOTHING AND STILL STARTS ITS SESSION.
func TestAnOlderNodeIsNotAskedOfPasskeys(t *testing.T) {
	h := newHarness(t)
	h.goldenPasskeys(t, h.golden, "")
	h.registerAt(t, nodeapi.VersionBrowserPasskeys-1)

	s, asked, wire := h.startAndPass(t, StartRequest{Interactive: true})
	if asked || wire >= nodeapi.VersionBrowserPasskeys || s.State != browser.StateRunning {
		t.Errorf("an older node's start asked %t at wire %d and reads %s", asked, wire, s.State)
	}
}

// A START THAT COULD NOT TELL IS NOT ASKED AGAIN FOR AN HOUR, since the question may hold a start for
// its whole bound, and a word outside the set is could-not-tell.
func TestAPasskeysQuestionThatCouldNotTellWaitsAnHour(t *testing.T) {
	for _, untold := range []string{"", "maybe"} {
		h := newHarness(t)
		h.goldenPasskeys(t, h.golden, "")
		h.answersPasskeys(untold)

		if s, asked, _ := h.startAndPass(t, StartRequest{Interactive: true}); !asked || s.State != browser.StateRunning {
			t.Fatalf("%q: the first start asked %t and reads %s", untold, asked, s.State)
		}

		h.advance(passkeysAskAgain - time.Second)

		if _, asked, _ := h.startAndPass(t, StartRequest{}); asked {
			t.Errorf("%q: a start within the hour asked again", untold)
		}

		h.advance(time.Second)
		h.answersPasskeys(nodeapi.BrowserPasskeysEngineTooOld)

		if _, asked, _ := h.startAndPass(t, StartRequest{}); !asked {
			t.Errorf("%q: a start after the hour did not ask", untold)
		}

		if got := h.goldenSays(t, h.golden); got != workspace.GoldenPasskeysTooOld {
			t.Errorf("%q: the golden records %q, want its engine too old", untold, got)
		}
	}
}

// A RECORDING SESSION IS NOT ASKED: the check's page would be in its record.
func TestARecordingStartIsNotAskedOfPasskeys(t *testing.T) {
	h := newHarness(t)

	g, err := h.a.Golden(t.Context(), h.golden)
	if err != nil {
		t.Fatal(err)
	}

	g.Passkeys = ""

	if cmp := (workspace.Compute{Node: host}); h.c.asksPasskeys(g, cmp, true, false) ||
		!h.c.asksPasskeys(g, cmp, false, false) {
		t.Error("a recording start asked, or a plain one did not")
	}
}

// AN INTERACTIVE SESSION FOUND ON SUCH A CHROME IS RELEASED, ends failed on its compute's proof, and the
// next is refused naming the golden; one that is not interactive still runs there.
func TestAnInteractiveSessionOnAChromeThatTakesPasskeysFails(t *testing.T) {
	h := newHarness(t)
	h.goldenPasskeys(t, h.golden, "")
	h.answersPasskeys(nodeapi.BrowserPasskeysNotRefused)

	s, _, _ := h.startAndPass(t, StartRequest{Interactive: true})
	if s.Reason != browser.ReleasePasskeysNotRefused {
		t.Fatalf("the session reads %s for %q, want its release asked", s.State, s.Reason)
	}

	for range 3 {
		h.pass(t)
	}

	if s = h.session(t, s.ID); s.State != browser.StateFailed || s.Reason != browser.ReleasePasskeysNotRefused {
		t.Errorf("the session ended %s for %q, want failed for its passkeys", s.State, s.Reason)
	}

	_, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true})

	var named *alloc.PasskeysNotRefused
	if !errors.As(err, &named) || named.GoldenID != h.golden || errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("the next interactive session answered %v, want it refused naming the golden, never no room", err)
	}

	if s, _, _ := h.startAndPass(t, StartRequest{}); s.State != browser.StateRunning {
		t.Errorf("a session nobody is asked into reads %s, want running", s.State)
	}
}

// ANOTHER GOLDEN IS TRIED FIRST: the newest takes passkeys, so an interactive session runs on the older.
func TestAnInteractiveSessionPassesOverAGoldenThatTakesPasskeys(t *testing.T) {
	h := newHarness(t)
	newer := h.publishNewerGolden(t, true)
	h.goldenPasskeys(t, newer.ID, workspace.GoldenPasskeysNotRefused)

	s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: true})
	if err != nil || s.GoldenID != h.golden {
		t.Fatalf("an interactive session was placed on %q, %v, want the older golden %s", s.GoldenID, err, h.golden)
	}

	if s, err = h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID}); err != nil || s.GoldenID != newer.ID {
		t.Errorf("a session nobody is asked into was placed on %q, %v, want the newest %s", s.GoldenID, err, newer.ID)
	}
}

// EVERY GOLDEN TRIED MUST TAKE PASSKEYS for the answer to be that, the newest named; among others it is
// one reason no golden fits.
func TestPasskeysByAllIsOnlyWhenEveryGoldenTakesThem(t *testing.T) {
	first := &alloc.PasskeysNotRefused{GoldenID: "new"}
	tried := []error{errors.Join(alloc.ErrNoCapacity, first),
		errors.Join(alloc.ErrNoCapacity, &alloc.PasskeysNotRefused{GoldenID: "old"})}

	var named *alloc.PasskeysNotRefused
	if err := passkeysByAll(tried); !errors.As(err, &named) || named.GoldenID != "new" ||
		errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("every golden taking passkeys answered %v", err)
	}

	mixed := []error{tried[0], errors.Join(alloc.ErrNoCapacity, alloc.ErrGoldenStale)}
	if err := passkeysByAll(mixed); err != nil {
		t.Errorf("one stale among them answered %v", err)
	}

	if err := fitsNone(mixed); !errors.Is(err, alloc.ErrPasskeysNotRefused) || !errors.Is(err, alloc.ErrGoldenStale) {
		t.Errorf("no golden fitting answered %v, want both reasons", err)
	}

	if err := passkeysByAll(nil); err != nil {
		t.Errorf("none tried answered %v", err)
	}
}

// A LISTED START THAT COULD NOT TELL HOLDS BACK LISTED STARTS ALONE: its engine may know no lists and
// still answer for a session without one.
func TestAListedStartThatCouldNotTellHoldsBackNoOther(t *testing.T) {
	h := newHarness(t)
	h.goldenPasskeys(t, h.golden, "")
	h.answersPasskeys("")

	listed := StartRequest{AllowedHosts: []string{"www.example.com"}}

	if s, asked, _ := h.startAndPass(t, listed); !asked || s.AllowedHosts == nil {
		t.Fatalf("a listed start asked %t with the list %v", asked, s.AllowedHosts)
	}

	if _, asked, _ := h.startAndPass(t, listed); asked {
		t.Error("a second listed start within the hour asked again")
	}

	if _, asked, _ := h.startAndPass(t, StartRequest{}); !asked {
		t.Error("a start with no list was held back by a listed one")
	}
}

// NO BROWSER IS STARTED FOR A PERSON ON A GOLDEN FOUND SINCE TO TAKE PASSKEYS: the waiting session is
// released for it before its host is asked, and one nobody is asked into starts.
func TestAWaitingInteractiveSessionIsNotStartedOnAChromeThatTakesPasskeys(t *testing.T) {
	for _, interactive := range []bool{true, false} {
		h := newHarness(t)
		h.goldenPasskeys(t, h.golden, "")

		s, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, Interactive: interactive})
		if err != nil {
			t.Fatal(err)
		}

		h.goldenPasskeys(t, h.golden, workspace.GoldenPasskeysNotRefused)

		for range 4 {
			h.pass(t)
		}

		_, _, asked := h.wire.lastOf(nodeapi.CommandBrowserLaunch)
		if asked == interactive {
			t.Errorf("interactive %t: its host was asked for a start: %t", interactive, asked)
		}

		if s = h.session(t, s.ID); interactive && (s.State != browser.StateFailed ||
			s.Reason != browser.ReleasePasskeysNotRefused) {
			t.Errorf("the waiting session ended %s for %q", s.State, s.Reason)
		}
	}
}

// A PINNED CONTEXT'S ONE GOLDEN IS EVERY GOLDEN IT COULD START FROM, so its interactive session is
// refused naming it, never told there is no room.
func TestAPinnedContextsInteractiveSessionNamesItsGoldensPasskeys(t *testing.T) {
	h := newKeepAliveHarness(t)

	if v := h.view(t); v.Context.PinnedGoldenID != h.golden {
		t.Fatalf("the context is pinned to golden %q, want %s", v.Context.PinnedGoldenID, h.golden)
	}

	h.goldenPasskeys(t, h.golden, workspace.GoldenPasskeysNotRefused)

	// A NEWER GOLDEN IS NOT TRIED while the pinned one is published, which is why its operator retires it.
	h.publishNewerGolden(t, true)

	_, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Interactive: true})

	var named *alloc.PasskeysNotRefused
	if !errors.As(err, &named) || named.GoldenID != h.golden || errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("a pinned context's interactive session answered %v, want it refused naming its golden", err)
	}
}

// A PINNED CONTEXT'S KEEP-ALIVE GOES ON WHERE ITS GOLDEN'S CHROME TAKES PASSKEYS: nobody watches it, and a saved
// sign-in must not go stale because no person may start a session there.
func TestAKeepAliveGoesOnWhereItsGoldenTakesPasskeys(t *testing.T) {
	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInSignedIn, "")
	h.goldenPasskeys(t, h.golden, workspace.GoldenPasskeysNotRefused)

	before := h.view(t).Ready.ID
	if s := h.runSlot(t); s.GoldenID != h.golden {
		t.Fatalf("the keep-alive ran on golden %q, want the pinned %s", s.GoldenID, h.golden)
	}

	if v := h.view(t); v.Ready == nil || v.Ready.ID == before {
		t.Errorf("the keep-alive saved %+v, want a new READY version", v.Ready)
	}
}

// A RUNNING SESSION IS NOT CUT OFF BY WHAT A LATER START FINDS of its golden's Chrome.
func TestARunningInteractiveSessionGoesOnWhenItsGoldenIsFoundToTakePasskeys(t *testing.T) {
	h := newHarness(t)
	h.goldenPasskeys(t, h.golden, "")

	s, _, _ := h.startAndPass(t, StartRequest{Interactive: true})
	h.goldenPasskeys(t, h.golden, workspace.GoldenPasskeysNotRefused)

	for range 3 {
		h.pass(t)
	}

	if s = h.session(t, s.ID); s.State != browser.StateRunning || s.Request == browser.RequestRelease {
		t.Errorf("the running session reads %s, request %q for %q", s.State, s.Request, s.Reason)
	}
}

// A RECHECK IS ASKED AT ONCE (#2452): a start that could not tell holds back the round it was asked in alone,
// or an operator who had the golden asked again would wait out its hour. The new round has an hour of its own.
func TestARecheckIsAskedWithinTheHourOfACouldNotTell(t *testing.T) {
	h := newHarness(t)
	h.goldenPasskeys(t, h.golden, "")
	h.answersPasskeys("")

	if _, asked, _ := h.startAndPass(t, StartRequest{}); !asked {
		t.Fatal("the golden's first start was not asked")
	}

	h.goldenPasskeys(t, h.golden, workspace.GoldenPasskeysNotRefused)

	if err := h.a.ForgetPasskeys(t.Context(), h.golden); err != nil {
		t.Fatalf("ForgetPasskeys: %v", err)
	}

	if _, asked, _ := h.startAndPass(t, StartRequest{}); !asked {
		t.Error("the first start since the recheck was not asked")
	}

	if _, asked, _ := h.startAndPass(t, StartRequest{}); asked {
		t.Error("a start was asked within the hour of the recheck's own could-not-tell")
	}
}

// WHAT A RECHECK FINDS IS RECORDED, asked and answered in the golden's new round: a start that named another
// round would be asked for ever and never recorded.
func TestARecheckRecordsWhatItFinds(t *testing.T) {
	h := newHarness(t)
	h.goldenPasskeys(t, h.golden, workspace.GoldenPasskeysNotRefused)

	if err := h.a.ForgetPasskeys(t.Context(), h.golden); err != nil {
		t.Fatalf("ForgetPasskeys: %v", err)
	}

	h.answersPasskeys(nodeapi.BrowserPasskeysRefused)

	if _, asked, _ := h.startAndPass(t, StartRequest{}); !asked {
		t.Fatal("the first start since the recheck was not asked")
	}

	if body, _, _ := h.wire.lastOf(nodeapi.CommandBrowserLaunch); body.Browser.PasskeysRound != 1 {
		t.Errorf("the start was asked in round %d, want 1", body.Browser.PasskeysRound)
	}

	if got := h.goldenSays(t, h.golden); got != workspace.GoldenPasskeysRefused {
		t.Errorf("the golden records %q, want what the recheck found", got)
	}
}

// A SAVED SIGN-IN OUTLIVES ITS GOLDEN'S RETIREMENT, which is how an operator mends one whose Chrome takes
// passkeys: with no newer golden a session waits for one, its READY version kept; with one, a person's session
// and the keep-alive both start from the saved profile there, and the keep-alive's save moves the pin.
func TestASavedSignInMovesToTheNewerGoldenOnceItsOwnIsRetired(t *testing.T) {
	h := newKeepAliveHarness(t)
	h.wire.answer[nodeapi.CommandBrowserProbe] = probedAs(browser.SignInSignedIn, "")
	h.goldenPasskeys(t, h.golden, workspace.GoldenPasskeysNotRefused)

	// A WHOLE IDENTITY, as a guest's start answers one: the harness's names only what was chosen.
	whole, err := json.Marshal(guestbrowser.Identity{Chrome: "157.0.8103.78", UserAgent: "ua", Locale: "en-US",
		Languages: []string{"en-US"}, Timezone: "UTC", Screen: guestbrowser.Size{Width: 1920, Height: 1080},
		Window: guestbrowser.Size{Width: 1280, Height: 800}, Scale: 1, Device: guestbrowser.DeviceDesktop,
		Mode: guestbrowser.ModeHeadful, Rendering: guestbrowser.RenderingSoftware, CPUs: 2, DeviceMemory: 4,
		WebGLRenderer: "renderer", Fonts: "sha256:" + strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE browser_contexts SET pinned = $1 WHERE id = $2`, string(whole),
			h.context.ID)

		return err
	}); err != nil {
		t.Fatalf("pin a whole identity: %v", err)
	}

	saved := h.view(t).Ready.ID
	person := StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Interactive: true}

	if err := h.a.RetireGolden(t.Context(), h.golden); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	if _, err := h.c.Start(t.Context(), person); !errors.Is(err, ErrNoGolden) {
		t.Errorf("with its golden retired and no newer one a session answered %v, want ErrNoGolden", err)
	}

	if v := h.view(t); v.Ready == nil || v.Ready.ID != saved {
		t.Fatalf("its READY version reads %+v once its golden is retired, want %s", v.Ready, saved)
	}

	newer := h.publishNewerGolden(t, true)

	s, err := h.c.Start(t.Context(), person)
	if err != nil || s.GoldenID != newer.ID || s.FromVersion != saved {
		t.Fatalf("a person's session is on golden %q from version %q, %v, want %s from %s", s.GoldenID, s.FromVersion,
			err, newer.ID, saved)
	}

	kept := h.runSlot(t)
	if kept.GoldenID != newer.ID || kept.FromVersion != saved {
		t.Errorf("the keep-alive ran on golden %q from version %q, want %s from %s", kept.GoldenID, kept.FromVersion,
			newer.ID, saved)
	}

	if v := h.view(t); v.Ready == nil || v.Ready.SessionID != kept.ID || v.Context.PinnedGoldenID != newer.ID {
		t.Errorf("after the keep-alive the context is pinned to %q with %+v, want %s and its save",
			v.Context.PinnedGoldenID, v.Ready, newer.ID)
	}
}
