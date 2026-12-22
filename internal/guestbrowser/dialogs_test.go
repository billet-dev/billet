package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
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

		if got := toldDialogTo(t, watching); !strings.Contains(got, `"id":2`) {
			t.Errorf("watching it again a viewer was told %q, want its dialog", got)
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

// heldCaller answers no input event until its context ends, as Chrome answers none that opened a
// dialog until the dialog closes.
type heldCaller struct{ fakeCaller }

func (f *heldCaller) CallIf(ctx context.Context, still func() bool, session, method string, params, result any) error {
	if err := f.fakeCaller.CallIf(ctx, still, session, method, params, result); err != nil {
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
	h.dialogOpened("S9", json.RawMessage(`{"type":"alert","message":"m"}`))

	if got := toldDialogTo(t, v); got != "" {
		t.Errorf("a viewer was told %q", got)
	}

	// A CONTROL CHARACTER IS SIX BYTES OF JSON, the most one becomes.
	long := strings.Repeat("\x01", 1<<20)
	h.dialogOpened("S1", mustJSON(map[string]string{"type": "prompt", "url": long, "message": long, "defaultPrompt": long}))

	if got := toldDialogTo(t, v); got == "" || len(got) > 64<<10 {
		t.Errorf("a dialog is told in %d bytes, want at most the %d a viewer reads", len(got), 64<<10)
	}
}
