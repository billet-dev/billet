package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// passkeysRig is a ledger with one browser golden, whose passkeys nobody has asked of.
type passkeysRig struct {
	a      *Allocator
	app    Application
	golden workspace.Golden
}

func newPasskeysRig(t *testing.T) *passkeysRig {
	t.Helper()

	a, epoch := newBrowserAllocator(t, nil)

	return &passkeysRig{a: a, golden: publishedBrowserGolden(t, a, epoch), app: newApp(t, a)}
}

// startOf creates a session and records its start, whose engine found passkeys on product.
func (r *passkeysRig) startOf(t *testing.T, interactive bool, passkeys workspace.GoldenPasskeys, product string,
) browser.Session {
	t.Helper()

	s := r.startingOf(t, interactive)
	r.markStarted(t, s, passkeys, product)

	return sessionOf(t, r.a, s.ID)
}

func (r *passkeysRig) startingOf(t *testing.T, interactive bool) browser.Session {
	t.Helper()

	req := aSessionRequest(r.app, r.golden)
	req.Interactive = interactive

	s, c, err := r.a.CreateBrowserSession(t.Context(), req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	launchedAndRunning(t, r.a, c.ID, c.Epoch)

	return s
}

func (r *passkeysRig) markStarted(t *testing.T, s browser.Session, passkeys workspace.GoldenPasskeys, product string) {
	t.Helper()

	if err := r.a.MarkBrowserStarted(t.Context(), s.ID, s.Epoch, BrowserStarted{Launch: "l1", Product: product,
		Identity: `{"locale":"en-US"}`, Passkeys: passkeys}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}
}

// AN INTERACTIVE SESSION WHOSE START FINDS ITS CHROME DOES NOT REFUSE PASSKEYS NEVER RUNS (#2452): its
// release is asked, saying why with its golden and its Chrome, it ends failed on its compute's proof, and
// the golden keeps the answer, which refuses the next one as no room there.
func TestAnInteractiveSessionNeverRunsOnAChromeThatTakesPasskeys(t *testing.T) {
	r := newPasskeysRig(t)

	s := r.startOf(t, true, workspace.GoldenPasskeysNotRefused, "Chrome/160.0.1.2")
	if s.State != browser.StateStarting || s.Request != browser.RequestRelease ||
		s.Reason != browser.ReleasePasskeysNotRefused || s.RequestedBy == "" || s.RequestedAt.IsZero() {
		t.Fatalf("the session reads %+v, want it starting with its release asked for its passkeys", s)
	}

	if !strings.Contains(s.Detail, r.golden.ID) || !strings.Contains(s.Detail, "Chrome/160.0.1.2") {
		t.Errorf("the release says %q, want its golden and its Chrome", s.Detail)
	}

	if g := goldenOf(t, r.a, r.golden.ID); g.Passkeys != workspace.GoldenPasskeysNotRefused ||
		g.PasskeysProduct != "Chrome/160.0.1.2" {
		t.Errorf("the golden records %q by %q", g.Passkeys, g.PasskeysProduct)
	}

	req := aSessionRequest(r.app, r.golden)
	req.Interactive = true

	_, _, err := r.a.CreateBrowserSession(t.Context(), req)

	// ONE NOBODY IS ASKED INTO IS STILL ADMITTED THERE.
	if _, _, err := r.a.CreateBrowserSession(t.Context(), aSessionRequest(r.app, r.golden)); err != nil {
		t.Errorf("a session that is not interactive answered %v, want it admitted", err)
	}

	var named *PasskeysNotRefused
	if !errors.Is(err, ErrNoCapacity) || !errors.As(err, &named) || named.GoldenID != r.golden.ID ||
		named.Product != "Chrome/160.0.1.2" {
		t.Errorf("the next interactive session answered %v, want no room on the golden, named with its Chrome", err)
	}
}

// ONLY WHAT IS PROVED REFUSES (#2452): a session nobody asked a person into runs whatever its start found,
// and an interactive one runs on a refusal, on could-not-tell and on an engine too old to ask.
func TestOnlyAProvedPasskeysAnswerRefusesASession(t *testing.T) {
	for name, c := range map[string]struct {
		interactive bool
		passkeys    workspace.GoldenPasskeys
		recorded    workspace.GoldenPasskeys
	}{
		"not interactive":           {false, workspace.GoldenPasskeysNotRefused, workspace.GoldenPasskeysNotRefused},
		"refused":                   {true, workspace.GoldenPasskeysRefused, workspace.GoldenPasskeysRefused},
		"could not tell":            {true, "", ""},
		"too old to ask":            {true, workspace.GoldenPasskeysTooOld, workspace.GoldenPasskeysTooOld},
		"a word outside the set":    {true, "maybe", ""},
		"none, and not interactive": {false, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPasskeysRig(t)

			if s := r.startOf(t, c.interactive, c.passkeys, "Chrome/160.0.1.2"); s.State != browser.StateRunning ||
				s.Request == browser.RequestRelease || s.Launch != "l1" {
				t.Errorf("the session reads %+v, want it running", s)
			}

			if g := goldenOf(t, r.a, r.golden.ID); g.Passkeys != c.recorded {
				t.Errorf("the golden records %q, want %q", g.Passkeys, c.recorded)
			}
		})
	}
}

