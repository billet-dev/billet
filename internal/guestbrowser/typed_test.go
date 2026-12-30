package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	hiding = `{"tag":"input","type":"password"}`
	plain  = `{"tag":"input","type":"text"}`
)

// typing is a viewer who types on T1, whose page has focused what focus says.
type typing struct {
	h *hub
	f *fakeCaller
	v *viewer

	mu     sync.Mutex
	focus  string
	worlds int
	// moves is called as a key or a text is written.
	moves func()
	// taken is whether each text typed for a field that hides it found one, in its one step.
	taken []bool
}

func newTyping(t *testing.T) *typing {
	t.Helper()

	return newTypingThrough(t, func(f *fakeCaller) cdpCaller { return f })
}

// newTypingThrough is newTyping whose engine reaches its fake through what through makes of it.
func newTypingThrough(t *testing.T, through func(*fakeCaller) cdpCaller) *typing {
	t.Helper()

	y := &typing{f: &fakeCaller{}, focus: hiding}

	y.f.answer("Page.getFrameTree", func(string) string { return `{"frameTree":{"frame":{"id":"F1"}}}` })
	y.f.answer("Page.createIsolatedWorld", func(string) string {
		y.mu.Lock()
		defer y.mu.Unlock()

		y.worlds++

		return fmt.Sprintf(`{"executionContextId":%d}`, 40+y.worlds)
	})
	y.f.answer("Runtime.evaluate", func(string) string {
		y.mu.Lock()
		defer y.mu.Unlock()

		return string(mustMarshal(t, map[string]any{"result": map[string]any{"value": y.focus}}))
	})
	y.f.answer("Runtime.callFunctionOn", func(string) string {
		y.mu.Lock()
		defer y.mu.Unlock()

		y.taken = append(y.taken, y.focus == hiding)

		return fmt.Sprintf(`{"result":{"value":%t}}`, y.focus == hiding)
	})
	y.f.during = func(method string) {
		if y.moves != nil && (method == "Input.dispatchKeyEvent" || method == "Input.insertText") {
			y.moves()
		}
	}

	y.h = newHub(through(y.f), quiet())
	y.h.addPage("S1", "T1", "", "")
	casts(y.h, "S1")

	y.v, _ = y.h.join(true)
	show(t, t.Context(), y.h, "S1")

	return y
}

func (y *typing) focuses(on string) {
	y.mu.Lock()
	defer y.mu.Unlock()

	y.focus = on
}

// text types s, and key is one half of an Enter typed for a field that hides it. Each is numbered n, 0 not
// being said.
func (y *typing) text(t *testing.T, ctx context.Context, s string, n int, hidden bool) {
	t.Helper()
	y.act(t, ctx, kindText, map[string]any{"text": s}, n, hidden)
}

func (y *typing) key(t *testing.T, kind string, n int) {
	t.Helper()
	y.act(t, t.Context(), kindKey, map[string]any{"type": kind, "key": "Enter", "code": "Enter", "key_code": 13}, n, true)
}

func (y *typing) act(t *testing.T, ctx context.Context, kind byte, p map[string]any, n int, hidden bool) {
	t.Helper()

	p["page"], p["doc"] = "T1", castDoc(y.h)
	if n != 0 {
		p["n"] = n
	}

	if hidden {
		p["hidden"] = true
	}

	y.h.does(ctx, y.v, kind, mustMarshal(t, p))
}

// wrote is each text and half of a key Chrome was given.
func (y *typing) wrote() []string {
	y.f.mu.Lock()
	defer y.f.mu.Unlock()

	var out []string

	one := 0

	for _, c := range y.f.calls {
		p, ok := c.params.(map[string]any)
		if !ok {
			continue
		}

		switch c.method {
		case "Input.insertText":
			out = append(out, fmt.Sprint(p["text"]))
		case "Runtime.callFunctionOn":
			args, ok := p["arguments"].([]map[string]any)
			one++

			if ok && one <= len(y.taken) && y.taken[one-1] {
				out = append(out, fmt.Sprint(args[0]["value"]))
			}
		case "Input.dispatchKeyEvent":
			out = append(out, fmt.Sprint(p["type"]))
		}
	}

	return out
}

