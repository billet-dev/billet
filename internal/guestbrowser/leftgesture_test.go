package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// inputCaller keeps each input command written, as its session and type, a mouse's with its count and
// where it was.
type inputCaller struct {
	fakeCaller

	mu   sync.Mutex
	sent []string
	// silent is a session that answers no input event before its context ends.
	silent string
	// before runs once an input command waits to be written.
	before func()
}

func (f *inputCaller) CallIf(ctx context.Context, still func() bool, session, method string, params, result any) error {
	if f.before != nil && strings.HasPrefix(method, "Input.") {
		f.before()
	}

	if err := f.fakeCaller.CallIf(ctx, still, session, method, params, result); err != nil {
		return err
	}

	if !strings.HasPrefix(method, "Input.") {
		return nil
	}

	p, ok := params.(map[string]any)

	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case !ok:
		f.sent = append(f.sent, session+" "+method)
	case method == mouseEvent:
		f.sent = append(f.sent, fmt.Sprintf("%s %v %v at %v,%v", session, p["type"], p["clickCount"], p["x"], p["y"]))
	default:
		f.sent = append(f.sent, fmt.Sprintf("%s %v", session, p["type"]))
	}

	if session == f.silent {
		<-ctx.Done()

		return ctx.Err()
	}

	return nil
}

// took is what was sent since it was last asked.
func (f *inputCaller) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	sent := f.sent
	f.sent = nil

	return sent
}

// leftHub is a hub showing page T1 to a viewer who holds its input.
func leftHub(t *testing.T) (*hub, *inputCaller, *viewer) {
	t.Helper()

	f := &inputCaller{}
	h := newHub(f, quiet())

	go h.run(t.Context())

	h.addPage("S1", "T1", "https://a.example/", "")

	v, _ := h.join(true)
	synctest.Wait()
	show(t, t.Context(), h, "S1")

	return h, f, v
}

func finger(t *testing.T, h *hub, v *viewer, page, kind string, points ...map[string]any) {
	t.Helper()

	h.dispatch(t.Context(), v, inputTarget{page, castDoc(h)}, "Input.dispatchTouchEvent",
		map[string]any{"type": kind, "touchPoints": points})
}

func press(t *testing.T, h *hub, v *viewer, page, kind string, down int) {
	t.Helper()

	h.dispatch(t.Context(), v, inputTarget{page, castDoc(h)}, mouseEvent,
		map[string]any{"type": kind, "x": 5, "y": 6, "clickCount": 1, "button": "left", "buttons": down})
}

var aFinger = map[string]any{"x": 1, "y": 1, "id": 1}

// WHAT IS LEFT DOWN ON A PAGE IS ENDED THERE AT ONCE (#2612), as no click and no tap, once, and nothing
// is sent to the page that took its place.
func TestWhatIsLeftDownOnAPageIsEndedThere(t *testing.T) {
	t.Parallel()

	// AN END'S OWN COMMANDS, each on a line.
	begin := map[string]func(t *testing.T, h *hub, v *viewer){
		"S1 touchCancel": func(t *testing.T, h *hub, v *viewer) { t.Helper(); finger(t, h, v, "T1", "touchStart", aFinger) },
		"S1 Input.cancelDragging\nS1 mouseReleased 0 at -1,-1": func(t *testing.T, h *hub, v *viewer) { t.Helper(); press(t, h, v, "T1", "mousePressed", 1) },
	}

	leave := map[string]func(t *testing.T, h *hub, v *viewer){
		"another page opens": func(_ *testing.T, h *hub, _ *viewer) { h.addPage("S2", "T2", "https://b.example/", "") },
		"its viewer leaves":  func(_ *testing.T, h *hub, v *viewer) { h.leave(v) },
		"another viewer takes the input": func(_ *testing.T, h *hub, _ *viewer) {
			_, _ = h.join(true)
		},
		"a dialog closes over it": func(t *testing.T, h *hub, _ *viewer) {
			t.Helper()

			h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
			h.addPage("S2", "T2", "https://b.example/", "")
			synctest.Wait()

			if len(h.gestures) != 1 {
				t.Error("a page with a dialog open was not left as it was")
			}

			h.dialogClosed("S1")
		},
	}

	for want, begin := range begin {
		for how, leave := range leave {
			t.Run(strings.Fields(want)[1]+"/"+how, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					h, f, v := leftHub(t)
					begin(t, h, v)
					synctest.Wait()

					if got := f.took(); len(got) != 1 {
						t.Fatalf("while it is watched the page was sent %q", got)
					}

					leave(t, h, v)
					synctest.Wait()

					if got := f.took(); strings.Join(got, "\n") != want {
						t.Errorf("the page left was sent %q, want %q", got, want)
					}

					h.poke()
					time.Sleep(3 * leftEndRetry)
					synctest.Wait()

					if got := f.took(); len(got) != 0 {
						t.Errorf("and then %q", got)
					}
				})
			})
		}
	}
}

// A FINGER DOWN ON THE PAGE BEING WATCHED STAYS DOWN, whatever else goes on around it.
func TestAFingerOnTheWatchedPageIsNotLifted(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		h.addPageAt(0, "S0", "T0", "https://older.example/", "")
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		_, _ = h.join(false)
		h.removePage("S0", "")
		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		h.dialogClosed("S1")
		h.poke()
		synctest.Wait()

		if got := f.took(); len(got) != 0 {
			t.Errorf("a page still watched was sent %q", got)
		}

		finger(t, h, v, "T1", "touchEnd")

		if got := f.took(); !slices.Equal(got, []string{"S1 touchEnd"}) {
			t.Errorf("its finger's own end was sent as %q", got)
		}
	})
}