// A GOLDEN'S ANSWER IS RECORDED ONCE, and a later session started before it was known is judged by what is
// recorded, not only by its own start's silence.
func TestAGoldensPasskeysAreRecordedOnceAndJudgeEveryStart(t *testing.T) {
	r := newPasskeysRig(t)
	first, second, third := r.startingOf(t, false), r.startingOf(t, true), r.startingOf(t, true)

	r.markStarted(t, first, workspace.GoldenPasskeysNotRefused, "Chrome/160.0.1.2")
	r.markStarted(t, second, workspace.GoldenPasskeysRefused, "Chrome/9")
	r.markStarted(t, third, "", "Chrome/160.0.1.2")

	if g := goldenOf(t, r.a, r.golden.ID); g.Passkeys != workspace.GoldenPasskeysNotRefused ||
		g.PasskeysProduct != "Chrome/160.0.1.2" {
		t.Errorf("the golden records %q by %q, want its first answer", g.Passkeys, g.PasskeysProduct)
	}

	for _, s := range []browser.Session{second, third} {
		if got := sessionOf(t, r.a, s.ID); got.Reason != browser.ReleasePasskeysNotRefused {
			t.Errorf("an interactive session started meanwhile reads %s for %q, want its release asked", got.State,
				got.Reason)
		}
	}
}

// A RELEASE ALREADY ASKED KEEPS ITS OWN WORDS.
func TestAPasskeysReleaseKeepsAnEarlierOnesWords(t *testing.T) {
	r := newPasskeysRig(t)
	s := r.startingOf(t, true)

	if err := r.a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseOperator, "operator ops"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	r.markStarted(t, sessionOf(t, r.a, s.ID), workspace.GoldenPasskeysNotRefused, "Chrome/160.0.1.2")

	if got := sessionOf(t, r.a, s.ID); got.State != browser.StateStarting || got.Reason != browser.ReleaseOperator ||
		got.RequestedBy != "operator ops" {
		t.Errorf("the session reads %+v, want the operator's release kept", got)
	}
}

// WHAT CHROME CALLS ITSELF IS THE GUEST'S WORD, kept only in its own shape.
func TestAGoldensChromeIsRecordedOnlyInItsShape(t *testing.T) {
	for _, product := range []string{"", "Chrome/", "Chrome/160.0.1.2 now rebuild", "Chrome/1.2.3.4.5",
		"Edge/160", "Chrome/160\n"} {
		r := newPasskeysRig(t)
		r.startOf(t, false, workspace.GoldenPasskeysNotRefused, product)

		if g := goldenOf(t, r.a, r.golden.ID); g.Passkeys != workspace.GoldenPasskeysNotRefused || g.PasskeysProduct != "" {
			t.Errorf("a Chrome called %q was recorded as %q by %q", product, g.Passkeys, g.PasskeysProduct)
		}
	}
}

// NO LIVE VIEW OF A SESSION WHOSE GOLDEN'S CHROME TAKES PASSKEYS (#2452), marked interactive or not: none is
// minted once it is known, and one minted while its session was starting opens none.
func TestNoLiveViewOpensOnAChromeThatTakesPasskeys(t *testing.T) {
	r := newPasskeysRig(t)

	key, err := r.a.CreateApplicationKey(t.Context(), keyFor(r.app, "lv", "browser:live-view"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	s := r.startingOf(t, false)
	mint := func(hash string) (browser.LiveView, error) {
		return r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: s.ID, ApplicationID: r.app.ID,
			KeyID: key.ID, Mode: browser.ViewInput, Hash: hashOf(hash), TTL: time.Minute})
	}

	v, err := mint("before")
	if err != nil {
		t.Fatalf("MintBrowserLiveView while starting: %v", err)
	}

	r.markStarted(t, s, workspace.GoldenPasskeysNotRefused, "Chrome/160.0.1.2")

	var named *PasskeysNotRefused
	if _, err := mint("after"); !errors.As(err, &named) || named.GoldenID != r.golden.ID {
		t.Errorf("a view minted after answered %v, want it refused naming the golden", err)
	}

	running := sessionOf(t, r.a, s.ID)
	if running.State != browser.StateRunning {
		t.Fatalf("the session is %s, want running", running.State)
	}

	if _, err := r.a.AdmitBrowserView(t.Context(), r.app.ID, v.ID, s.ID, running.ComputeID); !errors.Is(err,
		ErrPasskeysNotRefused) {
		t.Errorf("the view minted before opened with %v, want it refused", err)
	}
}

// UncheckedPasskeys IS EVERY PUBLISHED BROWSER GOLDEN NOT PROVED TO REFUSE THEM.
func TestUncheckedPasskeysLeavesOutWhatIsProved(t *testing.T) {
	for _, c := range []struct {
		passkeys workspace.GoldenPasskeys
		want     int
	}{{"", 1}, {workspace.GoldenPasskeysNotRefused, 1}, {workspace.GoldenPasskeysTooOld, 1},
		{workspace.GoldenPasskeysRefused, 0}} {
		r := newPasskeysRig(t)
		r.startOf(t, false, c.passkeys, "Chrome/160")

		got, err := r.a.UncheckedPasskeys(t.Context())
		if err != nil || len(got) != c.want || (c.want == 1 && (got[0].ID != r.golden.ID || got[0].Passkeys != c.passkeys)) {
			t.Errorf("with %q recorded it answered %+v, %v, want %d", c.passkeys, got, err, c.want)
		}
	}
}

// ONLY A BROWSER GOLDEN HAS A CHROME TO JUDGE: a repository's is neither listed nor recorded on.
func TestARepositorysGoldenHasNoPasskeysToRecord(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedGolden(t, a, epoch)

	if got, err := a.UncheckedPasskeys(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("with a repository's golden alone it answered %+v, %v", got, err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).RecordGoldenPasskeys(t.Context(), ledgerdb.RecordGoldenPasskeysParams{
			Passkeys: string(workspace.GoldenPasskeysNotRefused), ID: g.ID})
		if err == nil && n != 0 {
			t.Errorf("a repository's golden was recorded on %d times", n)
		}

		return err
	}); err != nil {
		t.Fatal(err)
	}
}
