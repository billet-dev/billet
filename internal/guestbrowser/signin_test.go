package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// signInHub is a hub with page T1, session S1, joined for its sign-ins on J1, watched by a viewer
// holding input. Each session joined after is J2, J3 and so on.
func signInHub(t *testing.T) (*hub, *fakeCaller, *viewer) {
	t.Helper()

	joins := 0
	f := &fakeCaller{results: map[string]func(string) string{"Target.attachToTarget": func(string) string {
		joins++

		return fmt.Sprintf(`{"sessionId":"J%d"}`, joins)
	}}}

	h, ctx := startedHub(t, f)
	if err := h.joinSignIns(ctx, "S1", "T1"); err != nil {
		t.Fatal(err)
	}

	h.addPage("S1", "T1", "https://a.example/", "")

	v, _ := h.join(true)
	_ = toldDialogTo(t, v)

	return h, f, v
}

// signInPageAt is the document each challenge is for.
const signInPageAt = "https://a.example/private"

// kept is what page T1 keeps of what a person typed.
func (h *hub) kept() *credential {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.signIns["T1"].given
}

// joinSignIns is what the engine does of a page attached.
func (h *hub) joinSignIns(ctx context.Context, page, target string) error {
	s, old, left := h.ownSignIns(page, target)
	h.leaveSignIns(ctx, old, left)

	return h.takeSignIns(ctx, s)
}

// rejoin joins page T1 again; one that fails is what its test asks for.
func rejoin(t *testing.T, h *hub) {
	t.Helper()

	if err := h.rejoinSignIns(t.Context(), "T1"); err != nil && err.Error() != "no" {
		t.Error(err)
	}
}

func challenge(request, frame, origin string) json.RawMessage {
	return mustJSON(map[string]any{"requestId": request, "frameId": frame,
		"request":       map[string]any{"url": signInPageAt + "#part"},
		"authChallenge": map[string]any{"source": "Server", "origin": origin, "scheme": "basic", "realm": "r"}})
}

func paused(request, frame string) json.RawMessage {
	return mustJSON(map[string]any{"requestId": request, "frameId": frame})
}

func signInAnswer(id int, accept bool, user, password string) []byte {
	return mustJSON(map[string]any{"page": "T1", "id": id, "accept": accept, "text": "", "user": user, "password": password})
}

// said is a call as its session, its method and its parameters.
func said(c recordedCall) string {
	return fmt.Sprintf("%s %s %s", c.session, c.method, mustJSON(c.params))
}

// last is the last call a sign-in could have made, apart from what the hub's loop asks for its picture.
func (f *fakeCaller) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range slices.Backward(f.calls) {
		if c.method == "Page.reload" || strings.HasPrefix(c.method, "Fetch.") || strings.HasPrefix(c.method, "Target.") {
			return said(c)
		}
	}

	return ""
}

// failing makes the methods fail names fail from now on.
func (f *fakeCaller) failing(fail map[string]error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.fail = fail
}

// A PAGE'S OWN SIGN-IN HOLDS NOTHING (#2452): it is cancelled at once, asked once its 401 page has
// committed, and answered by a reload whose challenge is given the answer, at the same origin and
// realm alone and once.
func TestAPagesOwnSignInIsAskedOverIts401Page(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)

		refused := func(request, origin string) {
			t.Helper()

			c, ok := h.challenged("J1", challenge(request, "T1", origin))
			if got := said(recordedCall{c.session, c.method, c.params}); !ok || !strings.Contains(got, "CancelAuth") || !strings.HasPrefix(got, "J1 Fetch.continueWithAuth") {
				t.Fatalf("a page's own challenge is answered %q, want it cancelled", got)
			}
		}

		refused("r1", "https://a.example")

		if got := toldDialogTo(t, v); got != "" {
			t.Errorf("before its 401 page a viewer was told %q", got)
		}

		h.navigated("S1", "T1", "L401", false)
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

		const want = `{"dialog":{"page":"T1","id":1,"type":"signin","url":"https://a.example","message":"","text":""}}`
		if got := toldDialogTo(t, v); got != want {
			t.Errorf("a viewer was told %q, want %q", got, want)
		}

		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

		if got := f.last(); got != `S1 Page.reload {"loaderId":"L401"}` {
			t.Errorf("the answer sent %q, want that page reloaded", got)
		}

		if got := toldDialogTo(t, v); got != noDialog {
			t.Errorf("once answered a viewer was told %q", got)
		}

		// A FRAME'S CHALLENGE takes nothing given to the page.
		if c, ok := h.challenged("J1", challenge("r9", "F", "https://a.example")); ok {
			t.Errorf("a frame's challenge was answered %v", c.method)
		}

		h.frameCommitted("S1", "F", false, "https://b.example/", "LF")

		_, _ = h.documentAsked("J1", paused("r2", "T1"))

		c, ok := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
		if got := said(recordedCall{c.session, c.method, c.params}); !ok || !strings.Contains(got, `"password":"p"`) || !strings.Contains(got, `"username":"u"`) {
			t.Fatalf("the reload's challenge was answered %q, want what was typed", got)
		}

		// REFUSED: the same request is challenged again, and the person is asked again and told so.
		refused("r2", "https://a.example")
		_ = toldDialogTo(t, v)
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

		if got := toldDialogTo(t, v); !strings.Contains(got, `"id":3`) || !strings.Contains(got, `"again":true`) {
			t.Errorf("after a refused answer a viewer was told %q", got)
		}

		h.answerDialog(t.Context(), v, signInAnswer(3, true, "u", "p2"))

		// ANOTHER ORIGIN IS NEVER GIVEN IT, and nor is the right one after.
		refused("r3", "https://evil.example")
		refused("r4", "https://a.example")
	})
}

// WHAT WAS TYPED IS KEPT FOR ITS RELOAD ALONE.
func TestASignInsAnswerIsForgotten(t *testing.T) {
	t.Parallel()

	for name, forget := range map[string]func(*hub){
		"by another realm": func(h *hub) {
			h.signIns["T1"].given.realm = "another"
		},
		"by a commit":   func(h *hub) { h.frameCommitted("S1", "T1", true, signInPageAt, "L401") },
		"after a while": func(*hub) { time.Sleep(signInGiven); synctest.Wait() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, _, v := signInHub(t)

				_, _ = h.challenged("J1", challenge("r1", "T1", "https://a.example"))
				h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

				if h.kept() == nil {
					t.Fatal("nothing was kept for the reload")
				}

				forget(h)

				if g := h.kept(); g != nil && g.realm == "r" {
					t.Error("what was typed is still kept")
				}

				c, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
				if got := said(recordedCall{c.session, c.method, c.params}); !strings.Contains(got, "CancelAuth") {
					t.Errorf("a later challenge was answered %q", got)
				}
			})
		})
	}

	t.Run("by a reload that failed", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			h, f, v := signInHub(t)
			f.failing(map[string]error{"Page.reload": errors.New("no")})

			_, _ = h.challenged("J1", challenge("r1", "T1", "https://a.example"))
			h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
			h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

			if h.kept() != nil {
				t.Error("an answer whose reload failed is kept")
			}
		})
	})

	// A RELOAD REFUSED is asked for again while the page is the one it was, and no longer.
	for name, moved := range map[string]bool{"a page that stays": false, "a page that moved": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				f.failing(map[string]error{"Page.reload": errors.New("not yet")})

				_, _ = h.challenged("J1", challenge("r1", "T1", "https://a.example"))
				h.navigated("S1", "T1", "L401", false)
				h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

				go func() {
					time.Sleep(signInReloadWait + time.Millisecond)

					if moved {
						h.navigated("S1", "T1", "L2", false)
						h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
					}

					time.Sleep(signInReloadWait)
					f.failing(nil)
				}()

				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))
				time.Sleep(time.Second)

				asked, kept := len(f.of("Page.reload")), h.kept() != nil
				if moved && (asked != 2 || kept) || !moved && (asked != 4 || !kept) {
					t.Errorf("it was asked for %d times and the answer kept: %v", asked, kept)
				}
			})
		})
	}

	c := credential{user: "u", password: "hunter2"}
	a := dialogAnswer{User: "u", Password: "hunter2"}

	for _, got := range []string{fmt.Sprintf("%v %+v %#v %s", c, c, c, c), fmt.Sprintf("%v %+v %#v %s", a, a, a, a)} {
		if strings.Contains(got, "hunter2") {
			t.Errorf("a credential renders %q", got)
		}
	}
}

