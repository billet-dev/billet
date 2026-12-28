package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// toldDialogTo is the dialog waiting to be written to v, or "" for nothing waiting.
func toldDialogTo(t *testing.T, v *viewer) string {
	t.Helper()

	select {
	case msg := <-v.dialog:
		kind, payload, err := readLiveFrame(strings.NewReader(string(msg)), maxEngineFrame)
		if err != nil || kind != kindDialog {
			t.Fatalf("a dialog's frame is %q, %v", kind, err)
		}

		return string(payload)
	default:
		return ""
	}
}

// askedOf is the number of the question of kind v was told, which its answer names.
func askedOf(t *testing.T, v *viewer, kind string) int {
	t.Helper()

	told := toldDialogTo(t, v)

	var msg struct {
		Dialog struct {
			ID   int    `json:"id"`
			Type string `json:"type"`
		} `json:"dialog"`
	}

	if err := json.Unmarshal([]byte(told), &msg); err != nil || msg.Dialog.Type != kind {
		t.Fatalf("the viewer was told %q, %v, want a question of kind %s", told, err, kind)
	}

	return msg.Dialog.ID
}

const noDialog = `{"dialog":null}`

// A PAGE'S DIALOG IS TOLD TO EVERY VIEWER AND ANSWERED BY THE ONE HOLDING INPUT (#2452), and only
// while it is the open dialog of the page being watched.
func TestAPagesDialogIsToldAndAnsweredByTheInputHolderAlone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}

		var asked []string

		h, ctx := startedHub(t, f)
		h.addPage("S1", "T1", "https://a.example/", "")

		watching, _ := h.join(false)
		first, _ := h.join(true)
		holder, _ := h.join(true)

		for _, v := range []*viewer{watching, first, holder} {
			if got := toldDialogTo(t, v); got != noDialog {
				t.Errorf("a viewer that joined was told %q, want no dialog", got)
			}
		}

		open := func(session, kind, text string) {
			h.dialogOpened(session, json.RawMessage(fmt.Sprintf(
				`{"url":"https://a.example/x","message":"m","type":%q,"defaultPrompt":%q,"frameId":"F"}`, kind, text)))
		}
		answer := func(v *viewer, page string, id int, accept bool, text string) {
			t.Helper()

			before := len(f.of("Page.handleJavaScriptDialog"))
			h.answerDialog(ctx, v, mustJSON(map[string]any{"page": page, "id": id, "accept": accept, "text": text}))

			if len(f.of("Page.handleJavaScriptDialog")) > before {
				asked = append(asked, fmt.Sprintf("%s %d %v %s", page, id, accept, text))
			}
		}

		open("S1", "prompt", "before")

		const want = `{"dialog":{"page":"T1","id":1,"type":"prompt","url":"https://a.example/x","message":"m","text":"before"}}`

		for _, v := range []*viewer{watching, holder} {
			if got := toldDialogTo(t, v); got != want {
				t.Errorf("a viewer was told %q, want %q", got, want)
			}
		}

		late, _ := h.join(false)
		if got := toldDialogTo(t, late); got != want {
			t.Errorf("a viewer that joined while it was open was told %q, want %q", got, want)
		}

		// ANOTHER PAGE'S DIALOG CLOSING closes none of this one's.
		h.dialogClosed("S9")

		answer(watching, "T1", 1, true, "a view's")
		answer(first, "T1", 1, true, "a holder replaced")
		answer(holder, "T2", 1, true, "another page's")
		answer(holder, "T1", 2, true, "another dialog's")
		answer(holder, "T1", 1, true, strings.Repeat("a", maxInsertText+1))
		answer(holder, "T1", 1, true, "typed")

		h.dialogClosed("S1")

		if got := toldDialogTo(t, holder); got != noDialog {
			t.Errorf("the holder was told %q once it closed", got)
		}

		answer(holder, "T1", 1, true, "after it closed")

		open("S1", "confirm", "")
		answer(holder, "T1", 1, true, "the last dialog's")
		answer(holder, "T1", 2, false, "")

		if want := []string{"T1 1 true typed", "T1 2 false "}; !slices.Equal(asked, want) {
			t.Errorf("Chrome was answered %q, want %q", asked, want)
		}

		// A PAGE NOT WATCHED keeps its dialog until it is.
		h.addPage("S2", "T2", "https://b.example/", "")
		_ = toldDialogTo(t, holder)
		h.choose(holder, "T2")

		if got := toldDialogTo(t, watching); got != noDialog {
			t.Errorf("watching another page a viewer was told %q", got)
		}

		answer(holder, "T1", 2, true, "")
		h.choose(holder, "T1")

		if got := toldDialogTo(t, watching); !strings.Contains(got, `"id":3`) {
			t.Errorf("watching it again a viewer was told %q, want its dialog under another number", got)
		}

		h.removePage("S1", "")

		if got := toldDialogTo(t, watching); got != noDialog {
			t.Errorf("with its page gone a viewer was told %q", got)
		}

		if len(asked) != 2 {
			t.Errorf("Chrome was answered %q", asked)
		}
	})
}

