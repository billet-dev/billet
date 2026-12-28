package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// WHAT WAS MEANT FOR ONE SHOWING OF A PAGE IS NOT TAKEN IN THE NEXT, though its document is the same:
// its frames and its input have another number once the view has been elsewhere.
func TestAPageShownAgainHasAnotherNumber(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)
		h.addPage("S1", "T1", "", "")
		h.addPage("S2", "T2", "", "")

		v, _ := h.join(true)
		turn := func(target, session string) uint64 {
			h.choose(v, target)
			synctest.Wait()

			for len(v.frame) > 0 {
				<-v.frame
			}

			show(t, ctx, h, session)

			// AS ITS VIEWER IS TOLD IT.
			frame, ok := frameOf(v)
			if !ok {
				t.Fatalf("%s was not shown", target)
			}

			meta, _ := parseFrame(t, frame)
			if meta.Page != target {
				t.Fatalf("%s was shown as %s", target, meta.Page)
			}

			return meta.Doc
		}
		types := func(doc uint64, text string) {
			h.dispatch(ctx, v, inputTarget{"T1", doc}, "Input.insertText", typed(text))
		}

		first := turn("T1", "S1")
		types(first, "one")

		late := h.frameDocOf("S1")

		turn("T2", "S2")

		if got := h.frameDocOf("S1"); got.doc != noDoc {
			t.Errorf("a frame of a page the view had left was stamped %d", got)
		}

		h.choose(v, "T1")
		synctest.Wait()

		for len(v.frame) > 0 {
			<-v.frame
		}

		h.onFrame(ctx, "S1", frameParams(t, []byte("late"), 1), late)

		if _, ok := frameOf(v); ok {
			t.Error("a frame read in the first showing was shown in the second")
		}

		second := turn("T1", "S1")

		types(first, "late")
		types(second, "two")

		if got := f.texts(); first == second || !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("shown as %d and then as %d, the page was typed %q", first, second, got)
		}
	})
}

// A PAGE THE VIEW NEVER LEFT KEEPS ITS NUMBER, its screencast begun again or not: what goes on there
// goes on.
func TestAPageCastAgainKeepsItsNumber(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{fail: map[string]error{"Page.startScreencast": errors.New("not now")}}
		h, _ := startedHub(t, f)
		h.addPage("S1", "T1", "", "")
		_, _ = h.join(true)
		synctest.Wait()

		h.mu.Lock()
		before := h.pages[0].doc
		h.mu.Unlock()

		f.failing(nil)
		time.Sleep(2 * castRetry)
		synctest.Wait()

		if got := castDoc(h); got != before || len(f.of("Page.startScreencast")) != 2 {
			t.Errorf("cast %d times, the page went from %d to %d", len(f.of("Page.startScreencast")), before, got)
		}
	})
}

// A PAGE NO LONGER WANTED IS NEITHER BROUGHT FORWARD NOR CAST, however long either waited to be
// written; the one wanted now is both, though it is the same one again.
func TestAChoiceReplacedAsItWaitsIsNotCarriedOut(t *testing.T) {
	t.Parallel()

	for _, held := range []string{"Page.bringToFront", "Page.startScreencast"} {
		for name, tc := range map[string]struct {
			change, then func(h *hub, v *viewer)
			cast         []string
		}{
			"another":        {change: func(h *hub, v *viewer) { h.choose(v, "T2") }, cast: []string{"S2"}},
			"the same again": {func(h *hub, v *viewer) { h.choose(v, "T2") }, func(h *hub, v *viewer) { h.choose(v, "T1") }, []string{"S1"}},
			"nobody left":    {change: func(h *hub, v *viewer) { h.leave(v) }},
		} {
			t.Run(held+" "+name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					f := &fakeCaller{}
					h, _ := startedHub(t, f)
					h.addPage("S1", "T1", "", "")
					h.addPage("S2", "T2", "", "")

					v, _ := h.join(true)
					synctest.Wait()

					gate, begun := make(chan struct{}), make(chan string, 1)

					f.mu.Lock()
					f.calls, f.hold, f.started = nil, map[string]chan struct{}{held: gate}, begun
					f.refused = func(string) {
						if tc.then != nil {
							tc.then(h, v)
						}
					}
					f.mu.Unlock()

					h.choose(v, "T1")
					<-begun
					tc.change(h, v)

					f.mu.Lock()
					f.started = nil
					f.mu.Unlock()
					close(gate)
					synctest.Wait()

					brought := tc.cast
					if held == "Page.startScreencast" {
						brought = append([]string{"S1"}, tc.cast...)
					}

					if got := f.of("Page.bringToFront"); !slices.Equal(got, brought) {
						t.Errorf("%v were brought forward, want %v", got, brought)
					}

					if got := f.of("Page.startScreencast"); !slices.Equal(got, tc.cast) {
						t.Errorf("%v were cast, want %v", got, tc.cast)
					}
				})
			})
		}
	}
}