// A FRAME'S SIGN-IN IS HELD until the one holding input answers it, once, or its frame moves on.
func TestAFramesSignInIsHeldForItsAnswer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		watching, _ := h.join(false)
		_ = toldDialogTo(t, watching)

		asks := func(request, frame string) {
			t.Helper()

			if c, ok := h.challenged("J1", challenge(request, frame, "https://b.example")); ok {
				t.Fatalf("a frame's challenge was answered %q at once", c.method)
			}
		}

		answered := func() int { return len(f.of("Fetch.continueWithAuth")) }

		asks("r1", "F1")

		for _, w := range []*viewer{v, watching} {
			if got := toldDialogTo(t, w); !strings.Contains(got, `"type":"signin"`) || !strings.Contains(got, "https://b.example") {
				t.Errorf("a viewer was told %q", got)
			}
		}

		h.answerDialog(t.Context(), watching, signInAnswer(1, true, "u", "p"))
		h.answerDialog(t.Context(), v, signInAnswer(2, true, "u", "p"))
		h.answerDialog(t.Context(), v, signInAnswer(1, true, strings.Repeat("u", maxPageText+1), "p"))
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", strings.Repeat("p", maxPageText+1)))

		// A SCRIPT'S DIALOG COMES FIRST, and its answer is never the sign-in's.
		h.dialogOpened("S1", json.RawMessage(`{"url":"https://a.example/","message":"m","type":"alert"}`))
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

		if got := toldDialogTo(t, v); !strings.Contains(got, `"type":"alert"`) {
			t.Errorf("under a script's dialog the holder was told %q", got)
		}

		h.dialogClosed("S1")

		if answered() != 0 {
			t.Fatalf("answered %d times by nobody who may", answered())
		}

		// SHOWN AGAIN it has another number, and the one before it answers nothing.
		again := askedOf(t, v, "signin")

		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

		if answered() != 0 {
			t.Error("an answer to the sign-in as it was shown before was taken")
		}

		h.answerDialog(t.Context(), v, signInAnswer(again, true, "u", "p"))

		if got := f.last(); !strings.HasPrefix(got, "J1 Fetch.continueWithAuth") || !strings.Contains(got, `"password":"p"`) ||
			!strings.Contains(got, `"requestId":"r1"`) {
			t.Errorf("the answer sent %q", got)
		}

		h.answerDialog(t.Context(), v, signInAnswer(again, true, "u", "p"))

		if answered() != 1 {
			t.Errorf("one sign-in was answered %d times", answered())
		}

		// REFUSED, and then given up.
		asks("r1", "F1")

		if got := toldDialogTo(t, v); !strings.Contains(got, `"again":true`) {
			t.Errorf("after a refused answer the holder was told %q", got)
		}

		h.answerDialog(t.Context(), v, signInAnswer(4, false, "u", "p"))

		if got := f.last(); !strings.Contains(got, "CancelAuth") || strings.Contains(got, "password") {
			t.Errorf("a cancelled sign-in sent %q", got)
		}

		// OVER WITH ITS FRAME: another document asked for, one committed, the page's own commit, or it
		// gone. Another frame's stays.
		for name, over := range map[string]func(){
			"asked for another": func() { _, _ = h.documentAsked(h.signIns["T1"].joined[0], paused("r8", "F1")) },
			"committed":         func() { h.frameCommitted("S1", "F1", false, "https://b.example/", "LF") },
			"its page's commit": func() { h.frameCommitted("S1", "T1", true, signInPageAt, "L401") },
			"its page gone": func() {
				h.signInsGone("S1")

				if err := h.joinSignIns(t.Context(), "S1", "T1"); err != nil {
					t.Error(err)
				}
			},
		} {
			session := h.signIns["T1"].joined[0]
			if _, ok := h.challenged(session, challenge("r7", "F1", "https://b.example")); ok {
				t.Fatal("a frame's challenge was answered at once")
			}

			_ = toldDialogTo(t, v)
			h.frameCommitted("S1", "F2", false, "https://b.example/", "LF")
			h.frameCommitted("S9", "F1", false, "https://b.example/", "LF")
			_, _ = h.documentAsked(session, paused("r7", "F1"))

			if h.signInLocked("T1") == nil {
				t.Errorf("%s: another frame's commit, or its own request, ended it", name)
			}

			over()

			if got := toldDialogTo(t, v); got != noDialog {
				t.Errorf("%s: the holder was told %q", name, got)
			}
		}
	})
}

// NOTHING THAT IS NO SITE'S CHALLENGE IS ASKED, and a page is asked a bounded number.
func TestAChallengeNobodyIsAskedIsCancelled(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, _, _ := signInHub(t)

		cancelled := func(session string, params json.RawMessage) bool {
			c, ok := h.challenged(session, params)

			return ok && strings.Contains(said(recordedCall{c.session, c.method, c.params}), "CancelAuth")
		}

		if !cancelled("J1", json.RawMessage(`{"requestId":"r","frameId":"F","authChallenge":{"source":"Proxy","origin":"http://p"}}`)) {
			t.Error("a proxy's challenge is asked of a person")
		}

		if !cancelled("J9", challenge("r", "F", "https://b.example")) {
			t.Error("a challenge of no page the engine has is held")
		}

		for i := range maxSignIns {
			if cancelled("J1", challenge(fmt.Sprint(i), fmt.Sprint("F", i), "https://b.example")) {
				t.Fatalf("sign-in %d was cancelled", i)
			}
		}

		if !cancelled("J1", challenge("more", "more", "https://b.example")) {
			t.Error("one past the bound was held")
		}

		for _, bad := range []string{`{`, `{}`} {
			if _, ok := h.challenged("J1", json.RawMessage(bad)); ok {
				t.Errorf("%s was answered", bad)
			}

			if _, ok := h.documentAsked("J1", json.RawMessage(bad)); ok {
				t.Errorf("%s was let go on", bad)
			}
		}

		// A DOCUMENT IS LET GO ON WHOEVER ASKED, or its page would wait for ever.
		if c, ok := h.documentAsked("J9", paused("r", "F")); !ok || said(recordedCall{c.session, c.method, c.params}) != `J9 Fetch.continueRequest {"requestId":"r"}` {
			t.Errorf("a paused document is answered %q, %v", said(recordedCall{c.session, c.method, c.params}), ok)
		}
	})
}