// A PAGE RUNS BEFORE IT IS LISTED (#2452): the dialog its first script opens is told once it is, and
// one closed or gone with its page before then is not.
func TestADialogOpenedBeforeItsPageIsListedIsTold(t *testing.T) {
	t.Parallel()

	alert := json.RawMessage(`{"type":"alert","message":"first"}`)

	for name, c := range map[string]struct {
		then func(*hub)
		told bool
	}{
		"still open": {func(*hub) {}, true},
		"closed":     {func(h *hub) { h.dialogClosed("S1") }, false},
		"detached":   {func(h *hub) { h.removePage("S1", "") }, false},
	} {
		h := newHub(&fakeCaller{}, quiet())
		h.dialogOpened("S1", alert)
		c.then(h)
		h.addPage("S1", "T1", "https://a.example/", "")

		v, _ := h.join(false)
		if got := toldDialogTo(t, v); strings.Contains(got, "first") != c.told {
			t.Errorf("%s: a viewer was told %q", name, got)
		}

		if len(h.early) != 0 {
			t.Errorf("%s: %d dialogs are kept for pages not listed", name, len(h.early))
		}
	}
}

// AN ANSWER THROUGH THE VIEWER'S OWN CONNECTION, both ways, and one that says neither yes nor no is
// none.
func TestAViewersConnectionCarriesADialogAndItsAnswer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)
		h.addPage("S1", "T1", "https://a.example/", "")

		node, guest := net.Pipe()
		served := make(chan struct{})

		go func() {
			defer close(served)

			serveViewer(ctx, guest, h, true, quiet())
		}()

		told := make(chan string, 16)

		go func() {
			defer close(told)

			for {
				kind, payload, err := readLiveFrame(node, maxEngineFrame)
				if err != nil {
					return
				}

				if kind == kindDialog {
					told <- string(payload)
				}
			}
		}()

		if got := <-told; got != noDialog {
			t.Errorf("the connection was first told %q", got)
		}

		h.dialogOpened("S1", json.RawMessage(`{"type":"confirm","message":"sure?"}`))

		if got := <-told; !strings.Contains(got, `"id":1`) || !strings.Contains(got, "sure?") {
			t.Errorf("the connection was told %q", got)
		}

		for _, body := range []string{`{"page":"T1","id":1}`, `{"page":"T1","id":1,"accept":null}`, `{"page":"T1","id":1,"accept":true}`} {
			if err := writeLiveFrame(node, kindAnswer, []byte(body)); err != nil {
				t.Fatal(err)
			}

			synctest.Wait()

			want := 0
			if strings.Contains(body, "true") {
				want = 1
			}

			if got := len(f.of("Page.handleJavaScriptDialog")); got != want {
				t.Errorf("after %s Chrome was answered %d times, want %d", body, got, want)
			}
		}

		_ = node.Close()
		<-served
	})
}