// told is how far the viewer is told the engine was, by the reading made now.
func (y *typing) told(t *testing.T) [2]uint64 {
	t.Helper()

	y.h.pollFocus(t.Context())

	payload := y.h.focusFrame(y.v)

	var said struct {
		Keys    *uint64 `json:"keys"`
		Refused uint64  `json:"refused"`
	}
	if err := json.Unmarshal(payload, &said); err != nil || said.Keys == nil {
		t.Fatalf("a report says no count: %s, %v", payload, err)
	}

	return [2]uint64{*said.Keys, said.Refused}
}

func (h *hub) focusFrame(v *viewer) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.focusFrameLocked(v)[5:]
}

// choices are how a person says where they type, each numbered n.
var choices = map[string]func(t *testing.T, y *typing, n int){
	"a press": func(t *testing.T, y *typing, n int) {
		t.Helper()
		y.act(t, t.Context(), kindPointer, map[string]any{"type": "down", "x": 1, "y": 1, "button": "left", "buttons": 1, "clicks": 1}, n, false)
	},
	"a tap": func(t *testing.T, y *typing, n int) {
		t.Helper()
		y.act(t, t.Context(), kindTouch, map[string]any{"type": "start", "points": []any{map[string]any{"x": 1, "y": 1, "id": 0}}}, 0, false)
		y.act(t, t.Context(), kindTouch, map[string]any{"type": "end", "points": []any{}}, n, false)
	},
	"a Tab": func(t *testing.T, y *typing, n int) {
		t.Helper()
		y.act(t, t.Context(), kindKey, map[string]any{"type": "down", "key": "Tab", "code": "Tab", "key_code": 9}, n, false)
	},
}

// does acts on one frame of v's, as readViewer does.
func (h *hub) does(ctx context.Context, v *viewer, kind byte, payload []byte) {
	if target, method, params, ok := inputEvent(kind, payload); ok {
		h.dispatchTyped(ctx, v, target, method, params, typedOf(kind, payload))
	}
}

// dispatch is dispatchTyped of one that says nothing of itself.
func (h *hub) dispatch(ctx context.Context, v *viewer, ev inputTarget, method string, params any) {
	h.dispatchTyped(ctx, v, ev, method, params, typedKey{})
}

// A RELEASE HAS ITS OWN NUMBER, and lets a person type again only if nothing was lost since its press.
func TestAReleaseIsNoChoiceOfWhatWasLostSinceItsPress(t *testing.T) {
	t.Parallel()

	y := newTyping(t)
	button := func(kind string, buttons, n int) {
		y.act(t, t.Context(), kindPointer, map[string]any{"type": kind, "x": 1, "y": 1, "button": "left", "buttons": buttons, "clicks": 1}, n, false)
	}
	is := func(what string, want Typed) {
		t.Helper()
		y.h.pollFocus(t.Context())
		y.h.mu.Lock()
		defer y.h.mu.Unlock()

		if got := y.h.focus.Typed; got != want {
			t.Errorf("%s: told %+v, want %+v", what, got, want)
		}
	}

	y.focuses(plain)
	y.text(t, t.Context(), "a", 1, true)
	button("down", 1, 2)
	is("a press", Typed{Keys: 2, Refused: 1, Chosen: 2})
	button("up", 0, 3)
	is("its release", Typed{Keys: 3, Refused: 1, Chosen: 3})
	button("down", 1, 4)
	y.text(t, t.Context(), "b", 5, true)
	button("up", 0, 6)
	y.text(t, t.Context(), "c", 7, false)
	is("a letter lost while the button was down", Typed{Keys: 7, Refused: 7, Chosen: 4})
	button("down", 1, 8)
	y.text(t, t.Context(), "d", 9, false)
	is("the next press", Typed{Keys: 9, Refused: 7, Chosen: 8})
}