// THE ENGINE'S SIGN-IN SESSION IS REPLACED BY A NEWER ONE, the old left only once the new takes
// challenges, and never while it holds one a person is being asked.
func TestASignInSessionIsReplacedByANewerOne(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)

		joined := func() []string { return h.signIns["T1"].joined }

		rejoin(t, h)

		if got := f.last(); got != ` Target.detachFromTarget {"sessionId":"J1"}` || !slices.Equal(joined(), []string{"J2"}) {
			t.Errorf("after a rejoin the last call is %q and %v is joined", got, joined())
		}

		if got := f.of("Fetch.enable"); !slices.Equal(got, []string{"J1", "J2"}) {
			t.Errorf("sign-ins were taken on %v", got)
		}

		f.failing(map[string]error{"Fetch.enable": errors.New("no")})
		rejoin(t, h)

		if got := f.last(); got != ` Target.detachFromTarget {"sessionId":"J3"}` || !slices.Equal(joined(), []string{"J2"}) {
			t.Errorf("after a rejoin that failed the last call is %q and %v is joined", got, joined())
		}

		// ONE BEGUN WHILE THE NEWER JOINS keeps its session too.
		gate := make(chan struct{})
		f.mu.Lock()
		f.fail, f.hold = nil, map[string]chan struct{}{"Fetch.enable": gate}
		f.mu.Unlock()

		done := make(chan struct{})
		go func() { rejoin(t, h); close(done) }()

		synctest.Wait()
		_, _ = h.challenged("J2", challenge("r1", "F", "https://b.example"))
		close(gate)
		<-done

		if !slices.Equal(joined(), []string{"J2"}) {
			t.Errorf("a session holding a sign-in was replaced: %v is joined", joined())
		}

		before := len(f.of("Target.attachToTarget"))
		rejoin(t, h)

		if got := len(f.of("Target.attachToTarget")); got != before {
			t.Error("a page a person is being asked for was joined again")
		}

		// A PAGE'S OWN HOLDS NO SESSION.
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
		c, _ := h.challenged("J2", challenge("r2", "T1", "https://a.example"))

		if err := h.deliver(t.Context(), c); err != nil {
			t.Fatal(err)
		}

		rejoin(t, h)

		if !slices.Equal(joined(), []string{"J5"}) {
			t.Errorf("with a page's own asked %v is joined, want a newer", joined())
		}
	})
}

// A SESSION IS NOT LEFT BEFORE THE REQUESTS IT ALONE WAS TOLD OF ARE OVER (#2776): Chrome tells nobody of
// their challenge then, and they wait for good.
func TestASessionIsKeptForTheRequestsItAloneWasToldOf(t *testing.T) {
	t.Parallel()

	// began is session told that frame asks for its document.
	began := func(t *testing.T, h *hub, session, request, frame string) {
		t.Helper()

		if c, ok := h.documentAsked(session, paused(request, frame)); !ok || c.session != session {
			t.Fatalf("a document asked for on %s was let on by %+v", session, c)
		}
	}

	ends := map[string]func(t *testing.T, h *hub){
		"committed":                func(_ *testing.T, h *hub) { h.frameCommitted("S1", "F", false, "https://b.example/", "L2") },
		"its frame gone":           func(_ *testing.T, h *hub) { h.frameCommitted("S1", "F", false, "", "") },
		"stopped":                  func(_ *testing.T, h *hub) { h.loadStopped("S1", "F") },
		"its page's document gone": func(_ *testing.T, h *hub) { h.frameCommitted("S1", "T1", true, "https://a.example/2", "L2") },
		"its frame asked for another, told to both": func(t *testing.T, h *hub) {
			t.Helper()
			began(t, h, "J2", "r9", "F")
			began(t, h, "J1", "r9", "F")
		},
	}

	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, _ := signInHub(t)
				joined := func(when string, want ...string) {
					t.Helper()

					if got := h.signIns["T1"].joined; !slices.Equal(got, want) {
						t.Fatalf("%s %v is joined, want %v", when, got, want)
					}
				}

				began(t, h, "J1", "r1", "F")
				rejoin(t, h)
				joined("while the older's request is under way", "J1", "J2")

				// NEVER A THIRD, however long it lasts; and what both were told of keeps neither.
				began(t, h, "J2", "r2", "G")
				began(t, h, "J1", "r2", "G")

				for range 5 {
					rejoin(t, h)
				}

				joined("a while later", "J1", "J2")

				if got := len(f.of("Target.detachFromTarget")); got != 0 {
					t.Fatalf("%d sessions were left", got)
				}

				h.loadStopped("S1", "another")
				h.loadStopped("another", "F")

				// NOR BY AN OLDER DOCUMENT OF ITS OWN that came late.
				h.navigating("S1", "F", "L2")
				h.frameCommitted("S1", "F", false, "https://b.example/", "L1")
				rejoin(t, h)
				joined("once another frame's ended", "J1", "J2")

				end(t, h)

				if got := h.signInPages(false); !slices.Equal(got, []string{"T1"}) {
					t.Errorf("with no application there %v are looked at, and the older would stay", got)
				}

				rejoin(t, h)
				joined("once it was over", "J2")
				h.loadStopped("S1", "G")
				h.loadStopped("S1", "F")
				rejoin(t, h)
				joined("at the next look", "J3")
			})
		})
	}
}

// A PAGE'S OLDER DOCUMENT THAT COMES LATE takes its frames' requests with it, never the page's own newer one; and
// what a page no longer moves to is forgotten.
func TestAPagesLateDocumentEndsNoNewerRequest(t *testing.T) {
	t.Parallel()

	h, _, _ := signInHub(t)
	s := h.signIns["T1"]

	for request, frame := range map[string]string{"r1": "F", "r2": "T1"} {
		h.navigating("S1", frame, "L"+request)

		if _, ok := h.documentAsked("J1", paused(request, frame)); !ok {
			t.Fatal("a document's request was not let on")
		}
	}

	h.navigating("another", "T1", "L9")
	h.frameCommitted("S1", "T1", true, "https://a.example/1", "L1")

	if len(s.under["J1"]) != 1 || !s.under["J1"]["T1"] || len(s.moves) != 1 {
		t.Fatalf("after an older document %v are under way and %v moved to", s.under["J1"], s.moves)
	}

	h.frameCommitted("S1", "T1", true, "https://a.example/2", "Lr2")

	if len(s.under["J1"]) != 0 || len(s.moves) != 0 {
		t.Errorf("after its own %v are under way and %v moved to", s.under["J1"], s.moves)
	}
}

// A LOAD THAT BEGAN keeps the session that took the page's requests then until one is told of its own, and a second
// at most: an application may hold the request.
func TestASessionIsKeptForALoadThatBegan(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		then func(h *hub)
		want []string
	}{
		"told to the older alone": {func(h *hub) { _, _ = h.documentAsked("J1", paused("r1", "F")) }, []string{"J1", "J2"}},
		"told to the newer":       {func(h *hub) { _, _ = h.documentAsked("J2", paused("r1", "F")) }, []string{"J2"}},
		"another frame's told":    {func(h *hub) { _, _ = h.documentAsked("J2", paused("r1", "G")) }, []string{"J1", "J2"}},
		"not told yet":            {func(*hub) { time.Sleep(signInRejoin - time.Millisecond) }, []string{"J1", "J2"}},
		"told to nobody":          {func(*hub) { time.Sleep(signInRejoin) }, []string{"J2"}},
		"over":                    {func(h *hub) { h.loadStopped("S1", "F") }, []string{"J2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, _, _ := signInHub(t)

				h.navigating("S1", "F", "L1")
				rejoin(t, h)

				if got := h.signIns["T1"].joined; !slices.Equal(got, []string{"J1", "J2"}) {
					t.Fatalf("as a load began %v is joined", got)
				}

				c.then(h)
				rejoin(t, h)

				if got := h.signIns["T1"].joined; !slices.Equal(got, c.want) {
					t.Errorf("%v is joined, want %v", got, c.want)
				}
			})
		})
	}
}