// THE END OF A PRESS THAT CAME WHILE A DIALOG WAS OPEN reaches its page before the next event does, as
// no click, and never another document.
func TestAPressADialogInterruptedIsEnded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &paramsCaller{}
		h := newHub(f, quiet())

		go h.run(t.Context())

		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, t.Context(), h, "S1")

		mouse := func(kind string) {
			h.dispatch(t.Context(), holder, inputTarget{"T1", castDoc(h)}, "Input.dispatchMouseEvent",
				map[string]any{"type": kind, "clickCount": 1})
		}
		touch := func(kind string) {
			h.dispatch(t.Context(), holder, inputTarget{"T1", castDoc(h)}, "Input.dispatchTouchEvent", map[string]any{"type": kind})
		}
		interrupted := func(before func()) {
			mouse("mousePressed")
			touch("touchStart")
			h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
			mouse("mouseReleased")
			mouse("mouseMoved")
			touch("touchEnd")
			before()
			h.dialogClosed("S1")
		}

		interrupted(func() {})
		mouse("mouseMoved")
		mouse("mouseMoved")

		want := []string{"mousePressed 1", "touchStart <nil>", "mouseReleased 0", "touchCancel <nil>", "mouseMoved 1", "mouseMoved 1"}
		if !slices.Equal(f.sent, want) {
			t.Errorf("the page was sent %q, want %q", f.sent, want)
		}

		f.sent = nil

		interrupted(func() { h.navigated("S1", "F1", "L1", false) })
		show(t, t.Context(), h, "S1")
		mouse("mouseMoved")

		if want := []string{"mousePressed 1", "touchStart <nil>", "mouseMoved 1"}; !slices.Equal(f.sent, want) {
			t.Errorf("after a new document the page was sent %q, want %q", f.sent, want)
		}
	})
}

// ONLY A PRESS ITS PAGE WAS SENT IS ENDED LATER, each button its own, and another tab's input in
// between takes nothing from it: an end a dialog overtook on its way to Chrome among them.
func TestOnlyAPressThePageSawIsEndedLater(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &paramsCaller{}
		h := newHub(f, quiet())

		go h.run(t.Context())

		h.addPage("S1", "T1", "https://a.example/", "")
		h.addPage("S2", "T2", "https://b.example/", "")

		holder, _ := h.join(true)
		watch := func(target, session string) {
			h.choose(holder, target)
			synctest.Wait()
			show(t, t.Context(), h, session)
		}
		mouse := func(target, kind, button string) {
			h.dispatch(t.Context(), holder, inputTarget{target, castDoc(h)}, "Input.dispatchMouseEvent",
				map[string]any{"type": kind, "clickCount": button, "button": button})
		}
		alert := json.RawMessage(`{"type":"alert"}`)

		watch("T1", "S1")
		mouse("T1", "mousePressed", "left")

		// THE DIALOG OPENS AS THE RELEASE WAITS TO BE WRITTEN.
		f.before = func() { h.dialogOpened("S1", alert) }
		mouse("T1", "mouseReleased", "left")

		f.before = nil

		mouse("T1", "mousePressed", "right")
		mouse("T1", "mouseReleased", "right")

		watch("T2", "S2")
		mouse("T2", "mouseMoved", "none")
		h.dialogClosed("S1")
		watch("T1", "S1")
		mouse("T1", "mouseMoved", "none")
		mouse("T1", "mouseMoved", "none")

		want := []string{"mousePressed left", "mouseMoved none", "mouseReleased 0", "mouseMoved none", "mouseMoved none"}
		if !slices.Equal(f.sent, want) {
			t.Errorf("the pages were sent %q, want %q", f.sent, want)
		}

		// TWO BUTTONS, let go in the other order.
		f.sent = nil

		mouse("T1", "mousePressed", "left")
		mouse("T1", "mousePressed", "right")
		mouse("T1", "mouseReleased", "right")
		mouse("T1", "mousePressed", "right")
		h.dialogOpened("S1", alert)

		mouse("T1", "mouseReleased", "right")
		mouse("T1", "mouseReleased", "left")
		// A PRESS MADE UNDER THE DIALOG was never sent, and its release moves no end owed.
		mouse("T1", "mousePressed", "right")
		mouse("T1", "mouseReleased", "right")

		var order []any
		for _, g := range h.gestures {
			order = append(order, g.button)
		}

		if !slices.Equal(order, []any{"right", "left"}) {
			t.Errorf("the ends are owed in the order %v, want as they came", order)
		}

		h.dialogClosed("S1")
		mouse("T1", "mouseMoved", "none")

		want = []string{"mousePressed left", "mousePressed right", "mouseReleased right", "mousePressed right",
			"mouseReleased 0", "mouseReleased 0", "mouseMoved none"}
		if !slices.Equal(f.sent, want) || len(h.gestures) != 0 {
			t.Errorf("the page was sent %q with %d gestures left, want %q and none", f.sent, len(h.gestures), want)
		}

		// ONE WHO LOSES INPUT WITH A BUTTON DOWN, and never may let it go, leaves it down for nobody.
		f.sent = nil

		mouse("T1", "mousePressed", "left")

		holder, _ = h.join(true)
		mouse("T1", "mouseMoved", "none")
		mouse("T1", "mouseMoved", "none")

		if want := []string{"mousePressed left", "mouseReleased 0", "mouseMoved none", "mouseMoved none"}; !slices.Equal(f.sent, want) {
			t.Errorf("after input was taken over the page was sent %q, want %q", f.sent, want)
		}

		mouse("T1", "mousePressed", "left")
		h.removePage("S1", "")
		watch("T2", "S2")
		mouse("T2", "mouseMoved", "none")

		if len(h.gestures) != 0 {
			t.Errorf("%d gestures are kept for a page gone", len(h.gestures))
		}
	})
}

