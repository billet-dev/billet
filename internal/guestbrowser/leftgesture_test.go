package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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
	// silent is a session that answers no input event before its context ends, and unwrite part of the
	// session and the parameters of a command not written the next time.
	silent, unwrite string
	// before runs once an input command waits to be written, and after once one was, before its answer.
	before, after func()
	// gone is a session Chrome refuses every command to.
	gone string
}

func (f *inputCaller) CallIf(ctx context.Context, w *commit, session, method string, params, result any) error {
	if f.before != nil && strings.HasPrefix(method, "Input.") {
		f.before()
	}

	f.mu.Lock()
	unwritten := f.unwrite != "" && params != nil && strings.Contains(session+" "+fmt.Sprint(params), f.unwrite)
	if unwritten {
		f.unwrite = ""
	}
	f.mu.Unlock()

	if unwritten {
		return errCDPNotSent
	}

	if err := f.fakeCaller.CallIf(ctx, w, session, method, params, result); err != nil {
		return err
	}

	if !strings.HasPrefix(method, "Input.") {
		return nil
	}

	p, ok := params.(map[string]any)

	f.mu.Lock()

	switch {
	case !ok:
		f.sent = append(f.sent, session+" "+method)
	case method == mouseEvent:
		f.sent = append(f.sent, fmt.Sprintf("%s %v %v at %v,%v", session, p["type"], p["clickCount"], p["x"], p["y"]))
	default:
		f.sent = append(f.sent, fmt.Sprintf("%s %v", session, p["type"]))
	}

	silent, gone := session == f.silent, session == f.gone
	f.mu.Unlock()

	if f.after != nil {
		f.after()
	}

	if gone {
		return fmt.Errorf("CDP: %w", errCDPRefused)
	}

	if silent {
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

// casts has the view on session's page, as the hub's own loop would.
func casts(h *hub, session string) {
	h.mu.Lock()
	h.castLocked(session)
	h.mu.Unlock()
	h.leftFor(session)
}

// awayAndBack has the view leave T1 and show it again before anything more is sent to either page.
func awayAndBack(t *testing.T, h *hub, v *viewer) {
	t.Helper()

	h.lockInput()
	defer h.unlockInput()

	h.addPage("S2", "T2", "https://b.example/", "")
	synctest.Wait()
	h.choose(v, "T1")
	synctest.Wait()
	show(t, t.Context(), h, "S1")
}

func finger(t *testing.T, h *hub, v *viewer, page, kind string, points ...map[string]any) {
	t.Helper()

	h.dispatch(t.Context(), v, inputTarget{page, castDoc(h)}, "Input.dispatchTouchEvent",
		map[string]any{"type": kind, "touchPoints": points})
}

func press(t *testing.T, h *hub, v *viewer, kind string, down int) {
	t.Helper()

	h.dispatch(t.Context(), v, inputTarget{"T1", castDoc(h)}, mouseEvent,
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
		"S1 Input.cancelDragging\nS1 mouseReleased 0 at -1,-1": func(t *testing.T, h *hub, v *viewer) { t.Helper(); press(t, h, v, "mousePressed", 1) },
	}

	leave := map[string]func(t *testing.T, h *hub, v *viewer){
		"another page opens": func(_ *testing.T, h *hub, _ *viewer) { h.addPage("S2", "T2", "https://b.example/", "") },
		"its viewer leaves":  func(_ *testing.T, h *hub, v *viewer) { h.leave(v) },
		"it is watched again before its end": func(t *testing.T, h *hub, v *viewer) {
			t.Helper()
			awayAndBack(t, h, v)
		},
		"it is watched again as a dialog closes": func(_ *testing.T, h *hub, v *viewer) {
			h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
			h.addPage("S2", "T2", "https://b.example/", "")
			synctest.Wait()
			h.choose(v, "T1")
			synctest.Wait()
			h.dialogClosed("S1")
		},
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
		press(t, h, v, "mousePressed", 1)
		_ = f.took()

		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		press(t, h, v, "mouseReleased", 0)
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

	casts(h, "S1")
	show(t, t.Context(), h, "S1")
	finger(t, h, v, "T1", "touchStart", aFinger)
	_ = f.took()

	h.addPage("S2", "T2", "https://b.example/", "")

	if ended := h.endLeft(t.Context()); !ended || len(f.took()) != 0 {
		t.Error("a page still cast was sent an end")
	}

	casts(h, "S2")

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

// A TOUCH BEGUN BACK ON THE PAGE, before what was left there was ended, comes after that end.
func TestANewTouchComesAfterTheOneLeft(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		awayAndBack(t, h, v)
		finger(t, h, v, "T1", "touchStart", aFinger)
		synctest.Wait()

		if got, want := f.took(), []string{"S1 touchCancel", "S1 touchStart"}; !slices.Equal(got, want) || len(h.gestures) != 1 {
			t.Errorf("the page was sent %q with %d gestures going on, want %q and one", got, len(h.gestures), want)
		}
	})
}

// A BUTTON IS LET GO IN EVERY FRAME OF ANOTHER SITE the page has, and in no other page's: only a frame's
// own session tells it.
func TestAButtonLeftIsLetGoInThePagesFrames(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		h.frameAttached("F1", "S1")
		h.frameAttached("F2", "F1")
		h.frameAttached("F3", "S2")
		press(t, h, v, "mousePressed", 1)
		_ = f.took()

		h.addPage("S2", "T2", "https://b.example/", "")
		synctest.Wait()

		got := f.took()
		if len(got) > 0 {
			slices.Sort(got[1:])
		}

		want := []string{"S1 Input.cancelDragging", "F1 mouseReleased 0 at -1,-1", "F2 mouseReleased 0 at -1,-1", "S1 mouseReleased 0 at -1,-1"}
		if !slices.Equal(got, want) {
			t.Errorf("Chrome was sent %q, want %q", got, want)
		}
	})
}