// THE LAST CHOICE THAT REACHED THE PAGE and the last Enter pressed in a field that hides what is typed are told, each
// by its number, whatever the viewer took the field for.
func TestAChoiceAndAnEnterAreToldByWhereTheyWent(t *testing.T) {
	t.Parallel()

	is := func(t *testing.T, y *typing, what string, chosen, entered uint64) {
		t.Helper()
		y.h.pollFocus(t.Context())
		y.h.mu.Lock()
		defer y.h.mu.Unlock()

		if got := y.h.focus.Typed; got.Chosen != chosen || got.Entered != entered {
			t.Errorf("%s: told %+v, want %d chosen and %d entered", what, got, chosen, entered)
		}
	}
	enter := func(t *testing.T, y *typing, n, modifiers int, hidden bool) {
		t.Helper()
		y.act(t, t.Context(), kindKey, map[string]any{"type": "down", "key": "Enter", "code": "Enter", "key_code": 13, "modifiers": modifiers}, n, hidden)
	}

	for name, choose := range choices {
		y := newTyping(t)
		choose(t, y, 1)
		is(t, y, name, 1, 0)
		y.text(t, t.Context(), "a", 2, true)
		is(t, y, "a letter", 1, 0)
		enter(t, y, 3, 0, true)
		is(t, y, "Enter", 1, 3)
		enter(t, y, 4, 0, false)
		is(t, y, "Enter by one who did not know of the field", 1, 4)
		enter(t, y, 5, 2, true)
		is(t, y, "Enter with another key held", 1, 4)
		y.focuses(plain)
		enter(t, y, 6, 0, false)
		is(t, y, "Enter in another field", 1, 4)
		enter(t, y, 7, 0, true)
		is(t, y, "an Enter lost", 1, 4)

		// ONE THAT NEVER REACHED THE PAGE chose nothing.
		stale := mustMarshal(t, map[string]any{"page": "T1", "doc": 99, "type": "down", "key": "Tab", "code": "Tab", "key_code": 9, "n": 8})
		y.h.does(t.Context(), y.v, kindKey, stale)
		is(t, y, "a Tab for another document", 1, 4)
		choose(t, y, 9)
		is(t, y, name+" again", 9, 4)

		next, _ := y.h.join(true)
		y.v = next
		is(t, y, "the next holder", 0, 0)
	}
}

// AN ENTER IN A FIELD THAT SHOWS WHAT IS TYPED is pressed though its page does not say what has the focus.
func TestAnEnterIsPressedInAPageThatDoesNotAnswer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		y := newTypingThrough(t, func(f *fakeCaller) cdpCaller { return &waitingCaller{fakeCaller: f} })
		began := time.Now()
		y.act(t, t.Context(), kindKey, map[string]any{"type": "down", "key": "Enter", "code": "Enter", "key_code": 13}, 1, false)

		if took := time.Since(began); took != lookBound {
			t.Errorf("it took %v, want %v", took, lookBound)
		}

		if got := y.wrote(); len(got) != 1 {
			t.Errorf("Chrome was given %q, want the Enter", got)
		}
	})
}

// ONCE ONE IS LOST, SO IS ALL THAT IS TYPED AFTER IT, until its person chooses a place to type.
func TestWhatFollowsALostKeyIsLostWithIt(t *testing.T) {
	t.Parallel()

	for name, choose := range choices {
		y := newTyping(t)
		y.told(t)
		latestOf(y.v.focus)

		y.text(t, t.Context(), "a", 1, true)

		if got := latestOf(y.v.focus); got != "" {
			t.Errorf("a key written had the viewer told %q at once", got)
		}

		y.focuses(plain)
		y.text(t, t.Context(), "b", 2, true)

		if got := latestOf(y.v.focus); !strings.Contains(got, `"refused":2`) {
			t.Errorf("the viewer whose key was refused was told %q", got)
		}

		y.key(t, "down", 3)
		y.key(t, "up", 3)

		if got := y.told(t); got != [2]uint64{3, 3} {
			t.Errorf("told %v, want 3 done with and the third lost last", got)
		}

		// WHAT IS NOT SAID TO BE HIDDEN IS LOST WITH IT: its person thinks they are in the field still. One from
		// a viewer that numbers nothing goes where the focus is.
		y.text(t, t.Context(), "c", 4, false)
		y.text(t, t.Context(), "d", 0, false)

		// ITS FIELD THERE AGAIN takes nothing more of one that had a hole in it.
		y.focuses(hiding)
		y.text(t, t.Context(), "e", 5, true)

		if got := y.told(t); got != [2]uint64{5, 5} {
			t.Errorf("told %v, want all of it lost", got)
		}

		choose(t, y, 6)
		y.text(t, t.Context(), "g", 7, true)
		y.text(t, t.Context(), "h", 8, false)

		if got := y.told(t); got != [2]uint64{8, 5} {
			t.Errorf("%s: told %v, want nothing lost since", name, got)
		}

		if got, want := texts(y.wrote()), []string{"a", "d", "g", "h"}; !slices.Equal(got, want) {
			t.Errorf("%s: Chrome was given %q, want %q", name, got, want)
		}
	}
}