// EACH PRESS IS ENDED ONCE, by its own viewer or, once that one lost input, before the next one's
// first event: never by the next one's own release, with a dialog in the way or not, and the last end
// says no button is down.
func TestAPressIsEndedOnceAcrossATakeover(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		dialog bool
		// own is what the first holder lets go under the dialog.
		own  bool
		want []string
	}{
		"no dialog":              {false, false, []string{"mouseReleased left 2 0", "mouseReleased right 0 0"}},
		"under a dialog":         {true, false, []string{"mouseReleased left 2 0", "mouseReleased right 0 0"}},
		"one let go before then": {true, true, []string{"mouseReleased left 2 0", "mouseReleased right 0 0"}},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := &paramsCaller{}
			h := newHub(f, quiet())

			go h.run(t.Context())

			h.addPage("S1", "T1", "https://a.example/", "")

			first, _ := h.join(true)
			synctest.Wait()
			show(t, t.Context(), h, "S1")

			mouse := func(v *viewer, kind, button string, down int) {
				h.dispatch(t.Context(), v, inputTarget{"T1", castDoc(h)}, "Input.dispatchMouseEvent",
					map[string]any{"type": kind, "clickCount": 1, "button": button, "buttons": down})
			}

			mouse(first, "mousePressed", "left", 1)
			mouse(first, "mousePressed", "right", 3)

			if c.dialog {
				h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
			}

			if c.own {
				mouse(first, "mouseReleased", "left", 2)
			}

			next, _ := h.join(true)
			mouse(next, "mouseReleased", "left", 0)
			h.dialogClosed("S1")
			mouse(next, "mouseReleased", "left", 0)
			mouse(next, "mouseMoved", "none", 0)
			mouse(next, "mouseReleased", "right", 0)

			if !slices.Equal(f.ended, c.want) || len(h.gestures) != 0 {
				t.Errorf("%s: the page was sent the ends %q with %d gestures left, want %q and none", name, f.ended, len(h.gestures), c.want)
			}
		})
	}
}

// A BUTTON PRESSED UNDER A DIALOG is one the page never saw, so no release says it is still down,
// whether the release came under the dialog too or after it.
func TestAReleaseNamesOnlyButtonsThePageSawPressed(t *testing.T) {
	t.Parallel()

	for name, under := range map[string]bool{"let go under the dialog": true, "let go after it": false} {
		synctest.Test(t, func(t *testing.T) {
			f := &paramsCaller{}
			h := newHub(f, quiet())

			go h.run(t.Context())

			h.addPage("S1", "T1", "https://a.example/", "")

			holder, _ := h.join(true)
			synctest.Wait()
			show(t, t.Context(), h, "S1")

			mouse := func(kind, button string, down int) {
				h.dispatch(t.Context(), holder, inputTarget{"T1", castDoc(h)}, "Input.dispatchMouseEvent",
					map[string]any{"type": kind, "clickCount": 1, "button": button, "buttons": down})
			}

			mouse("mousePressed", "left", 1)
			mouse("mousePressed", "middle", 5)
			h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
			mouse("mousePressed", "right", 7)

			if under {
				mouse("mouseReleased", "left", 6)
			}

			h.dialogClosed("S1")

			if !under {
				mouse("mouseReleased", "left", 6)
			}

			mouse("mouseReleased", "right", 4)
			mouse("mouseReleased", "middle", 0)

			count := map[bool]int{true: 0, false: 1}[under]
			if want := []string{fmt.Sprintf("mouseReleased left 4 %d", count), "mouseReleased middle 0 1"}; !slices.Equal(f.ended, want) {
				t.Errorf("%s: the page was sent the ends %q, want %q", name, f.ended, want)
			}
		})
	}
}