// A PAGE WHOSE SESSIONS ALL TAKE NOTHING is joined anew, and one gone is told of nothing.
func TestAPageWithNoSessionThatTakesIsJoined(t *testing.T) {
	t.Parallel()

	h, _, _ := signInHub(t)
	s := h.signIns["T1"]

	if _, ok := h.documentAsked("J1", paused("r1", "F")); !ok {
		t.Fatal("a document's request was not let on")
	}

	rejoin(t, h)
	h.sessionDetached("J1")

	if len(s.under["J1"]) != 0 {
		t.Errorf("a session gone is still told of %v", s.under["J1"])
	}

	s.joined, s.taking = []string{"J8", "J9"}, nil
	rejoin(t, h)

	if !slices.Equal(s.joined, []string{"J3"}) {
		t.Errorf("%v is joined, want a new one alone", s.joined)
	}
}

// A CHALLENGE TOLD TO THE SESSION THAT WAS KEPT is asked of a person once and answered there, and one answered is
// kept until its document has come: it may be challenged again.
func TestAKeptSessionsChallengeIsAskedOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)

		if _, ok := h.documentAsked("J1", paused("r1", "F")); !ok {
			t.Fatal("a document's request was not let on")
		}

		rejoin(t, h)

		if _, now := h.challenged("J1", challenge("r1", "F", "https://b.example")); now {
			t.Fatal("a frame's sign-in was answered with nobody asked")
		}

		if got := toldDialogTo(t, v); !strings.Contains(got, `"type":"signin"`) || len(h.signIns["T1"].asks) != 1 {
			t.Fatalf("the person was told %q, want one sign-in", got)
		}

		rejoin(t, h)
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "someone", "secret"))
		synctest.Wait()

		if got := f.of("Fetch.continueWithAuth"); !slices.Equal(got, []string{"J1"}) {
			t.Fatalf("it was answered on %v, want J1 alone", got)
		}

		rejoin(t, h)

		if got := h.signIns["T1"].joined; !slices.Equal(got, []string{"J1", "J2"}) {
			t.Fatalf("answered and not yet let in, %v is joined", got)
		}

		h.frameCommitted("S1", "F", false, "https://b.example/", "L2")
		rejoin(t, h)

		if got := h.signIns["T1"].joined; !slices.Equal(got, []string{"J2"}) {
			t.Errorf("once its document came %v is joined", got)
		}
	})
}

// A REQUEST READ WHILE ITS SESSION WAITS TO BE LEFT keeps it, unless the newer was told of it too.
func TestASessionToldAsItIsLeftIsKept(t *testing.T) {
	t.Parallel()

	for both, want := range map[bool][]string{false: {"J1", "J2"}, true: {"J2"}} {
		synctest.Test(t, func(t *testing.T) {
			h, f, _ := signInHub(t)
			gate := make(chan struct{})

			f.mu.Lock()
			f.hold = map[string]chan struct{}{"Target.detachFromTarget": gate}
			f.mu.Unlock()

			done := make(chan struct{})
			go func() { rejoin(t, h); close(done) }()

			synctest.Wait()

			for _, o := range map[bool][]string{false: {"J1"}, true: {"J2", "J1"}}[both] {
				if _, ok := h.documentAsked(o, paused("r1", "F")); !ok {
					t.Error("a document's request was not let on")
				}
			}

			close(gate)
			<-done

			if got := h.signIns["T1"].joined; !slices.Equal(got, want) {
				t.Errorf("told to both %t: %v is joined, want %v", both, got, want)
			}
		})
	}
}

// TWO JOINS OF ONE PAGE NEVER LEAVE EACH OTHER'S SESSION: the second does nothing.
func TestAPageIsJoinedByOneAtATime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)

		gate := make(chan struct{})
		f.mu.Lock()
		f.hold = map[string]chan struct{}{"Fetch.enable": gate}
		f.mu.Unlock()

		done := make(chan struct{})

		go func() {
			rejoin(t, h)
			close(done)
		}()

		synctest.Wait()

		if h.rejoinSignIns(t.Context(), "T1") != nil || len(f.of("Target.attachToTarget")) != 2 {
			t.Error("a page being joined was joined by another")
		}

		close(gate)
		<-done

		if got := h.signIns["T1"].joined; !slices.Equal(got, []string{"J2"}) {
			t.Errorf("%v is joined", got)
		}

		// NOR ITS FIRST, which its page waits for before it runs.
		gate = make(chan struct{})
		first := make(chan error, 1)

		f.mu.Lock()
		f.hold = map[string]chan struct{}{"Target.attachToTarget": gate}
		f.mu.Unlock()

		go func() { first <- h.joinSignIns(t.Context(), "S2", "T2") }()

		synctest.Wait()

		again := make(chan error, 1)

		go func() { again <- h.rejoinSignIns(t.Context(), "T2") }()

		synctest.Wait()

		if len(f.of("Target.attachToTarget")) != 3 {
			t.Error("a page being joined for the first time was joined by another")
		}

		close(gate)

		if err := errors.Join(<-first, <-again); err != nil {
			t.Error(err)
		}
	})
}

// A SESSION WHOSE ANSWER IS ON ITS WAY IS NOT LEFT, which would let its request go on unanswered.
func TestASessionIsNotLeftBeforeItsAnswerIsDelivered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)

		c, _ := h.challenged("J1", challenge("r1", "T1", "https://a.example"))
		rejoin(t, h)

		if len(f.of("Target.attachToTarget")) != 1 {
			t.Error("a session was replaced with its answer on its way")
		}

		// NOT WRITTEN IN ITS TIME, it is sent again; written and unanswered, never.
		f.mu.Lock()
		f.unwritten = map[string]int{"Fetch.continueWithAuth": 1}
		f.fail = map[string]error{"Fetch.continueWithAuth": context.DeadlineExceeded}
		f.mu.Unlock()

		if err := h.deliver(t.Context(), c); err == nil || len(f.of("Fetch.continueWithAuth")) != 1 {
			t.Errorf("an answer was written %d times: %v", len(f.of("Fetch.continueWithAuth")), err)
		}

		f.failing(map[string]error{"Fetch.continueWithAuth": errCDPClosed})

		if err := h.deliver(t.Context(), c); err == nil || len(f.of("Fetch.continueWithAuth")) != 1+signInTries {
			t.Errorf("an answer that failed to be written was sent %d times: %v", len(f.of("Fetch.continueWithAuth"))-1, err)
		}

		rejoin(t, h)

		if got := h.signIns["T1"].joined; !slices.Equal(got, []string{"J2"}) {
			t.Errorf("once delivered %v is joined, want a newer", got)
		}
	})
}

// A SESSION CHROME TOOK AWAY takes the sign-ins it held with it, and its page is joined again.
func TestASignInSessionGoneTakesItsSignIns(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, _, v := signInHub(t)

		if _, ok := h.challenged("J1", challenge("r1", "F", "https://b.example")); ok {
			t.Fatal("a frame's challenge was answered at once")
		}

		if len(h.signInPages(false)) != 0 || len(h.signInPages(true)) != 1 {
			t.Error("a page that is joined is to be joined again with no application connected")
		}

		_ = toldDialogTo(t, v)
		h.signInSessionGone("S1")
		h.signInSessionGone("J1")

		if got := toldDialogTo(t, v); got != noDialog || len(h.signInPages(false)) != 1 {
			t.Errorf("the holder was told %q, with %v to join", got, h.signInPages(false))
		}
	})
}