// AN ANSWER IS TO THE QUESTION AS IT WAS SHOWN: one shown again, the view having been elsewhere, has
// another number, and what was on its way to the first showing answers nothing.
func TestAQuestionShownAgainHasAnotherNumber(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		ask     func(h *hub)
		command string
	}{
		"a dialog": {func(h *hub) {
			h.dialogOpened("S1", json.RawMessage(`{"url":"https://a.example/","message":"m","type":"alert"}`))
		}, "Page.handleJavaScriptDialog"},
		"an account": {func(h *hub) {
			h.accountsAsked("S1", json.RawMessage(`{"dialogId":"1","dialogType":"AccountChooser","accounts":[{"name":"A"}]}`))
		}, "FedCm.dismissDialog"},
		"a sign-in": {func(h *hub) {
			_, _ = h.challenged("J1", challenge("r1", "F2", "https://a.example"))
		}, "Fetch.continueWithAuth"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				h.addPage("S2", "T2", "", "")
				h.choose(v, "T1")

				asked := func() uint64 {
					t.Helper()
					synctest.Wait()

					var told struct {
						Dialog *toldDialog `json:"dialog"`
					}

					if msg := toldDialogTo(t, v); msg == "" || json.Unmarshal([]byte(msg), &told) != nil || told.Dialog == nil {
						t.Fatalf("nothing is asked: %q", msg)
					}

					return told.Dialog.ID
				}
				answer := func(id uint64) int {
					h.answerDialog(t.Context(), v, mustJSON(map[string]any{"page": "T1", "id": id, "accept": false}))

					return len(f.of(tc.command))
				}

				tc.ask(h)

				first := asked()

				h.choose(v, "T2")
				h.choose(v, "T1")

				second := asked()

				if n := answer(first); first == second || n != 0 {
					t.Errorf("asked as %d and then as %d, the first was answered %d times", first, second, n)
				}

				if n := answer(second); n != 1 {
					t.Errorf("the question as it is shown was answered %d times", n)
				}
			})
		})
	}
}

// A PAGE'S SESSION READ AS GONE BEFORE ITS SIGN-INS ARE KNOWN is gone all the same: nobody is asked for
// it. And what is remembered of a session goes as it is forgotten.
func TestASessionGoneBeforeItsPageIsJoinedAsksNobody(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, _, _ := signInHub(t)
		h.sessionDetached("S2")

		if err := h.joinSignIns(t.Context(), "S2", "T1"); err != nil {
			t.Fatal(err)
		}

		h.mu.Lock()
		session := h.signIns["T1"].joined[0]
		h.mu.Unlock()

		call, ok := h.challenged(session, challenge("r1", "F2", "https://a.example"))
		if got := fmt.Sprint(call.params["authChallengeResponse"]); !ok || got != "map[response:CancelAuth]" {
			t.Errorf("a challenge of a page whose session went was answered %q", got)
		}

		h.removePage("S2", "")

		h.mu.Lock()
		defer h.mu.Unlock()

		if len(h.detached) != 0 {
			t.Errorf("%d sessions forgotten are remembered", len(h.detached))
		}
	})
}

// WHAT WAS TYPED IS WIPED AS ITS TIME ENDS, from whatever still points to it.
func TestAnAnswersTimeOverWipesIt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, _, v := signInHub(t)
		_, _ = h.challenged("J1", challenge("r1", "T1", "https://a.example"))
		h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))

		h.mu.Lock()
		given := h.signIns["T1"].given
		held := given != nil && given.password == "p"
		h.mu.Unlock()

		if !held {
			t.Fatal("the answer is not kept for its reload")
		}

		time.Sleep(signInGiven)
		synctest.Wait()

		h.mu.Lock()
		defer h.mu.Unlock()

		if h.signIns["T1"].given != nil || given.user != "" || given.password != "" || !given.spent {
			t.Error("what was typed outlived its time")
		}
	})
}