// EVERY MOUSE EVENT NAMES THE BUTTONS THE PAGE SAW PRESSED, not those its viewer holds, and a button
// pressed twice is let go in between, whichever of two was pressed first. A second finger is no second touch.
func TestEveryMouseEventNamesOnlyButtonsThePageSawPressed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &paramsCaller{}
		h := newHub(f, quiet())

		go h.run(t.Context())

		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, t.Context(), h, "S1")

		send := func(method, kind string, button any, down int) {
			h.dispatch(t.Context(), holder, inputTarget{"T1", castDoc(h)}, method,
				map[string]any{"type": kind, "clickCount": 1, "button": button, "buttons": down})
		}

		send(mouseEvent, "mousePressed", "left", 1)
		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		send(mouseEvent, "mousePressed", "right", 3)
		h.dialogClosed("S1")
		send(mouseEvent, "mouseMoved", "left", 3)
		send(mouseEvent, "mouseWheel", "none", 3)
		send(mouseEvent, "mousePressed", "middle", 7)
		send(mouseEvent, "mousePressed", "left", 7)
		send(mouseEvent, "mousePressed", "left", 7)
		send(mouseEvent, "mouseReleased", "left", 6)
		send(mouseEvent, "mouseReleased", "middle", 2)

		want := []string{"mousePressed left 1", "mouseMoved left 1", "mouseWheel none 1", "mousePressed middle 5",
			"mouseReleased left 4", "mousePressed left 5", "mouseReleased left 4", "mousePressed left 5",
			"mouseReleased left 4", "mouseReleased middle 0"}
		if !slices.Equal(f.masks, want) || len(h.gestures) != 0 {
			t.Errorf("the page was sent %q with %d gestures left, want %q and none", f.masks, len(h.gestures), want)
		}

		f.sent = nil

		for _, kind := range []string{"touchStart", "touchStart", "touchEnd"} {
			send("Input.dispatchTouchEvent", kind, nil, 0)
		}

		if want := []string{"touchStart 1", "touchStart 1", "touchEnd 1"}; !slices.Equal(f.sent, want) {
			t.Errorf("two fingers were sent as %q, want %q", f.sent, want)
		}
	})
}

// NOTHING OVERTAKES AN END THAT COULD NOT BE SENT: neither a later end nor the event it came before,
// whose own end is then owed in its turn.
func TestNothingOvertakesAnEndNotSent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &paramsCaller{}
		h := newHub(f, quiet())

		// CAST BY HAND, so nothing but the events below asks for an end.
		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)

		h.mu.Lock()
		h.castLocked("S1")
		h.mu.Unlock()
		show(t, t.Context(), h, "S1")

		mouse := func(kind, button string) {
			h.dispatch(t.Context(), holder, inputTarget{"T1", castDoc(h)}, mouseEvent,
				map[string]any{"type": kind, "clickCount": 1, "button": button, "buttons": 0})
		}

		for _, button := range []string{"left", "right", "middle"} {
			mouse("mousePressed", button)
		}

		alert := json.RawMessage(`{"type":"alert"}`)

		h.dialogOpened("S1", alert)
		mouse("mouseReleased", "left")
		mouse("mouseReleased", "right")
		h.dialogClosed("S1")

		f.masks = nil

		// A DIALOG OPENS as the first end waits to be written, and is gone before the second would be.
		waits := 0
		f.before = func() {
			waits++

			if waits == 1 {
				h.dialogOpened("S1", alert)
			} else {
				h.dialogClosed("S1")
			}
		}

		mouse("mouseReleased", "middle")

		if len(f.masks) != 0 || waits != 1 {
			t.Errorf("past an end not sent the page was sent %q in %d writes", f.masks, waits)
		}

		f.before = nil

		h.dialogClosed("S1")
		mouse("mouseMoved", "none")

		want := []string{"mouseReleased left 6", "mouseReleased right 4", "mouseReleased middle 0", "mouseMoved none 0"}
		if !slices.Equal(f.masks, want) || len(h.gestures) != 0 {
			t.Errorf("the page was sent %q with %d gestures left, want %q and none", f.masks, len(h.gestures), want)
		}
	})
}