// ONLY THE CHALLENGED DOCUMENT'S COMMIT SHOWS ITS SIGN-IN: another, one restored from history among
// them, ends it. A page committed before it was listed is reloaded all the same.
func TestASignInIsShownOverItsOwnDocumentAlone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)

		_, _ = h.challenged("J1", challenge("r1", "T1", "https://a.example"))
		h.frameCommitted("S1", "T1", true, "https://a.example/other", "L9")

		if got := toldDialogTo(t, v); got != "" {
			t.Errorf("over another document the holder was told %q", got)
		}

		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

		if got := toldDialogTo(t, v); got != "" {
			t.Errorf("a sign-in that was over came back as %q", got)
		}

		_, _ = h.challenged("J1", challenge("r2", "T1", "https://a.example"))
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
		h.answerDialog(t.Context(), v, signInAnswer(2, true, "u", "p"))

		if got := f.last(); got != `S1 Page.reload {"loaderId":"L401"}` {
			t.Errorf("a page with no document named was sent %q", got)
		}
	})
}

// WITHOUT A SESSION OF ITS OWN NOTHING IS ASKED OF THE BROWSER, and a page that could not be joined
// is not kept.
func TestASignInSessionNotGivenIsNotUsed(t *testing.T) {
	t.Parallel()

	for name, f := range map[string]*fakeCaller{
		"refused": {fail: map[string]error{"Target.attachToTarget": errors.New("no")}},
		"unnamed": {},
		"taking nothing": {fail: map[string]error{"Fetch.enable": errors.New("no")},
			results: map[string]func(string) string{"Target.attachToTarget": func(string) string { return `{"sessionId":"J1"}` }}},
	} {
		h := newHub(f, quiet())

		if err := h.joinSignIns(t.Context(), "S1", "T1"); err == nil || len(h.signIns["T1"].joined) != 0 {
			t.Errorf("%s: joining answered %v with %v joined", name, err, h.signIns["T1"].joined)
		}

		// KEPT TO BE JOINED AGAIN, whether an application is connected or not, until its page is gone.
		if got := h.signInPages(false); !slices.Equal(got, []string{"T1"}) {
			t.Errorf("%s: %v is to be joined again", name, got)
		}

		h.signInsGone("S1")
		rejoin(t, h)

		if len(h.signIns) != 0 {
			t.Errorf("%s: a page gone is joined again", name)
		}

		if slices.Contains(f.of("Fetch.enable"), "") {
			t.Errorf("%s: the browser itself was asked for its requests", name)
		}
	}
}

// AN APPLICATION'S CONNECTION IS COUNTED WHILE IT IS OPEN, which is when the engine's sign-in
// sessions are kept the newest.
func TestAProxiedConnectionIsCountedWhileItIsOpen(t *testing.T) {
	t.Parallel()

	f := newFakeDevTools(t)
	l := listen(t)

	var clients atomic.Int64

	go func() {
		_ = serveCDP( //nolint:errcheck // ends with the test
			t.Context(), l, func() (endpoint, bool) {
				return endpoint{port: f.port(t), path: testBrowserPath, launch: testLaunch, clients: &clients}, true
			}, quiet())
	}()

	is := func(want int64) {
		t.Helper()

		for end := time.Now().Add(10 * time.Second); clients.Load() != want; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d connections are counted, want %d", clients.Load(), want)
			}
		}
	}

	status, _, conn := request(t, l.Addr().String(), upgrade("/devtools/browser", ""))
	if status != 101 {
		t.Fatalf("the upgrade was answered %d", status)
	}

	is(1)

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	is(0)
}

// A SIGN-IN BEGUN WHILE ITS SESSION WAITED TO BE LEFT keeps it, and is still asked.
func TestASessionIsNotLeftOnceItHoldsASignIn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)

		gate := make(chan struct{})
		f.mu.Lock()
		f.hold = map[string]chan struct{}{"Target.detachFromTarget": gate}
		f.mu.Unlock()

		done := make(chan struct{})

		go func() {
			rejoin(t, h)
			close(done)
		}()

		synctest.Wait()

		if _, ok := h.challenged("J1", challenge("r1", "F", "https://b.example")); ok {
			t.Fatal("a frame's challenge was answered at once")
		}

		close(gate)
		<-done

		if len(f.of("Target.detachFromTarget")) != 0 || !slices.Contains(h.signIns["T1"].joined, "J1") {
			t.Error("a session holding a sign-in was left")
		}

		if got := toldDialogTo(t, v); got == noDialog || got == "" {
			t.Errorf("the holder was told %q", got)
		}
	})
}

// A PAGE GONE WHILE IT IS JOINED leaves nothing joined, and one attached anew is not forgotten with
// the one before it.
func TestAPageGoneIsLeftAndItsReplacementKept(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)

		gate := make(chan struct{})
		f.mu.Lock()
		f.hold = map[string]chan struct{}{"Fetch.enable": gate}
		f.mu.Unlock()

		done := make(chan struct{})

		go func() {
			rejoin(t, h)
			close(done)
		}()

		synctest.Wait()

		if got := h.signInsGone("S1"); !slices.Equal(got, []string{"J1", "J2"}) {
			t.Errorf("%v are to be left", got)
		}

		close(gate)
		<-done

		if len(f.of("Target.detachFromTarget")) != 2 {
			t.Errorf("a page gone while it was joined had %d sessions left", len(f.of("Target.detachFromTarget")))
		}

		if err := h.joinSignIns(t.Context(), "S2", "T1"); err != nil {
			t.Fatal(err)
		}

		if got := h.signInsGone("J3"); got != nil {
			t.Errorf("a session of the engine's own was taken for its page's: %v", got)
		}

		if got := h.signInsGone("S1"); got != nil || h.signIns["T1"] == nil {
			t.Errorf("the page attached anew was forgotten with the one before it: %v", got)
		}

		if err := h.joinSignIns(t.Context(), "S9", "T9"); err != nil {
			t.Fatal(err)
		}

		if got := h.signInsGone("S9"); !slices.Equal(got, []string{"J4"}) || h.signIns["T9"] != nil || h.signIns["T1"] == nil {
			t.Errorf("another page gone left %v", got)
		}

		// ATTACHED ANEW with the one before it never said gone, that one's session is left.
		if err := h.joinSignIns(t.Context(), "S3", "T1"); err != nil {
			t.Fatal(err)
		}

		if len(f.of("Target.detachFromTarget")) != 3 || !slices.Equal(h.signIns["T1"].joined, []string{"J5"}) {
			t.Errorf("%v joined after %d were left", h.signIns["T1"].joined, len(f.of("Target.detachFromTarget")))
		}
	})
}

// A SESSION THAT COULD NOT TAKE SIGN-INS AND COULD NOT BE LEFT is no reason not to join its page again.
func TestASessionThatTakesNothingIsReplaced(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)
		h.signInSessionGone("J1")
		f.mu.Lock()
		f.fail = map[string]error{"Fetch.enable": errors.New("no")}
		f.unwritten = map[string]int{"Target.detachFromTarget": signInTries}
		f.mu.Unlock()
		rejoin(t, h)

		if len(h.signIns["T1"].joined) != 1 || len(h.signInPages(false)) != 1 {
			t.Errorf("with %v joined, %v are to be joined again", h.signIns["T1"].joined, h.signInPages(false))
		}

		f.failing(nil)
		rejoin(t, h)

		if got := h.signIns["T1"].joined; !slices.Equal(got, []string{"J3"}) || len(h.signInPages(false)) != 0 {
			t.Errorf("%v is joined", got)
		}
	})
}

