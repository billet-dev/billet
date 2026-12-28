package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// duringWrite has f call run while the first command of method is being written.
func (f *fakeCaller) duringWrite(method string, run func()) {
	f.mu.Lock()
	defer f.mu.Unlock()

	begun := false
	f.during = func(m string) {
		if m == method && !begun {
			begun = true

			run()
		}
	}
}

// A TAKEOVER WAITS FOR NO REPLY: one that comes while the holder's event waits to be written is had at
// once, and that event is never written.
func TestATakeoverEndsAnEventNotYetWritten(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		f := &fakeCaller{hold: map[string]chan struct{}{"Input.insertText": gate}, started: make(chan string, 1)}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "", "")

		first, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		typed := func(v *viewer, text string) {
			h.dispatch(ctx, v, inputTarget{"T1", 1}, "Input.insertText", map[string]any{"text": text})
		}

		dispatched := make(chan struct{})

		go func() {
			defer close(dispatched)

			typed(first, "one")
		}()

		<-f.started

		next, _ := h.join(true)
		if next == nil {
			t.Fatal("the takeover was refused")
		}

		close(gate)
		<-dispatched

		f.mu.Lock()
		f.hold = nil
		f.mu.Unlock()

		typed(first, "stale")
		typed(next, "two")

		if got := f.texts(); !slices.Equal(got, []string{"two"}) {
			t.Errorf("the page was typed %q, want what the new holder typed alone", got)
		}
	})
}

// A TAKEOVER, OR A LEAVING, THAT COMES AS AN EVENT IS BEING WRITTEN IS DONE ONLY ONCE IT IS WRITTEN: no
// other holds the input before, and nothing the last one sends is written after.
func TestAChangeOfHolderWaitsForTheWriteBegun(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(h *hub, v *viewer){
		"taken over": func(h *hub, _ *viewer) { _, _ = h.join(true) },
		"left":       func(h *hub, v *viewer) { h.leave(v) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeCaller{}
			h, ctx := startedHub(t, f)
			h.addPage("S1", "T1", "", "")

			v, _ := h.join(true)
			await(t, "the page to be cast", func() bool {
				h.mu.Lock()
				defer h.mu.Unlock()

				return h.casting == "S1"
			})
			show(t, ctx, h, "S1")

			var early atomic.Bool

			changed := make(chan struct{})

			f.duringWrite("Input.insertText", func() {
				go func() {
					defer close(changed)

					change(h, v)
				}()

				await(t, "the viewer's leave to end", v.act.over.Load)

				// LONG ENOUGH for a change that waits for nothing to be done.
				select {
				case <-changed:
					early.Store(true)
				case <-time.After(200 * time.Millisecond):
				}

				h.mu.Lock()
				if h.holder != v {
					early.Store(true)
				}
				h.mu.Unlock()
			})

			h.dispatch(ctx, v, inputTarget{"T1", 1}, "Input.insertText", map[string]any{"text": "one"})
			<-changed

			if early.Load() {
				t.Error("the change was done while an event was being written")
			}

			h.dispatch(ctx, v, inputTarget{"T1", 1}, "Input.insertText", map[string]any{"text": "stale"})

			if got := f.texts(); !slices.Equal(got, []string{"one"}) {
				t.Errorf("the page was typed %q, want the event begun alone", got)
			}
		})
	}
}

// await waits for what until says; the bound is a failure's alone.
func await(t *testing.T, what string, until func() bool) {
	t.Helper()

	for began := time.Now(); !until(); time.Sleep(time.Millisecond) {
		if time.Since(began) > 30*time.Second {
			t.Errorf("waited too long for %s", what)

			return
		}
	}
}