// A BEGINNING THE PAGE NEVER HAD ENDS THE ONE THAT GOES ON BEFORE IT, and neither its own end nor one Chrome refused
// is taken for a tap (#2504): each gesture left is let go of once, in the order they ended.
func TestABeginningThePageNeverHadEndsTheOneBeforeIt(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &paramsCaller{}
		h := newHub(f, quiet())

		// CAST BY HAND, so nothing but the events below asks for an end.
		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)

		h.mu.Lock()
		h.castLocked("S1")
		h.mu.Unlock()
		show(t, t.Context(), h, "S1")

		const touchEvent = "Input.dispatchTouchEvent"

		send := func(method, kind string, button any) {
			h.dispatch(t.Context(), holder, inputTarget{"T1", castDoc(h)}, method,
				map[string]any{"type": kind, "clickCount": 1, "button": button, "buttons": 0})
		}
		refusing := func(on bool) {
			f.failing(map[string]error{})

			if on {
				f.failing(map[string]error{touchEvent: fmt.Errorf("CDP: %w", errCDPRefused)})
			}
		}
		sent := func(what string, want ...string) {
			t.Helper()

			if !slices.Equal(f.masks, want) || len(h.gestures) != 0 {
				t.Errorf("%s: the page was sent %q with %d gestures left, want %q and none", what, f.masks, len(h.gestures), want)
			}

			f.masks = nil
		}

		send(mouseEvent, "mousePressed", "left")
		send(mouseEvent, "mousePressed", "right")
		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		send(mouseEvent, "mouseReleased", "right")
		send(mouseEvent, "mousePressed", "left")
		h.dialogClosed("S1")
		send(mouseEvent, "mouseMoved", "none")
		sent("a press under a dialog", "mousePressed left 1", "mousePressed right 3", "mouseReleased right 1",
			"mouseReleased left 0", "mouseMoved none 0")

		send(touchEvent, "touchStart", nil)
		refusing(true)
		send(touchEvent, "touchStart", nil)
		refusing(false)
		send(touchEvent, "touchEnd", nil)
		sent("a touch Chrome refused", "touchStart <nil> 0", "touchCancel <nil> 0")

		send(touchEvent, "touchStart", nil)
		refusing(true)
		send(touchEvent, "touchEnd", nil)
		refusing(false)
		send(mouseEvent, "mouseMoved", "none")
		sent("an end Chrome refused", "touchStart <nil> 0", "touchCancel <nil> 0", "mouseMoved none 0")

		// ONE CHROME GOES ON REFUSING holds back nothing after it: its cancellation is tried once.
		send(touchEvent, "touchStart", nil)
		refusing(true)
		send(touchEvent, "touchEnd", nil)

		before := len(f.of(touchEvent))

		send(mouseEvent, "mouseMoved", "none")
		send(mouseEvent, "mouseMoved", "none")
		sent("a cancellation Chrome refused", "touchStart <nil> 0", "mouseMoved none 0", "mouseMoved none 0")

		if tried := len(f.of(touchEvent)) - before; tried != 1 {
			t.Errorf("a refused cancellation was tried %d times, want once", tried)
		}

		// A PRESS CHROME REFUSED is none the page failed to hear.
		var noted, left int

		h.notePress(inputTarget{"T1", castDoc(h)}, func(p *presses) { noted = len(p.sent) })
		time.Sleep(time.Millisecond)
		send(touchEvent, "touchStart", nil)
		h.notePress(inputTarget{"T1", castDoc(h)}, func(p *presses) { left = len(p.sent) - noted })

		if left != 0 {
			t.Errorf("a refused press is waited for as %d the page has yet to hear", left)
		}
	})
}

// paramsCaller keeps each input event's type and count, in order.
type paramsCaller struct {
	fakeCaller

	sent []string
	// ended is each end sent, with its button, the buttons it says are down, and its count, and masks
	// the type and those buttons of every event.
	ended, masks []string
	// before runs once a command waits to be written.
	before func()
}