// ONLY WHAT REACHED THE PAGE CHOOSES, and a Tab that is a shortcut does not.
func TestAChoiceThePageNeverHadIsNone(t *testing.T) {
	t.Parallel()

	for name, p := range map[string]map[string]any{
		"a press on another document": {"doc": 99, "type": "down", "x": 1, "y": 1, "button": "left", "buttons": 1, "clicks": 1},
		"a Tab with Control":          {"type": "down", "key": "Tab", "code": "Tab", "key_code": 9, "modifiers": 2},
		"an Enter":                    {"type": "down", "key": "Enter", "code": "Enter", "key_code": 13},
	} {
		y := newTyping(t)
		y.focuses(plain)
		y.text(t, t.Context(), "a", 1, true)
		y.focuses(hiding)

		kind := kindKey
		if p["button"] != nil {
			kind = kindPointer
		}

		if p["doc"] == nil {
			p["doc"] = castDoc(y.h)
		}

		p["page"], p["n"] = "T1", 2
		y.h.does(t.Context(), y.v, kind, mustMarshal(t, p))
		y.text(t, t.Context(), "b", 3, true)

		if got := y.told(t); got != [2]uint64{3, 3} || len(texts(y.wrote())) != 0 {
			t.Errorf("%s: told %v, Chrome was given %q, want all of it lost", name, got, y.wrote())
		}
	}

	// A TAB THE OTHER WAY is one.
	y := newTyping(t)
	y.focuses(plain)
	y.text(t, t.Context(), "a", 1, true)
	y.act(t, t.Context(), kindKey, map[string]any{"type": "down", "key": "Tab", "code": "Tab", "key_code": 9, "modifiers": 8}, 2, false)
	y.text(t, t.Context(), "b", 3, false)

	if got := y.told(t); got != [2]uint64{3, 1} {
		t.Errorf("after Shift and Tab told %v, want only the first lost", got)
	}
}

// AN ORDINARY LETTER NOT WRITTEN loses nothing after it.
func TestAnOrdinaryKeyNotWrittenLosesNothingAfterIt(t *testing.T) {
	t.Parallel()

	y := newTyping(t)
	y.h.does(t.Context(), y.v, kindText, mustMarshal(t, map[string]any{"page": "T1", "doc": 99, "text": "x", "n": 1}))
	y.text(t, t.Context(), "a", 2, false)
	y.text(t, t.Context(), "b", 3, true)

	if got := y.told(t); got != [2]uint64{3, 0} || !slices.Equal(texts(y.wrote()), []string{"a", "b"}) {
		t.Errorf("told %v, Chrome was given %q", got, y.wrote())
	}
}

// texts is what of wrote is no half of a key.
func texts(wrote []string) []string {
	return slices.DeleteFunc(slices.Clone(wrote), func(s string) bool { return len(s) > 1 })
}