// WHATEVER A VIEWER DOES IS WRITTEN UNDER ITS LEAVE, which a change of holder waits for: each command
// that carries a person's act holds it from its check until its write has ended.
func TestWhatAViewerDoesIsWrittenUnderItsLeave(t *testing.T) {
	t.Parallel()

	const chooser = `{"dialogId":"1","dialogType":"AccountChooser","accounts":[{"name":"A"}]}`

	account := func(kind string, answer map[string]any) func(*testing.T, *hub, *viewer) {
		return func(t *testing.T, h *hub, v *viewer) {
			t.Helper()
			h.accountsAsked("S1", json.RawMessage(strings.Replace(chooser, "AccountChooser", kind, 1)))

			answer["page"], answer["id"] = "T1", 1
			h.answerDialog(t.Context(), v, mustJSON(answer))
		}
	}

	for method, do := range map[string]func(*testing.T, *hub, *viewer){
		"Input.insertText": func(t *testing.T, h *hub, v *viewer) {
			t.Helper()
			show(t, t.Context(), h, "S1")
			h.dispatch(t.Context(), v, inputTarget{"T1", castDoc(h)}, "Input.insertText", map[string]any{"text": "a"})
		},
		"Page.handleJavaScriptDialog": func(t *testing.T, h *hub, v *viewer) {
			t.Helper()
			h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
			h.answerDialog(t.Context(), v, mustJSON(map[string]any{"page": "T1", "id": 1, "accept": true}))
		},
		"FedCm.selectAccount":     account("AccountChooser", map[string]any{"accept": true, "account": 0}),
		"FedCm.dismissDialog":     account("AccountChooser", map[string]any{"accept": false}),
		"FedCm.clickDialogButton": account("Error", map[string]any{"accept": true}),
		"Page.reload": func(t *testing.T, h *hub, v *viewer) {
			t.Helper()
			signInAsked(t, h, v, false)
			h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))
		},
		"Fetch.continueWithAuth": func(t *testing.T, h *hub, v *viewer) {
			t.Helper()
			signInAsked(t, h, v, true)
			h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "p"))
		},
	} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				synctest.Wait()
				holdsLeave(t, f, method, v, func() { do(t, h, v) })
			})
		})
	}

	// WHAT WAS KEPT FOR A RELOAD is its viewer's as its challenge is given it, too.
	t.Run("what was kept", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			h, f, v := signInHub(t)
			signInAsked(t, h, v, false)
			h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

			call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))

			holdsLeave(t, f, "Fetch.continueWithAuth", v, func() {
				if err := h.deliver(t.Context(), call); err != nil {
					t.Error(err)
				}
			})

			if !strings.Contains(f.last(), "hunter2") {
				t.Errorf("the challenge was answered %q, not with what was kept", f.last())
			}
		})
	})
}

// holdsLeave fails unless do has method written, and v's leave is held as it is.
func holdsLeave(t *testing.T, f *fakeCaller, method string, v *viewer, do func()) {
	t.Helper()

	written, free := false, false

	f.duringWrite(method, func() {
		if written = true; v.act.mu.TryLock() {
			free = true

			v.act.mu.Unlock()
		}
	})

	do()

	if !written || free {
		t.Errorf("%s was written: %v, with its viewer's leave free: %v", method, written, free)
	}
}

// A CHALLENGE READ AS ITS RELOAD IS BEING WRITTEN IS THAT RELOAD'S: it waits until the write has ended,
// and is given what was typed; and is asked of the next to hold the input where its viewer's leave ended.
func TestAChallengeWaitsForItsReloadsWrite(t *testing.T) {
	t.Parallel()

	for name, over := range map[string]bool{"its viewer holds on": false, "its viewer is over": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// OFF THE BUBBLE: what waits, waits on a lock, which a bubble does not count as waiting.
			f := &fakeCaller{results: map[string]func(string) string{
				"Target.attachToTarget": func(string) string { return `{"sessionId":"J1"}` },
			}}
			h, ctx := startedHub(t, f)

			if err := h.joinSignIns(ctx, "S1", "T1"); err != nil {
				t.Fatal(err)
			}

			h.addPage("S1", "T1", "https://a.example/", "")

			v, _ := h.join(true)
			signInAsked(t, h, v, false)

			var early atomic.Bool

			answered := make(chan signInCall, 1)

			f.duringWrite("Page.reload", func() {
				go func() {
					call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))
					answered <- call
				}()

				if over {
					v.end()
				}

				select {
				case call := <-answered:
					early.Store(true)
					answered <- call
				case <-time.After(200 * time.Millisecond):
				}
			})

			h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

			call := <-answered
			if early.Load() {
				t.Error("the challenge was decided while its reload was being written")
			}

			if given := strings.Contains(string(mustJSON(call.params)), "hunter2"); given == over {
				t.Errorf("the challenge was given what was typed: %v, its viewer over: %v", given, over)
			}

			if over && h.kept() != nil {
				t.Error("what a viewer who may act no more typed was kept")
			}
		})
	}
}