func (f *paramsCaller) CallIf(ctx context.Context, w *commit, session, method string, params, result any) error {
	if f.before != nil {
		f.before()
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if err := f.fakeCaller.CallIf(ctx, w, session, method, params, result); err != nil {
		return err
	}

	if p, ok := params.(map[string]any); ok && strings.HasPrefix(method, "Input.") {
		f.sent = append(f.sent, fmt.Sprintf("%v %v", p["type"], p["clickCount"]))
		f.masks = append(f.masks, fmt.Sprintf("%v %v %v", p["type"], p["button"], p["buttons"]))

		if ends(p) {
			f.ended = append(f.ended, fmt.Sprintf("%v %v %v %v", p["type"], p["button"], p["buttons"], p["clickCount"]))
		}
	}

	return nil
}

// heldCaller answers no input event until its context ends, as Chrome answers none that opened a
// dialog until the dialog closes.
type heldCaller struct{ fakeCaller }

func (f *heldCaller) CallIf(ctx context.Context, w *commit, session, method string, params, result any) error {
	if err := f.fakeCaller.CallIf(ctx, w, session, method, params, result); err != nil {
		return err
	}

	if strings.HasPrefix(method, "Input.") {
		<-ctx.Done()

		return ctx.Err()
	}

	return nil
}

// THE CLICK THAT OPENS A DIALOG DOES NOT HOLD ITS ANSWER BACK (#2452): Chrome answers that click only
// once the dialog closes, and the answer waits for no bound of it. With the dialog open the page is
// sent nothing else.
func TestTheClickThatOpensADialogDoesNotHoldItsAnswer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &heldCaller{}
		h := newHub(f, quiet())

		go h.run(t.Context())

		h.addPage("S1", "T1", "https://a.example/", "")
		h.addPage("S2", "T2", "https://b.example/", "")

		holder, _ := h.join(true)
		h.choose(holder, "T1")
		synctest.Wait()
		show(t, t.Context(), h, "S1")

		began := time.Now()
		click := func() {
			h.dispatch(t.Context(), holder, inputTarget{"T1", castDoc(h)}, "Input.dispatchMouseEvent", map[string]any{})
		}

		go click()
		synctest.Wait()

		// ANOTHER PAGE'S DIALOG ends no wait of this one's.
		h.dialogOpened("S2", json.RawMessage(`{"type":"alert"}`))
		synctest.Wait()

		h.lockInput()

		if time.Since(began) != inputCallBound {
			t.Errorf("another page's dialog freed the input lock after %v", time.Since(began))
		}

		h.unlockInput()

		began = time.Now()

		go click()
		synctest.Wait()
		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		h.answerDialog(t.Context(), holder, []byte(`{"page":"T1","id":2,"accept":true,"text":""}`))

		if waited := time.Since(began); waited != 0 || len(f.of("Page.handleJavaScriptDialog")) != 1 {
			t.Errorf("Chrome was answered %d times after %v, want once and at once",
				len(f.of("Page.handleJavaScriptDialog")), waited)
		}

		click()

		if n := len(f.of("Input.dispatchMouseEvent")); n != 2 {
			t.Errorf("the page was sent %d clicks, want the two before its dialog", n)
		}
	})
}

// WHAT A PAGE PUTS IN A DIALOG IS BOUNDED, and a kind Chrome does not name is no dialog.
func TestADialogsWordsAreBounded(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, quiet())
	h.addPage("S1", "T1", "https://a.example/", "")
	v, _ := h.join(false)
	_ = toldDialogTo(t, v)

	h.dialogOpened("S1", json.RawMessage(`{"type":"window","message":"m"}`))

	if got := toldDialogTo(t, v); got != "" {
		t.Errorf("a viewer was told %q", got)
	}

	// A CONTROL CHARACTER IS SIX BYTES OF JSON, the most one becomes.
	long := strings.Repeat("\x01", 1<<20)
	h.dialogOpened("S1", mustJSON(map[string]string{"type": "prompt", "url": long, "message": long, "defaultPrompt": long}))

	if got := toldDialogTo(t, v); got == "" || len(got) > 64<<10 {
		t.Errorf("a dialog is told in %d bytes, want at most the %d a viewer reads", len(got), 64<<10)
	}

	// A SUGGESTION IS SHOWN WHOLE OR NOT AT ALL.
	for n, want := range map[int]int{maxPageText: maxPageText, maxPageText + 1: 0} {
		h.dialogOpened("S1", mustJSON(map[string]string{"type": "prompt", "defaultPrompt": strings.Repeat("a", n)}))

		var told struct {
			Dialog struct {
				Text string `json:"text"`
			} `json:"dialog"`
		}

		if err := json.Unmarshal([]byte(toldDialogTo(t, v)), &told); err != nil || len(told.Dialog.Text) != want {
			t.Errorf("a suggestion of %d bytes is told in %d, want %d: %v", n, len(told.Dialog.Text), want, err)
		}
	}
}