// WHAT IS TYPED IS AN ARGUMENT of a function that holds none of it, and a person's own act.
func TestWhatIsWrittenInOneStepIsNoScript(t *testing.T) {
	t.Parallel()

	y := newTyping(t)
	y.text(t, t.Context(), "s3cret'", 1, true)

	y.f.mu.Lock()
	defer y.f.mu.Unlock()

	for _, c := range y.f.calls {
		switch p, _ := c.params.(map[string]any); c.method { //nolint:errcheck // nil has no members
		case "Runtime.callFunctionOn":
			if strings.Contains(fmt.Sprint(p["functionDeclaration"]), "s3cret") || p["userGesture"] != true || fmt.Sprint(p["executionContextId"]) != "41" {
				t.Errorf("Chrome was asked %v", p)
			}

			return
		case "Input.insertText":
			t.Error("it was typed in a second step")
		}
	}

	t.Error("nothing was asked of the page")
}

func TestAKeysLiftGoesWithItsPress(t *testing.T) {
	t.Parallel()

	y := newTyping(t)

	// ITS PRESS MOVES THE FOCUS, as an Enter does.
	y.moves = func() { y.focuses(plain) }
	y.key(t, "down", 1)
	y.key(t, "up", 1)

	if got := y.wrote(); len(got) != 2 {
		t.Errorf("Chrome was given %q, want the press and its lift", got)
	}

	// A LIFT IS NO KEY, however it goes.
	y.h.does(t.Context(), y.v, kindKey, mustMarshal(t, map[string]any{"page": "T1", "doc": 99, "type": "up",
		"key": "Enter", "code": "Enter", "n": 1, "hidden": true}))

	if got := y.told(t); got != [2]uint64{1, 0} {
		t.Errorf("told %v, want the press written", got)
	}

	y.key(t, "down", 2)
	y.focuses(hiding)
	y.key(t, "up", 2)

	if got := y.wrote(); len(got) != 2 {
		t.Errorf("Chrome was given %q: a lift whose press was refused", got)
	}
}

func TestAFocusThatCannotBeReadTakesNoHiddenText(t *testing.T) {
	t.Parallel()

	for _, method := range []string{"Runtime.callFunctionOn", "Runtime.evaluate", "Page.getFrameTree", "Page.createIsolatedWorld"} {
		y := newTyping(t)

		y.f.mu.Lock()
		y.f.fail = map[string]error{method: errors.New("gone")}
		y.f.mu.Unlock()

		// AN ENTER IS LOOKED AT FIRST, and a text is not.
		if method == "Runtime.evaluate" {
			y.key(t, "down", 1)
		} else {
			y.text(t, t.Context(), "a", 1, true)
		}

		y.text(t, t.Context(), "b", 0, false)

		if got := y.wrote(); !slices.Equal(got, []string{"b"}) {
			t.Errorf("%s refused: Chrome was given %q", method, got)
		}
	}

	// ANSWERS THAT NAME NO WORLD.
	y := newTyping(t)
	y.f.answer("Page.createIsolatedWorld", func(string) string { return `{}` })
	y.text(t, t.Context(), "a", 1, true)

	if got := y.wrote(); len(got) != 0 {
		t.Errorf("with no world: Chrome was given %q", got)
	}
}

// WHAT CHROME DID NOT TAKE IS NEVER WRITTEN AGAIN, whatever it said of it, and is lost.
func TestWhatIsWrittenInOneStepIsWrittenOnce(t *testing.T) {
	t.Parallel()

	for _, err := range []error{errCDPRefused, errors.New("cut off")} {
		y := newTypingThrough(t, func(f *fakeCaller) cdpCaller { return &failingOnce{fakeCaller: f, err: err} })
		y.h.pollFocus(t.Context())
		y.text(t, t.Context(), "a", 1, true)
		y.text(t, t.Context(), "b", 2, true)

		if got := y.wrote(); len(got) != 0 {
			t.Errorf("%v: Chrome was given %q after it", err, got)
		}

		if got := y.told(t); got != [2]uint64{2, 2} {
			t.Errorf("%v: told %v, want both lost", err, got)
		}
	}
}

// failingOnce fails the first text typed in one step.
type failingOnce struct {
	*fakeCaller

	once sync.Once
	err  error
}