// A VIEWER'S ACT IS WRITTEN WITHIN ITS OWN BOUND, not its call's: a Chrome that reads nothing keeps a
// change of holder no longer than that, and the connection a write was cut short on is closed, its act
// told so before its leave is given up.
func TestAViewersActHasItsOwnBound(t *testing.T) {
	t.Parallel()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = outW.Close()
		_ = inR.Close()
	})

	c := newCDP(outR, inW)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var a act

	told := false
	w := &commit{by: &a, done: func(whole bool) {
		told = !whole && !a.mu.TryLock()
	}}

	began := time.Now()

	// LARGER THAN A PIPE HOLDS, which nothing reads.
	err = c.CallIf(ctx, w, "", "Input.insertText", map[string]string{"text": strings.Repeat("a", 1<<20)}, nil)
	if !errors.Is(err, errCDPClosed) || ctx.Err() != nil {
		t.Fatalf("CallIf = %v after %v, want errCDPClosed within the act's bound", err, time.Since(began))
	}

	if !told {
		t.Error("the act was not told its write was cut short while its leave was held")
	}

	a.stop()
	a.settle()

	if err := c.CallIf(ctx, w, "", "Input.insertText", nil, nil); !errors.Is(err, errCDPClosed) {
		t.Errorf("a call after it = %v, want errCDPClosed", err)
	}
}

// NOTHING IS WRITTEN UNDER A LEAVE THAT ENDED, nor its own check asked; and it is not left held.
func TestALeaveThatEndedWritesNothing(t *testing.T) {
	t.Parallel()

	var a act

	asked := false
	w := &commit{by: &a, still: func() bool {
		asked = true

		return true
	}}

	a.stop()

	if w.begin() || asked {
		t.Errorf("a leave that ended was let write, its check asked: %v", asked)
	}

	if !a.mu.TryLock() {
		t.Error("a refused write keeps the leave held")
	}
}

// A RELOAD THAT WAS NOT WRITTEN MAKES NO CHALLENGE, so nothing is kept for one from the moment its write
// failed: another request's challenge may be read before the reload is given up.
func TestNothingIsKeptForAReloadNotWritten(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := signInHub(t)
		signInAsked(t, h, v, false)

		reply := make(chan struct{})

		f.mu.Lock()
		f.fail = map[string]error{"Page.reload": errCDPClosed}
		f.reply = map[string]chan struct{}{"Page.reload": reply}
		f.mu.Unlock()

		answered := make(chan struct{})

		go func() {
			defer close(answered)

			h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))
		}()

		synctest.Wait()

		if len(f.of("Page.reload")) != 1 {
			t.Fatal("the reload was not tried")
		}

		if h.kept() != nil {
			t.Error("what was typed is kept for a reload that was not written")
		}

		close(reply)
		<-answered
	})
}

// A PRESS WHOSE WRITE FAILED IS NONE ITS PAGE LOST: it is not waited for as one the page did not hear.
func TestAPressNotWrittenIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		fail error
		want int
	}{"written": {nil, 1}, "not written": {errCDPClosed, 0}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := &fakeCaller{fail: map[string]error{mouseEvent: c.fail}}
				h, ctx := startedHub(t, f)
				h.addPage("S1", "T1", "", "")

				v, _ := h.join(true)
				synctest.Wait()
				show(t, ctx, h, "S1")
				h.dispatch(ctx, v, inputTarget{"T1", castDoc(h)}, mouseEvent, map[string]any{"type": "mousePressed", "clickCount": 1})

				h.mu.Lock()
				defer h.mu.Unlock()

				if len(h.presses.sent) != c.want {
					t.Errorf("%d presses are waited for, want %d", len(h.presses.sent), c.want)
				}
			})
		})
	}
}