// A PAGE THAT ANSWERS NOTHING IS STILL LET GO, each command written once and waited for by itself.
func TestAButtonLeftOnASilentPageIsLetGoOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		press(t, h, v, "mousePressed", 1)
		_ = f.took()

		f.mu.Lock()
		f.silent = "S1"
		f.mu.Unlock()

		h.addPage("S2", "T2", "https://b.example/", "")
		time.Sleep(time.Millisecond)

		began := time.Now()

		h.lockInput()
		h.unlockInput()

		if waited := time.Since(began); waited > 2*leftEndBound {
			t.Errorf("the input was held for %v, want no more than %v", waited, 2*leftEndBound)
		}

		time.Sleep(3 * leftEndRetry)

		want := []string{"S1 Input.cancelDragging", "S1 mouseReleased 0 at -1,-1"}
		if got := f.took(); !slices.Equal(got, want) {
			t.Errorf("the page was sent %q, want %q", got, want)
		}
	})
}

// A RELEASE NOT WRITTEN after its drag was cancelled is owed still, and written once.
func TestAReleaseNotWrittenAfterItsCancelIsOwed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		press(t, h, v, "mousePressed", 1)
		_ = f.took()

		f.mu.Lock()
		f.unwrite = "mouseReleased"
		f.mu.Unlock()

		h.addPage("S2", "T2", "https://b.example/", "")
		time.Sleep(3 * leftEndRetry)
		synctest.Wait()

		want := []string{"S1 Input.cancelDragging", "S1 mouseReleased 0 at -1,-1"}
		if got := f.took(); !slices.Equal(got, want) {
			t.Errorf("the page was sent %q, want %q", got, want)
		}
	})
}

// AN END OF ITS OWN THAT WAS NOT WRITTEN waits for no other event.
func TestAnOwnEndNotWrittenIsSentAlone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		f.mu.Lock()
		f.unwrite = "touchEnd"
		f.mu.Unlock()

		finger(t, h, v, "T1", "touchEnd")
		synctest.Wait()

		if got := f.took(); !slices.Equal(got, []string{"S1 touchCancel"}) {
			t.Errorf("the page was sent %q, want its touch cancelled", got)
		}
	})
}

// ONE BUTTON'S END DOES NOT CANCEL ANOTHER'S DRAG.
func TestTheRightButtonsEndLeavesADragGoing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)

		right := func(kind string, down int) {
			h.dispatch(t.Context(), v, inputTarget{"T1", castDoc(h)}, mouseEvent,
				map[string]any{"type": kind, "x": 5, "y": 6, "clickCount": 1, "button": "right", "buttons": down})
		}

		press(t, h, v, "mousePressed", 1)
		right("mousePressed", 3)
		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		right("mouseReleased", 1)
		_ = f.took()
		h.dialogClosed("S1")
		synctest.Wait()

		if got := f.took(); !slices.Equal(got, []string{"S1 mouseReleased 0 at -1,-1"}) || len(h.gestures) != 1 {
			t.Errorf("the page was sent %q with %d gestures going on, want the right button's end and the left's drag", got, len(h.gestures))
		}
	})
}

// A CAST THAT STARTS AGAIN ON ITS PAGE has left no page, and its holder's finger stays down.
func TestACastBegunAgainLeavesNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		finger(t, h, v, "T1", "touchStart", aFinger)
		_ = f.took()

		h.mu.Lock()
		h.castLocked("")
		h.castLocked("S1")
		h.mu.Unlock()
		synctest.Wait()

		if got := f.took(); len(got) != 0 || len(h.gestures) != 1 {
			t.Errorf("the page was sent %q with %d gestures going on, want nothing and one", got, len(h.gestures))
		}
	})
}