// A SESSION CHROME TOOK AWAY AS IT WAS ENABLED takes nothing, and the one before it stays.
func TestASessionGoneAsItIsEnabledReplacesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)

		gate := make(chan struct{})
		f.mu.Lock()
		f.hold = map[string]chan struct{}{"Fetch.enable": gate}
		f.mu.Unlock()

		done := make(chan struct{})

		go func() {
			rejoin(t, h)
			close(done)
		}()

		synctest.Wait()
		h.signInSessionGone("J2")
		close(gate)
		<-done

		s := h.signIns["T1"]
		if !slices.Equal(s.joined, []string{"J1"}) || !slices.Equal(s.taking, []string{"J1"}) {
			t.Errorf("%v is joined and %v takes sign-ins", s.joined, s.taking)
		}
	})
}

// THE SESSION THAT WAS TO TAKE ITS PLACE GONE as it waited to be left, the older one stays.
func TestASessionIsNotLeftForOneThatWent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)

		gate := make(chan struct{})
		f.mu.Lock()
		f.hold = map[string]chan struct{}{"Target.detachFromTarget": gate}
		f.mu.Unlock()

		done := make(chan struct{})

		go func() {
			rejoin(t, h)
			close(done)
		}()

		synctest.Wait()
		h.signInSessionGone("J2")
		close(gate)
		<-done

		if s := h.signIns["T1"]; !slices.Equal(s.taking, []string{"J1"}) || len(f.of("Target.detachFromTarget")) != 0 {
			t.Errorf("%v takes sign-ins once the newer went", s.taking)
		}
	})
}

// THE LAST THAT TAKES A PAGE'S SIGN-INS IS NOT LEFT, whichever it is; one that takes none is.
func TestTheLastSessionTakingSignInsIsNotLeft(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)
		h.leaveSignIns(t.Context(), "S1", []string{"J1"})

		if len(f.of("Target.detachFromTarget")) != 0 {
			t.Error("the one session that takes a page's sign-ins was left")
		}

		h.mu.Lock()
		h.signIns["T1"].joined = append(h.signIns["T1"].joined, "J9")
		h.mu.Unlock()
		h.leaveSignIns(t.Context(), "S1", []string{"J9"})

		if got := f.left(); !slices.Equal(got, []string{"J9"}) {
			t.Errorf("%v left, want the one that takes nothing", got)
		}

		// OF TWO, ONE STAYS, though Chrome has not said yet that the first is gone.
		h.mu.Lock()
		h.signIns["T1"].joined = []string{"J1", "J8"}
		h.signIns["T1"].taking = []string{"J1", "J8"}
		h.mu.Unlock()
		f.failing(map[string]error{"Target.detachFromTarget": context.DeadlineExceeded})
		h.leaveSignIns(t.Context(), "S1", []string{"J1", "J8"})

		if got := f.left(); !slices.Equal(got, []string{"J9", "J1"}) {
			t.Errorf("%v left, want one of the two", got)
		}
	})
}

// A PAGE ATTACHED ANEW AS IT WAS JOINED has nothing taken on the session joined for the one before.
func TestASessionOfAPageReplacedTakesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)

		gate := make(chan struct{})
		f.mu.Lock()
		f.hold = map[string]chan struct{}{"Target.attachToTarget": gate}
		f.mu.Unlock()

		done := make(chan struct{})

		go func() {
			defer close(done)

			rejoin(t, h)
		}()

		synctest.Wait()
		_, _, _ = h.ownSignIns("S2", "T1")
		close(gate)
		<-done

		if got := f.of("Fetch.enable"); len(got) != 1 || !slices.Contains(f.left(), "J2") {
			t.Errorf("sign-ins were enabled on %v, and %v left", got, f.left())
		}
	})
}

// left is the sessions told to detach.
func (f *fakeCaller) left() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []string

	for _, c := range f.calls {
		if p, ok := c.params.(map[string]any); ok && c.method == "Target.detachFromTarget" {
			out = append(out, fmt.Sprint(p["sessionId"]))
		}
	}

	return out
}

// A SESSION WHOSE LEAVING WAS NOT WRITTEN is told again, or a request held on it waits for ever.
func TestASessionIsLeftThoughItsDetachWaited(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, _ := signInHub(t)
		f.mu.Lock()
		f.unwritten = map[string]int{"Target.detachFromTarget": 1}
		f.mu.Unlock()
		h.leaveSignIns(t.Context(), "S1", h.signInsGone("S1"))

		if len(f.of("Target.detachFromTarget")) != 1 {
			t.Error("a session was not left")
		}

		// A WRITE THAT FAILED WHOLE is tried again.
		f.mu.Lock()
		f.fail = map[string]error{"Target.detachFromTarget": errCDPClosed}
		f.mu.Unlock()

		h.leaveSignIns(t.Context(), "S1", []string{"J1"})

		if got := len(f.of("Target.detachFromTarget")); got != 1+signInTries {
			t.Errorf("a detach that failed to be written was sent %d times", got-1)
		}

		// WRITTEN, ITS REPLY LATE, it is not told again.
		f.failing(map[string]error{"Target.detachFromTarget": context.DeadlineExceeded})
		h.leaveSignIns(t.Context(), "S1", []string{"J1"})

		if got := len(f.of("Target.detachFromTarget")); got != 2+signInTries {
			t.Errorf("a detach whose reply was late was written %d times", got-1-signInTries)
		}
	})
}

// A REFUSED RELOAD'S TIME IS NOT ITS RETRY'S, which is given for all of its own.
func TestARetriedReloadHasItsOwnTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		f.failing(map[string]error{"Page.reload": errors.New("refused")})

		_, _ = h.challenged("J1", challenge("r1", "T1", "https://a.example"))
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

		go func() {
			time.Sleep(signInReloadWait / 2)
			f.failing(nil)
		}()

		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))
		time.Sleep(signInGiven - signInReloadWait/2)
		synctest.Wait()

		if len(f.of("Page.reload")) != 2 || h.kept() == nil {
			t.Errorf("after %d reloads the answer is kept: %v", len(f.of("Page.reload")), h.kept() != nil)
		}

		time.Sleep(signInReloadWait)
		synctest.Wait()

		if h.kept() != nil {
			t.Error("the answer outlived its time")
		}
	})
}

// WHAT WAS TYPED IS GIVEN ONCE AND IN ITS TIME, counted from when the reload is written, and a reload
// that was written is never sent again.
func TestAReloadIsWrittenOnceAndItsAnswerTimed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		f.failing(map[string]error{"Page.reload": context.DeadlineExceeded})

		_, _ = h.challenged("J1", challenge("r1", "T1", "https://a.example"))
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

		g := h.kept()
		if g == nil || len(f.of("Page.reload")) != 1 {
			t.Fatalf("a reload whose reply is late was written %d times, its answer %v", len(f.of("Page.reload")), g)
		}

		if want := time.Now().Add(signInGiven); !g.until.Equal(want) {
			t.Errorf("it is given until %v, want %v", g.until, want)
		}

		// ANSWERED ALREADY, though its reply is late: the same sign-in answered again asks for nothing.
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

		if n := len(f.of("Page.reload")); n != 1 || toldDialogTo(t, v) != noDialog {
			t.Errorf("answered twice, it was reloaded %d times", n)
		}

		// ITS TIMER LATE, it is given to nothing all the same.
		h.mu.Lock()
		g.until = time.Now()
		h.mu.Unlock()

		c, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
		if strings.Contains(said(recordedCall{c.session, c.method, c.params}), "Provide") {
			t.Error("what was typed was given past its time")
		}
	})
}