func (f *failingOnce) CallIf(ctx context.Context, w *commit, session, method string, params, result any) error {
	failed := false

	if method == "Runtime.callFunctionOn" {
		f.once.Do(func() { failed = true })
	}

	if failed {
		w.begin()
		w.end(true)

		return f.err
	}

	return f.fakeCaller.CallIf(ctx, w, session, method, params, result)
}

// A PAGE THAT NEVER ANSWERS IS NOT WAITED FOR to tell its viewer what was lost.
func TestALossIsToldThoughThePageNeverAnswers(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		y := newTypingThrough(t, func(f *fakeCaller) cdpCaller { return &waitingCaller{fakeCaller: f} })
		latestOf(y.v.focus)
		y.text(t, t.Context(), "a", 1, true)

		if got := latestOf(y.v.focus); !strings.Contains(got, `"keys":0,"refused":1`) {
			t.Errorf("told %q of the first", got)
		}

		y.text(t, t.Context(), "b", 2, true)

		if got := latestOf(y.v.focus); !strings.Contains(got, `"refused":2`) {
			t.Errorf("told %q of the next", got)
		}

		// ONE WHO TOOK THE INPUT MEANWHILE is told nothing of it.
		last := y.v
		next, _ := y.h.join(true)
		latestOf(next.focus)
		y.h.typed(last, typedKey{numbered: numbered{N: 3, Hidden: true}}, false, false)

		if got := latestOf(next.focus); got != "" {
			t.Errorf("the next holder was told %q", got)
		}
	})
}

// latestOf is what c holds, or "".
func latestOf(c chan []byte) string {
	select {
	case b := <-c:
		return string(b[5:])
	default:
		return ""
	}
}

func TestWhatTheViewerTypedIsCountedHoweverItWent(t *testing.T) {
	t.Parallel()

	y := newTyping(t)

	// ANOTHER DOCUMENT'S, which reaches no page.
	stale := mustMarshal(t, map[string]any{"page": "T1", "doc": 99, "text": "x", "n": 1, "hidden": true})
	y.h.does(t.Context(), y.v, kindText, stale)

	if got := y.told(t); got != [2]uint64{1, 1} {
		t.Errorf("told %v of one for another document", got)
	}

	// A NEW DOCUMENT takes nothing of the count, which is the viewer's.
	y.h.navigated("S1", "F1", "L1", false)

	if got := string(y.h.focusFrame(y.v)); !strings.Contains(got, `"keys":1,"refused":1`) {
		t.Errorf("as a document came the holder was told %s", got)
	}

	// THE HOLDER'S ALONE.
	watcher, _ := y.h.join(false)
	if got := string(y.h.focusFrame(watcher)); !strings.Contains(got, `"keys":0`) || strings.Contains(got, "refused") {
		t.Errorf("a viewer without the input was told %s", got)
	}

	next, _ := y.h.join(true)
	y.v = next

	// AS THEY JOIN, before the focus was read again.
	if got := string(y.h.focusFrame(next)); !strings.Contains(got, `"keys":0`) || strings.Contains(got, "refused") {
		t.Errorf("the next holder was told %s as they joined", got)
	}

	if got := y.told(t); got != [2]uint64{0, 0} {
		t.Errorf("the next holder was told %v of the last one's", got)
	}
}

// A READING COUNTS ONLY WHAT WAS DONE WITH BEFORE IT WAS ASKED.
func TestAReadingCountsNothingTypedWhileItWasMade(t *testing.T) {
	t.Parallel()

	y := newTyping(t)
	y.text(t, t.Context(), "a", 1, false)

	var once sync.Once

	y.f.answer("Runtime.evaluate", func(string) string {
		once.Do(func() { y.text(t, t.Context(), "b", 2, false) })

		return string(mustMarshal(t, map[string]any{"result": map[string]any{"value": plain}}))
	})

	if got := y.told(t); got[0] != 1 {
		t.Errorf("a reading counted %d, want 1", got[0])
	}

	if got := y.told(t); got[0] != 2 {
		t.Errorf("the next counted %d, want 2", got[0])
	}
}