// A CHOICE TAKEN BACK BEFORE ITS PAGE CAME FORWARD LEAVES NOTHING: the page still in front keeps its
// number, and the finger on it stays down.
func TestAChoiceTakenBackLeavesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		h.addPageAt(0, "S0", "T0", "https://b.example/", "")
		synctest.Wait()
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		before := castDoc(h)
		back := false

		f.fakeCaller.mu.Lock()
		f.fakeCaller.before = func(method string) {
			if method == "Page.bringToFront" && !back {
				back = true

				h.choose(v, "T1")
			}
		}
		f.fakeCaller.mu.Unlock()

		h.choose(v, "T0")
		synctest.Wait()

		if got := f.took(); !back || castDoc(h) != before || len(got) != 0 || len(h.gestures) != 1 {
			t.Errorf("the page went from %d to %d, was sent %q and has %d gestures going on", before, castDoc(h), got, len(h.gestures))
		}
	})
}

// A HELD FRAME IS HELD THOUGH ITS PAGE'S CAST BEGINS AGAIN: it may show the document before, so neither
// one still waiting to be shown nor input naming one already shown is taken for the new cast's.
func TestAHeldFrameIsNotTheNextCasts(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx, v, f := heldPage(t)
		h.navigated("S1", "F1", "L1", false)

		held := h.frameDocOf("S1")

		h.mu.Lock()
		h.castLocked("")
		h.castLocked("S1")
		h.mu.Unlock()

		h.onFrame(ctx, "S1", frameParams(t, []byte("maybe the old page"), 1), held)

		if _, ok := frameOf(v); ok {
			t.Error("a held frame of the cast before was shown as the new one's")
		}

		show(t, ctx, h, "S1")
		h.dispatch(ctx, v, inputTarget{"T1", held.doc}, "Input.insertText", typed("on the held frame"))

		if got := f.texts(); len(got) != 0 {
			t.Errorf("the page was typed %q", got)
		}
	})
}

// A PAGE NEVER TOLD TO COME FORWARD IS NOT CAST BEHIND ANOTHER: both are tried again.
func TestAPageNotBroughtForwardIsTriedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{unwritten: map[string]int{"Page.bringToFront": 1}}
		h, _ := startedHub(t, f)
		h.addPage("S1", "T1", "", "")
		_, _ = h.join(true)
		synctest.Wait()

		if got := f.of("Page.startScreencast"); len(got) != 0 {
			t.Errorf("a page not brought forward was cast: %v", got)
		}

		time.Sleep(2 * castRetry)
		synctest.Wait()

		if brought, cast := f.of("Page.bringToFront"), f.of("Page.startScreencast"); len(brought) != 1 || len(cast) != 1 {
			t.Errorf("after its backoff the page was brought forward %d times and cast %d", len(brought), len(cast))
		}
	})
}

// AN ANSWER ALREADY WAITING TO BE WRITTEN IS TO THE SIGN-IN AS IT WAS SHOWN: one asked again meanwhile is
// given nothing, and stays open.
func TestAnAnswerWaitingIsForNoLaterShowing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ frame, command, elsewhere string }{
		{"F2", "Fetch.continueWithAuth", "a dialog"},
		{"T1", "Page.reload", "a dialog"},
		{"F2", "Fetch.continueWithAuth", "another page"},
		{"T1", "Page.reload", "another page"},
	} {
		frame, command := tc.frame, tc.command

		t.Run(command+" "+tc.elsewhere, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				_, _ = h.challenged("J1", challenge("r1", frame, "https://a.example"))
				h.frameCommitted("S1", "T1", frame == "T1", signInPageAt, "L401")

				gate, begun := make(chan struct{}), make(chan string, 1)

				f.mu.Lock()
				f.hold, f.started = map[string]chan struct{}{command: gate}, begun
				f.mu.Unlock()

				answered := make(chan struct{})

				go func() {
					defer close(answered)

					h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))
				}()

				<-begun

				if tc.elsewhere == "a dialog" {
					h.dialogOpened("S1", json.RawMessage(`{"url":"https://a.example/","message":"m","type":"alert"}`))
					h.dialogClosed("S1")
				} else {
					h.addPage("S2", "T2", "", "")
					h.choose(v, "T2")
				}

				f.mu.Lock()
				f.started = nil
				f.mu.Unlock()
				close(gate)
				<-answered

				if got := f.of(command); len(got) != 0 {
					t.Errorf("an answer to the sign-in as it was shown before was written: %v", got)
				}

				h.choose(v, "T1")
				h.mu.Lock()
				open := h.signInLocked("T1")
				kept := h.signIns["T1"].given
				h.mu.Unlock()

				if open == nil || open.id == 1 || kept != nil {
					t.Errorf("the sign-in asked again is %+v, with an answer kept: %v", open, kept != nil)
				}
			})
		})
	}
}