// BACK ON THE PAGE, the next touch is one of its own.
func TestATouchAfterComingBackIsItsOwn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)
		h.addPage("S2", "T2", "https://b.example/", "")
		synctest.Wait()
		h.choose(v, "T1")
		synctest.Wait()
		show(t, t.Context(), h, "S1")
		finger(t, h, v, "T1", "touchStart", aFinger)
		finger(t, h, v, "T1", "touchEnd")

		want := []string{"S1 touchStart", "S1 touchCancel", "S1 touchStart", "S1 touchEnd"}
		if got := f.took(); !slices.Equal(got, want) || len(h.gestures) != 0 {
			t.Errorf("the page was sent %q with %d gestures left, want %q and none", got, len(h.gestures), want)
		}
	})
}

// A DOCUMENT GONE IS OWED NOTHING, and nor is the one in its place.
func TestADocumentGoneIsSentNoEnd(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		h.navigated("S1", "F", "L2", false)
		h.addPage("S2", "T2", "https://b.example/", "")
		synctest.Wait()

		if got := f.took(); len(got) != 0 {
			t.Errorf("a document that had no finger down was sent %q", got)
		}
	})
}

// A PAGE LEFT THAT ANSWERS NOTHING holds up the page watched for leftEndBound, and is not asked twice.
func TestAPageLeftDoesNotHoldUpTheNext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)

		f.mu.Lock()
		f.silent = "S1"
		f.mu.Unlock()

		h.addPage("S2", "T2", "https://b.example/", "")

		// ITS END IS WRITTEN by now, and waits for its answer.
		time.Sleep(time.Millisecond)
		show(t, t.Context(), h, "S2")

		began := time.Now()
		finger(t, h, v, "T2", "touchStart", aFinger)

		if waited := time.Since(began); waited == 0 || waited > leftEndBound {
			t.Errorf("the page watched waited %v for the one left, want some of %v", waited, leftEndBound)
		}

		time.Sleep(3 * leftEndRetry)

		want := []string{"S1 touchStart", "S1 touchCancel", "S2 touchStart"}
		if got := f.took(); !slices.Equal(got, want) {
			t.Errorf("Chrome was sent %q, want %q", got, want)
		}
	})
}

// AN END THAT COULD NOT BE WRITTEN is tried again until it is.
func TestAnEndNotWrittenIsTriedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		f.fakeCaller.mu.Lock()
		f.unwritten = map[string]int{"Input.dispatchTouchEvent": 1}
		f.fakeCaller.mu.Unlock()

		h.addPage("S2", "T2", "https://b.example/", "")
		synctest.Wait()

		if got := f.took(); len(got) != 0 {
			t.Fatalf("the page left was sent %q, want its first end not written", got)
		}

		time.Sleep(leftEndRetry)
		synctest.Wait()

		if got := f.took(); !slices.Equal(got, []string{"S1 touchCancel"}) {
			t.Errorf("tried again it was sent %q", got)
		}
	})
}

// A BUTTON LET GO UNDER A DIALOG is let go on the page as the dialog closes, as no click.
func TestAReleaseUnderADialogIsSentAsItCloses(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		press(t, h, v, "T1", "mousePressed", 1)
		_ = f.took()

		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		press(t, h, v, "T1", "mouseReleased", 0)
		synctest.Wait()

		if got := f.took(); len(got) != 0 {
			t.Fatalf("with its dialog open the page was sent %q", got)
		}

		h.dialogClosed("S1")
		synctest.Wait()

		want := []string{"S1 Input.cancelDragging", "S1 mouseReleased 0 at -1,-1"}
		if got := f.took(); !slices.Equal(got, want) {
			t.Errorf("as it closed the page was sent %q, want %q", got, want)
		}
	})
}

// A PAGE STILL CAST IS STILL WATCHED: its holder may be sending to it until the cast moves on.
func TestAPageStillCastKeepsItsFinger(t *testing.T) {
	t.Parallel()

	f := &inputCaller{}
	h := newHub(f, quiet())
	h.addPage("S1", "T1", "https://a.example/", "")

	v, _ := h.join(true)

	h.mu.Lock()
	h.castLocked("S1")
	h.mu.Unlock()
	show(t, t.Context(), h, "S1")
	finger(t, h, v, "T1", "touchStart", aFinger)
	_ = f.took()

	h.addPage("S2", "T2", "https://b.example/", "")

	if ended := h.endLeft(t.Context()); !ended || len(f.took()) != 0 {
		t.Error("a page still cast was sent an end")
	}

	h.mu.Lock()
	h.castLocked("S2")
	h.mu.Unlock()

	if ended := h.endLeft(t.Context()); !ended || !slices.Equal(f.took(), []string{"S1 touchCancel"}) {
		t.Error("a page no longer cast was not sent its end")
	}
}

// AN END IS CHECKED AS IT IS WRITTEN: a document that commits while it waits is sent nothing.
func TestAnEndWaitingIsNotSentToANewDocument(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		waited := false
		f.before = func() {
			waited = true

			h.navigated("S1", "F", "L2", false)
		}

		h.addPage("S2", "T2", "https://b.example/", "")
		time.Sleep(3 * leftEndRetry)
		synctest.Wait()

		if got := f.took(); !waited || len(got) != 0 {
			t.Errorf("asked %v, and the new document was sent %q", waited, got)
		}
	})
}