// AN EVENT OF AN EARLIER VISIT IS NOT SENT, though its page is watched again as it is written.
func TestAnEventOfAnEarlierVisitIsNotSent(t *testing.T) {
	t.Parallel()

	f := &inputCaller{}
	h := newHub(f, quiet())
	h.addPage("S2", "T2", "https://b.example/", "")
	h.addPage("S1", "T1", "https://a.example/", "")

	v, _ := h.join(true)

	cast := func(session string) {
		casts(h, session)
		show(t, t.Context(), h, session)
	}

	cast("S1")

	f.before = func() {
		cast("S2")
		cast("S1")
	}
	finger(t, h, v, "T1", "touchStart", aFinger)

	if got := f.took(); len(got) != 0 || len(h.gestures) != 0 {
		t.Errorf("the page was sent %q with %d gestures going on, want neither", got, len(h.gestures))
	}
}

// EACH FRAME IS TOLD OF A BUTTON'S END ONCE, whichever of them was not told the first time.
func TestAFrameNotToldIsToldAlone(t *testing.T) {
	t.Parallel()

	for _, missed := range []string{"F1", "S1"} {
		t.Run(missed, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := leftHub(t)
				h.frameAttached("F1", "S1")
				press(t, h, v, "mousePressed", 1)
				_ = f.took()

				f.mu.Lock()
				f.unwrite = missed + " map["
				f.mu.Unlock()

				h.addPage("S2", "T2", "https://b.example/", "")
				synctest.Wait()

				first := f.took()

				time.Sleep(3 * leftEndRetry)
				synctest.Wait()

				told := map[string]string{"F1": "S1", "S1": "F1"}[missed]
				if want := []string{"S1 Input.cancelDragging", told + " mouseReleased 0 at -1,-1"}; !slices.Equal(first, want) {
					t.Errorf("Chrome was first sent %q, want %q", first, want)
				}

				if got, want := f.took(), []string{missed + " mouseReleased 0 at -1,-1"}; !slices.Equal(got, want) {
					t.Errorf("and then %q, want %q", got, want)
				}
			})
		})
	}
}

// A FRAME THAT CAME AFTER THE PRESS had no button down.
func TestAFrameThatCameLaterIsNotTold(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)

		// ONE COMES AS THE PAGE HEARS THE PRESS, and one after it.
		f.after = func() { h.frameAttached("F1", "S1") }
		press(t, h, v, "mousePressed", 1)

		f.after = nil
		_ = f.took()

		h.frameAttached("F2", "S1")
		h.addPage("S2", "T2", "https://b.example/", "")
		synctest.Wait()

		if got, want := f.took(), []string{"S1 Input.cancelDragging", "S1 mouseReleased 0 at -1,-1"}; !slices.Equal(got, want) {
			t.Errorf("Chrome was sent %q, want %q", got, want)
		}
	})
}

// A BUTTON PRESSED AGAIN whose first press's end was not written is let go without another event.
func TestAPressAgainWhoseEndWasNotWrittenIsEnded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		press(t, h, v, "mousePressed", 1)
		_ = f.took()

		f.mu.Lock()
		f.unwrite = "mouseReleased"
		f.mu.Unlock()

		press(t, h, v, "mousePressed", 1)
		synctest.Wait()

		if got, want := f.took(), []string{"S1 Input.cancelDragging", "S1 mouseReleased 0 at -1,-1"}; !slices.Equal(got, want) || len(h.gestures) != 0 {
			t.Errorf("the page was sent %q with %d gestures left, want %q and none", got, len(h.gestures), want)
		}
	})
}

// AN EVENT IS OF THE VISIT IT CAME IN, however long it waited for its turn.
func TestAnEventThatWaitedPastItsVisitIsNotSent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		at := inputTarget{"T1", castDoc(h)}
		done := make(chan struct{})

		func() {
			h.lockInput()
			defer h.unlockInput()

			go func() {
				defer close(done)

				h.dispatch(t.Context(), v, at, "Input.dispatchTouchEvent",
					map[string]any{"type": "touchStart", "touchPoints": []map[string]any{aFinger}})
			}()

			synctest.Wait()

			h.addPage("S2", "T2", "https://b.example/", "")
			synctest.Wait()
			h.choose(v, "T1")
			synctest.Wait()
			show(t, t.Context(), h, "S1")
		}()

		<-done

		if got := f.took(); len(got) != 0 || len(h.gestures) != 0 {
			t.Errorf("the page was sent %q with %d gestures going on, want neither", got, len(h.gestures))
		}
	})
}

// A FRAME THAT COMES WHILE A PRESS WAITS to be written may be what it is pressed in, and is told.
func TestAFrameThatComesBeforeThePressIsWrittenIsTold(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		f.before = func() { h.frameAttached("F1", "S1") }
		press(t, h, v, "mousePressed", 1)

		f.before = nil
		_ = f.took()

		h.addPage("S2", "T2", "https://b.example/", "")
		synctest.Wait()

		if got := f.took(); !slices.Contains(got, "F1 mouseReleased 0 at -1,-1") {
			t.Errorf("Chrome was sent %q, want the frame told", got)
		}
	})
}