// A FRAME IS OF THE CAST IT WAS READ IN: one still waiting to be shown as its page's cast began again is
// not the new cast's, though its page kept its number, its hold having been released meanwhile.
func TestAFrameOfAnEarlierCastIsNotShown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx, v, _ := heldPage(t)
		h.navigated("S1", "F1", "L1", false)

		waiting := h.frameDocOf("S1")
		h.painted("S1", "F1", "L1")
		time.Sleep(2 * firstPaintMargin)

		before := castDoc(h)

		h.mu.Lock()
		h.castLocked("S1")
		h.mu.Unlock()

		h.onFrame(ctx, "S1", frameParams(t, []byte("maybe the old page"), 1), waiting)

		if _, ok := frameOf(v); ok || castDoc(h) != before {
			t.Errorf("a frame of the cast before was shown: %v, its page numbered %d and then %d", ok, before, castDoc(h))
		}

		show(t, ctx, h, "S1")
	})
}

// A CAST WHOSE START WAS NEVER ANSWERED MAY BE RUNNING: a page that commits before it is tried again has
// its first frame held, since it may be of the document before.
func TestACastThatMayBeRunningHoldsItsPagesFirstFrame(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		unanswered string
		held       bool
	}{
		"its start is not answered": {"Page.startScreencast", true},
		"it was stopped":            {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := &fakeCaller{}
				if tc.unanswered != "" {
					f.fail = map[string]error{tc.unanswered: context.DeadlineExceeded}
				}

				h, ctx := startedHub(t, f)
				h.addPage("S1", "T1", "", "")
				v, _ := h.join(true)
				synctest.Wait()

				if tc.unanswered == "" {
					h.leave(v)
					synctest.Wait()
				}

				h.navigated("S1", "F1", "L1", false)

				f.mu.Lock()
				f.fail = nil
				f.mu.Unlock()

				if tc.unanswered == "" {
					v, _ = h.join(true)
				} else {
					time.Sleep(2 * castRetry)
				}

				synctest.Wait()

				first := h.frameDocOf("S1")
				h.onFrame(ctx, "S1", frameParams(t, []byte("the first"), 1), first)
				h.dispatch(ctx, v, inputTarget{"T1", first.doc}, "Input.insertText", typed("on the first"))

				if got := f.texts(); (len(got) == 0) != tc.held {
					t.Errorf("on the first frame the page was typed %q, want it held: %v", got, tc.held)
				}
			})
		})
	}
}

// A PAGE THAT WAS NEVER TOLD TO COME FORWARD REPLACED NOTHING: the one in front keeps its number, and the
// finger on it stays down.
func TestAPageThatNeverCameForwardReplacesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		h.addPageAt(0, "S0", "T0", "https://b.example/", "")
		synctest.Wait()
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		before := castDoc(h)

		// ITS TURN CAME, and none of it was written.
		f.fakeCaller.mu.Lock()
		f.fail = map[string]error{"Page.bringToFront": errCDPClosed}
		f.fakeCaller.mu.Unlock()

		h.choose(v, "T0")
		synctest.Wait()

		f.fakeCaller.mu.Lock()
		f.fail = nil
		f.fakeCaller.mu.Unlock()

		h.choose(v, "T1")
		synctest.Wait()

		if got := f.took(); castDoc(h) != before || len(got) != 0 || len(h.gestures) != 1 {
			t.Errorf("the page went from %d to %d, was sent %q and has %d gestures going on", before, castDoc(h), got, len(h.gestures))
		}
	})
}