// NOR DOES IT NAME A CHOICE OR AN ENTER MADE MEANWHILE, whose field it may not have seen; what was lost is told
// at once.
func TestAReadingNamesNoChoiceMadeWhileItWasMade(t *testing.T) {
	t.Parallel()

	y := newTyping(t)
	during := true

	y.f.answer("Runtime.evaluate", func(string) string {
		if during {
			during = false

			choices["a Tab"](t, y, 1)
			y.key(t, "down", 2)
			y.h.does(t.Context(), y.v, kindText, mustMarshal(t, map[string]any{"page": "T1", "doc": 99, "text": "x", "n": 3, "hidden": true}))
		}

		return string(mustMarshal(t, map[string]any{"result": map[string]any{"value": hiding}}))
	})

	for _, want := range []Typed{{Refused: 3}, {Keys: 3, Refused: 3, Chosen: 1, Entered: 2}} {
		y.h.pollFocus(t.Context())

		y.h.mu.Lock()
		got := y.h.focus.Typed
		y.h.mu.Unlock()

		if got != want {
			t.Errorf("a reading told %+v, want %+v", got, want)
		}
	}
}

// AN ENTER OF A VIEWER THAT COUNTS NOTHING is pressed without a look at the page first, as it always was.
func TestAnEnterNotCountedIsNotLookedAtFirst(t *testing.T) {
	t.Parallel()

	y := newTyping(t)

	for n, looks := range map[int]int{0: 0, 1: 1} {
		before := len(y.f.of("Runtime.evaluate"))
		y.act(t, t.Context(), kindKey, map[string]any{"type": "down", "key": "Enter", "code": "Enter", "key_code": 13}, n, false)

		if got := len(y.f.of("Runtime.evaluate")) - before; got != looks {
			t.Errorf("an Enter numbered %d had the page looked at %d times, want %d", n, got, looks)
		}
	}

	if got := y.wrote(); len(got) != 2 {
		t.Errorf("Chrome was given %q, want both", got)
	}
}

// WHAT THE PAGE DID NOT ANSWER IN TIME IS COUNTED LOST: nobody can tell whether it was had.
func TestWhatAPageNeverAnsweredIsLost(t *testing.T) {
	t.Parallel()

	for _, ends := range []string{"its bound", "the viewer's end", "a question of the page's"} {
		for _, kind := range []string{"a text", "an Enter"} {
			synctest.Test(t, func(t *testing.T) {
				y := newTypingThrough(t, func(f *fakeCaller) cdpCaller { return &waitingCaller{fakeCaller: f} })

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				began, done := time.Now(), make(chan struct{})

				go func() {
					defer close(done)

					if kind == "a text" {
						y.text(t, ctx, "a", 1, true)
					} else {
						y.act(t, ctx, kindKey, map[string]any{"type": "down", "key": "Enter", "code": "Enter", "key_code": 13}, 1, true)
					}
				}()

				synctest.Wait()

				switch ends {
				case "the viewer's end":
					cancel()
				case "a question of the page's":
					y.h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
				}

				<-done

				if took := time.Since(began); (ends == "its bound") != (took == inputCallBound) {
					t.Errorf("%s, %s: it took %v", ends, kind, took)
				}

				y.h.mu.Lock()
				keys := y.v.keys
				y.h.mu.Unlock()

				if got := y.wrote(); len(got) != 0 || keys.lost != 1 || !keys.broken {
					t.Errorf("%s, %s: Chrome was given %q, counted %+v", ends, kind, got, keys)
				}
			})
		}
	}
}

// waitingCaller answers no reading of the focus, and nothing typed in one step, before its context ends.
type waitingCaller struct{ *fakeCaller }

func (w *waitingCaller) Call(ctx context.Context, session, method string, params, result any) error {
	if method == "Runtime.evaluate" {
		<-ctx.Done()

		return ctx.Err()
	}

	return w.fakeCaller.Call(ctx, session, method, params, result)
}

func (w *waitingCaller) CallIf(ctx context.Context, c *commit, session, method string, params, result any) error {
	if method == "Runtime.callFunctionOn" {
		c.begin()
		c.end(true)
		<-ctx.Done()

		return ctx.Err()
	}

	return w.fakeCaller.CallIf(ctx, c, session, method, params, result)
}