// A FRAME THAT WENT is told once, and holds up nothing.
func TestAFrameThatWentIsToldOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := leftHub(t)
		h.frameAttached("F1", "S1")
		press(t, h, v, "mousePressed", 1)
		_ = f.took()

		f.mu.Lock()
		f.gone = "F1"
		f.mu.Unlock()

		h.removePage("F1", "")
		h.addPage("S2", "T2", "https://b.example/", "")
		synctest.Wait()
		time.Sleep(3 * leftEndRetry)
		synctest.Wait()

		got := f.took()
		slices.Sort(got)

		want := []string{"F1 mouseReleased 0 at -1,-1", "S1 Input.cancelDragging", "S1 mouseReleased 0 at -1,-1"}
		if !slices.Equal(got, want) || len(h.gestures) != 0 {
			t.Errorf("Chrome was sent %q with %d gestures left, want %q and none", got, len(h.gestures), want)
		}
	})
}

// WHAT CLOSED ITS OWN WINDOW IS OVER AS THE WINDOW GOES (#2747): Chrome may never answer it, and the page
// behind takes input at once. Nothing meant for that window, sent already or still to come, is written to
// the page behind it, and nothing more to the window itself, its button's end among them.
func TestAnInputWhoseWindowWentHoldsNothingBack(t *testing.T) {
	t.Parallel()

	press := map[string]any{"type": "mousePressed", "x": 9.0, "y": 9.0, "button": "left", "clickCount": 1}

	for name, c := range map[string]struct {
		goes   func(h *hub)
		method string
		params map[string]any
		sent   string
	}{
		"its session read as gone": {func(h *hub) { h.sessionDetached("S2") }, mouseEvent, press, "S2 mousePressed 1 at 9,9"},
		"its target known gone":    {func(h *hub) { h.removePage("", "T2") }, mouseEvent, press, "S2 mousePressed 1 at 9,9"},
		"at a tap": {func(h *hub) { h.sessionDetached("S2") }, "Input.dispatchTouchEvent",
			map[string]any{"type": "touchEnd", "touchPoints": []any{}}, "S2 touchEnd"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := leftHub(t)

				h.addPage("S2", "T2", "https://b.example/", "")
				h.frameAttached("F1", "S2")
				synctest.Wait()
				show(t, t.Context(), h, "S2")

				window := inputTarget{"T2", castDoc(h)}

				if c.method != mouseEvent {
					h.dispatch(t.Context(), v, window, c.method, map[string]any{"type": "touchStart", "touchPoints": []any{}})
					f.took()
				}

				f.mu.Lock()
				f.silent = "S2"
				f.mu.Unlock()

				began := time.Now()
				answered := make(chan time.Duration, 1)

				go func() {
					h.dispatch(t.Context(), v, window, c.method, c.params)
					answered <- time.Since(began)
				}()

				synctest.Wait()

				// THE END OF A FRAME IN IT ends no wait of the page's.
				h.sessionDetached("F1")
				synctest.Wait()

				if len(answered) != 0 {
					t.Fatal("a frame's end ended the page's wait")
				}

				time.Sleep(10 * time.Millisecond)
				c.goes(h)

				if took := <-answered; took != 10*time.Millisecond {
					t.Errorf("the input was waited for %v, want until its window went, 10ms on", took)
				}

				mouse := func(at inputTarget, kind string) {
					p := maps.Clone(press)
					p["type"] = kind
					h.dispatch(t.Context(), v, at, mouseEvent, p)
				}

				// READ AS GONE AND NOT YET FORGOTTEN, and what is left on pages asked for meanwhile.
				mouse(window, "mouseReleased")
				h.pokeLeft()
				synctest.Wait()

				h.removePage("S2", "")
				synctest.Wait()
				show(t, t.Context(), h, "S1")

				mouse(window, "mousePressed")
				mouse(window, "mouseReleased")
				mouse(inputTarget{"T1", castDoc(h)}, "mouseMoved")
				time.Sleep(2 * leftEndRetry)
				synctest.Wait()

				if got, want := f.took(), []string{c.sent, "S1 mouseMoved 1 at 9,9"}; !slices.Equal(got, want) {
					t.Errorf("Chrome was sent %q, want %q", got, want)
				}

				// A TAP THE WINDOW WAS SENT is one it had, though it never answered.
				h.mu.Lock()
				defer h.mu.Unlock()

				if v.touches.dropped != 0 {
					t.Errorf("a touch the window was sent is counted as dropped: %+v", v.touches)
				}
			})
		})
	}
}