// turnsCaller answers each command with the next of outcomes, asked for its turn or not.
type turnsCaller struct {
	outcomes []func(still func() bool) error
}

func (c *turnsCaller) Call(ctx context.Context, session, method string, params, result any) error {
	return c.CallIf(ctx, nil, session, method, params, result)
}

func (c *turnsCaller) CallIf(_ context.Context, w *commit, _, _ string, _, _ any) error {
	next := c.outcomes[0]
	c.outcomes = c.outcomes[1:]

	began := false
	err := next(func() bool {
		began = w.begin()

		return began
	})

	if began {
		w.end(!errors.Is(err, errCDPClosed))
	}

	return err
}

// EACH TRY HAS ITS OWN TURN: a write that failed whole, and then a turn that never came, leave the
// command still to be written, a session's leaving and a sign-in's answer alike.
func TestEachTryHasItsOwnTurn(t *testing.T) {
	t.Parallel()

	for name, send := range map[string]func(*hub){
		"left": func(h *hub) { h.leaveSignIns(t.Context(), "S1", []string{"J1"}) },
		"answered": func(h *hub) {
			if err := h.deliver(t.Context(), signInCall{session: "J1", method: "Fetch.continueWithAuth"}); err != nil {
				t.Error(err)
			}
		},
	} {
		c := &turnsCaller{outcomes: []func(func() bool) error{
			func(still func() bool) error { still(); return errCDPClosed },
			func(func() bool) error { return context.DeadlineExceeded },
			func(still func() bool) error { still(); return nil },
		}}

		send(newHub(c, quiet()))

		if len(c.outcomes) != 0 {
			t.Errorf("%s: %d tries were never made", name, len(c.outcomes))
		}
	}
}

// signInAsked is a sign-in of page T1's, or of its frame F1's, shown to whoever holds the input.
func signInAsked(t *testing.T, h *hub, v *viewer, frame bool) {
	t.Helper()

	if frame {
		_, _ = h.challenged("J1", challenge("r1", "F1", "https://a.example"))
	} else {
		call, _ := h.challenged("J1", challenge("r1", "T1", "https://a.example"))
		if err := h.deliver(t.Context(), call); err != nil {
			t.Fatal(err)
		}

		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
	}

	if got := toldDialogTo(t, v); !strings.Contains(got, `"type":"signin"`) {
		t.Fatalf("the holder was told %q", got)
	}
}

// AN ANSWER IS FORGOTTEN ONCE ITS VIEWER HOLDS THE INPUT NO MORE, and only theirs: its reload's challenge is asked
// of whoever holds the input next.
func TestAnAnswerGoesWithItsViewer(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		after func(h *hub, v *viewer)
		given bool
	}{
		"its viewer left":         {func(h *hub, v *viewer) { h.leave(v) }, false},
		"its viewer ended alone":  {func(_ *hub, v *viewer) { v.end() }, false},
		"another viewer left":     {func(h *hub, _ *viewer) { o, _ := h.join(false); h.leave(o) }, true},
		"another took the input":  {func(h *hub, _ *viewer) { _, _ = h.join(true) }, false},
		"nothing happened":        {func(*hub, *viewer) {}, true},
		"it left after another's": {func(h *hub, v *viewer) { _, _ = h.join(true); h.leave(v) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				signInAsked(t, h, v, false)
				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

				g := h.kept()
				if g == nil {
					t.Fatal("nothing was kept for the reload")
				}

				c.after(h, v)

				if (name == "its viewer left" || name == "another took the input") && (h.kept() != nil || g.password != "") {
					t.Error("what a viewer who left typed is still kept")
				}

				call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
				if err := h.deliver(t.Context(), call); err != nil {
					t.Fatal(err)
				}

				if got := f.last(); strings.Contains(got, "hunter2") != c.given || !strings.Contains(got, `"requestId":"r2"`) {
					t.Errorf("the reload's challenge was answered %q, want what was typed: %v", got, c.given)
				}

				if c.given {
					return
				}

				h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

				next, _ := h.join(true)
				if got := toldDialogTo(t, next); !strings.Contains(got, `"type":"signin"`) {
					t.Errorf("the next to hold the input was told %q", got)
				}
			})
		})
	}
}

// AN ANSWER WHOSE VIEWER WENT BEFORE IT WAS WRITTEN IS NOT, and its sign-in stays open for the next.
func TestAnAnswerIsItsViewersAsItIsWritten(t *testing.T) {
	t.Parallel()

	for name, frame := range map[string]bool{"a frame's": true, "a page's own": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				signInAsked(t, h, v, frame)

				answers := map[bool]string{true: "Fetch.continueWithAuth", false: "Page.reload"}[frame]
				written := len(f.of(answers))

				f.mu.Lock()
				f.before = func(method string) {
					if method == answers {
						v.end()
					}
				}
				f.mu.Unlock()

				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))
				h.leave(v)

				if len(f.of(answers)) != written || h.kept() != nil {
					t.Fatal("an answer was written though its viewer had gone")
				}

				next, _ := h.join(true)
				if got := toldDialogTo(t, next); !strings.Contains(got, `"id":1,"type":"signin"`) {
					t.Fatalf("the next to hold the input was told %q", got)
				}

				h.answerDialog(t.Context(), next, signInAnswer(1, true, "u", "p"))

				if len(f.of(answers)) != written+1 {
					t.Error("the next one's answer was not written")
				}
			})
		})
	}
}

// AN ANSWER ON ITS WAY TO ITS RELOAD'S CHALLENGE that is not written is not left there: the challenge is
// cancelled, and asked of whoever holds the input, if its page still waits on it.
func TestAnAnswerNotGivenIsAskedAgain(t *testing.T) {
	t.Parallel()

	for name, as := range map[string]func(h *hub, f *fakeCaller, v *viewer){
		"its viewer left":  func(h *hub, _ *fakeCaller, v *viewer) { h.leave(v) },
		"its viewer ended": func(_ *hub, _ *fakeCaller, v *viewer) { v.end() },
		"nobody holds the input": func(h *hub, _ *fakeCaller, _ *viewer) {
			h.mu.Lock()
			defer h.mu.Unlock()

			h.holder = nil
		},
		"its time passed": func(*hub, *fakeCaller, *viewer) { time.Sleep(signInGiven) },
		"its turn never came": func(_ *hub, f *fakeCaller, _ *viewer) {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.unwritten = map[string]int{"Fetch.continueWithAuth": signInTries}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				signInAsked(t, h, v, false)
				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

				call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
				sent := len(f.of("Fetch.continueWithAuth"))

				as(h, f, v)

				if err := h.deliver(t.Context(), call); err != nil {
					t.Fatal(err)
				}

				if got := f.last(); len(f.of("Fetch.continueWithAuth")) != sent+1 || !strings.Contains(got, "CancelAuth") ||
					!strings.Contains(got, `"requestId":"r2"`) {
					t.Errorf("the challenge was answered %q, want it cancelled alone", got)
				}

				if h.signIns["T1"].holds("J1") {
					t.Error("the session still holds a request")
				}

				h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

				next, _ := h.join(true)
				if got := toldDialogTo(t, next); !strings.Contains(got, `"type":"signin"`) {
					t.Errorf("the next to hold the input was told %q", got)
				}
			})
		})
	}
}

