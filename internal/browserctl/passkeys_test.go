package browserctl

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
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

	if cmp := (workspace.Compute{Node: host}); h.c.asksPasskeys(g, cmp, true) || !h.c.asksPasskeys(g, cmp, false) {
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