// ONE NOT GIVEN ASKS NOTHING OVER A NEWER ONE of the same page.
func TestAnAnswerNotGivenLeavesANewerSignIn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		signInAsked(t, h, v, false)
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

		call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
		_, _ = h.documentAsked("J1", paused("r3", "T1"))
		_, _ = h.challenged("J1", challenge("r3", "T1", "https://a.example"))
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")

		if err := h.deliver(t.Context(), call); err != nil {
			t.Fatal(err)
		}

		if got := f.last(); strings.Contains(got, "hunter2") {
			t.Errorf("a request the page no longer waits on was answered %q", got)
		}

		if ask := h.signInLocked("T1"); ask == nil || ask.request != "r3" {
			t.Errorf("the page asks %+v, want its newer sign-in", ask)
		}
	})
}

// A PAGE THAT COMMITS WITH THE ANSWER ON ITS WAY asks nothing.
func TestAnAnswerBeingGivenIsNotAsked(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		signInAsked(t, h, v, false)
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))
		_ = toldDialogTo(t, v)

		call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
		h.frameCommitted("S1", "T1", true, signInPageAt, "L2")

		if ask := h.signInLocked("T1"); ask != nil {
			t.Errorf("the page asks %+v, want nothing", ask)
		}

		if err := h.deliver(t.Context(), call); err != nil {
			t.Fatal(err)
		}

		if got := f.last(); strings.Contains(got, "hunter2") {
			t.Errorf("a request over with its page's commit was answered %q", got)
		}
	})
}

// AN ANSWER OF WHICH NOTHING WAS WRITTEN leaves its sign-in open.
func TestAnAnswerNotWrittenLeavesItsSignInOpen(t *testing.T) {
	t.Parallel()

	closed := map[string]error{"Page.reload": errCDPClosed, "Fetch.continueWithAuth": errCDPClosed}
	for name, fails := range map[string]map[string]error{
		"a frame's":                  closed,
		"a page's own":               closed,
		"a page's own never allowed": {"Page.reload": errCDPRefused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				signInAsked(t, h, v, name == "a frame's")
				f.failing(fails)
				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))
				h.leave(v)

				next, _ := h.join(true)
				if got := toldDialogTo(t, next); !strings.Contains(got, `"id":1,"type":"signin"`) {
					t.Errorf("the next to hold the input was told %q", got)
				}
			})
		})
	}
}

// A PAGE ATTACHED ANEW as an answer is written is given none meant for the one before it.
func TestAnAnswerIsNotGivenToAPageReplaced(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		signInAsked(t, h, v, true)

		f.mu.Lock()
		f.before = func(method string) {
			if method == "Fetch.continueWithAuth" {
				_, _, _ = h.ownSignIns("S1", "T1")
			}
		}
		f.mu.Unlock()

		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

		if n := len(f.of("Fetch.continueWithAuth")); n != 0 {
			t.Errorf("a page replaced was answered %d times", n)
		}
	})
}

// A SIGN-IN OVER AS ITS ANSWER IS WRITTEN is given none.
func TestASignInOverIsNotAnswered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		signInAsked(t, h, v, true)

		f.mu.Lock()
		f.before = func(method string) {
			if method == "Fetch.continueWithAuth" {
				h.frameCommitted("S1", "F1", false, "https://b.example/", "LF")
			}
		}
		f.mu.Unlock()

		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

		if n := len(f.of("Fetch.continueWithAuth")); n != 0 {
			t.Errorf("a sign-in that was over was answered %d times", n)
		}
	})
}

// A PAGE'S OWN SIGN-IN DECLINED is over, and loads nothing.
func TestAPagesOwnSignInDeclinedIsOver(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		signInAsked(t, h, v, false)
		h.answerDialog(t.Context(), v, signInAnswer(1, false, "", ""))

		if got := toldDialogTo(t, v); got != noDialog {
			t.Errorf("once declined the holder was told %q", got)
		}

		if len(f.of("Page.reload")) != 0 || h.kept() != nil {
			t.Error("a sign-in declined was answered")
		}
	})
}

// A VIEWER WHO ENDED DECLINES NOTHING for the next to hold the input.
func TestAViewerEndedDeclinesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, _, v := signInHub(t)
		signInAsked(t, h, v, false)
		v.end()
		h.answerDialog(t.Context(), v, signInAnswer(1, false, "", ""))
		h.leave(v)

		next, _ := h.join(true)
		if got := toldDialogTo(t, next); !strings.Contains(got, `"id":1,"type":"signin"`) {
			t.Errorf("the next to hold the input was told %q", got)
		}
	})
}

// WHAT WAS KEPT GOES WITH ITS PAGE, attached anew or gone.
func TestAnAnswerKeptGoesWithItsPage(t *testing.T) {
	t.Parallel()

	for name, over := range map[string]func(*hub){
		"attached anew": func(h *hub) { _, _, _ = h.ownSignIns("S1", "T1") },
		"gone":          func(h *hub) { _ = h.signInsGone("S1") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, _, v := signInHub(t)
				signInAsked(t, h, v, false)
				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

				g := h.kept()
				over(h)

				if g == nil || g.password != "" {
					t.Error("what was typed outlived its page")
				}
			})
		})
	}
}

// A SESSION GONE is sent no answer it was to be given.
func TestAnAnswerIsNotSentToASessionGone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		signInAsked(t, h, v, false)
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

		call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
		h.signInSessionGone("J1")

		if err := h.deliver(t.Context(), call); err != nil {
			t.Fatal(err)
		}

		if got := f.last(); strings.Contains(got, "hunter2") {
			t.Errorf("a session gone was sent %q", got)
		}
	})
}

// ANOTHER NAVIGATION OF THE PAGE to the same origin and realm is given what was typed only while the
// viewer who typed it holds the input: the next to hold it sends the page nowhere with it.
func TestAnotherNavigationIsGivenOnlyItsViewersAnswer(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		after func(h *hub, v *viewer)
		given bool
	}{
		"its viewer stays":       {func(*hub, *viewer) {}, true},
		"its viewer left":        {func(h *hub, v *viewer) { h.leave(v) }, false},
		"its viewer ended":       {func(_ *hub, v *viewer) { v.end() }, false},
		"another took the input": {func(h *hub, _ *viewer) { _, _ = h.join(true) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				signInAsked(t, h, v, false)
				h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))
				_, _ = h.documentAsked("J1", paused("r2", "T1"))

				c.after(h, v)

				_, _ = h.documentAsked("J1", paused("r3", "T1"))

				call, _ := h.challenged("J1", challenge("r3", "T1", "https://a.example"))
				if err := h.deliver(t.Context(), call); err != nil {
					t.Fatal(err)
				}

				if got := f.last(); strings.Contains(got, "hunter2") != c.given || !strings.Contains(got, `"requestId":"r3"`) {
					t.Errorf("the second navigation was answered %q, want what was typed: %v", got, c.given)
				}

				f.mu.Lock()
				defer f.mu.Unlock()

				answers := 0

				for _, sent := range f.calls {
					if got := said(sent); strings.Contains(got, `"requestId":"r3"`) && strings.HasPrefix(got, "J1 Fetch.continueWithAuth") {
						answers++
					} else if strings.Contains(got, "hunter2") {
						t.Errorf("what was typed was sent: %q", got)
					}
				}

				if answers != 1 {
					t.Errorf("the second navigation was answered %d times, want once", answers)
				}
			})
		})
	}
}
