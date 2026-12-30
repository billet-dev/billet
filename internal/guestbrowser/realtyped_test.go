//go:build linux

package guestbrowser

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// WHAT IS LOST IS COUNTED, and what follows it lost with it, on a real Chrome through the engine's own ports.
func TestRealChromeIsGivenNothingAfterALostKey(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		writeBody(w, `<!doctype html><form onsubmit="submits.value += 's'; plain.focus(); return false"><input id=secret type=password><button>go</button></form>
<input id=plain><input id=submits><iframe id=inner srcdoc="<input type=password>"></iframe>
<script>for (const e of [secret, plain]) for (const k of ['keydown', 'keyup']) e.addEventListener(k, (v) => { (window.keys ??= []).push(e.id + ' ' + k + ' ' + v.key); });</script>`)
	}))
	t.Cleanup(srv.Close)

	if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, compactUTC()), nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, srv.URL)
	y := newRealTyping(t, addrs["input"])
	enter := func() {
		y.n++
		for _, kind := range []string{"down", "up"} {
			p := map[string]any{"type": kind, "key": "Enter", "code": "Enter", "key_code": 13, "hidden": true}
			if kind == "down" {
				p["text"] = "\r"
			}

			y.put(kindKey, p)
		}
	}
	holds := func(what, secret, plain, submits string) {
		t.Helper()

		var got []string

		r.eval(t, session, `[secret.value, plain.value, submits.value]`, &got)

		if want := []string{secret, plain, submits}; !slices.Equal(got, want) {
			t.Errorf("%s: the fields hold %q, want %q", what, got, want)
		}
	}
	focus := func(js string) {
		t.Helper()
		r.eval(t, session, `(`+js+`, true)`, new(bool))
	}

	secret := func() { y.press(r, session, `secret`) }

	secret()
	y.text("ab", true)

	if f := y.told("in its field"); f.Type != "password" || f.Refused != 0 {
		t.Errorf("typed in its field: told %+v", f)
	}

	focus(`plain.focus()`)
	y.text("c", true)
	y.text("d", true)
	enter()

	if f := y.told("in another"); f.Type != "text" || f.Refused != uint64(y.n) {
		t.Errorf("typed for a field that was left: told %+v, want all of it lost, to %d", f, y.n)
	}

	holds("typed for a field that was left", "ab", "", "")

	// ONE NOT SAID TO BE HIDDEN IS LOST WITH THEM, until they choose.
	y.text("x", false)
	y.told("before a choice")
	y.press(r, session, `plain`)
	y.text("e", false)
	y.told("for the field in focus")
	holds("typed for the field in focus", "ab", "e", "")

	// AN ENTER THAT SENDS THE FORM AND MOVES THE FOCUS has its lift go with it.
	secret()
	enter()
	y.told("an Enter")
	holds("an Enter in its field", "ab", "e", "s")

	var keys []string

	// THE REPORT COUNTS THE KEY'S PRESS, and its lift comes after.
	for end := time.Now().Add(10 * time.Second); len(keys) < 2 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		r.eval(t, session, `window.keys ?? []`, &keys)
	}

	if want := []string{"secret keydown Enter", "plain keyup Enter"}; !slices.Equal(keys, want) {
		t.Errorf("the page saw the keys %q, want %q", keys, want)
	}

	// IN A FRAME OF THE PAGE'S OWN SITE.
	y.press(r, session, `inner.contentDocument.querySelector("input")`)
	y.text("f", true)
	y.told("in a frame")

	var framed string

	r.eval(t, session, `inner.contentDocument.querySelector("input").value`, &framed)

	if framed != "f" {
		t.Errorf("the frame's field holds %q, want what was typed for it", framed)
	}

	secret()

	// WHAT ONE STEP COSTS a key: measured, and held only to what no one would see.
	for _, hidden := range []bool{false, true} {
		began := time.Now()

		for i := range 50 {
			y.text(fmt.Sprint(i%10), hidden)
		}

		y.told("fifty")

		took := time.Since(began)
		t.Logf("fifty typed, hidden %v: %v", hidden, took.Round(time.Millisecond))

		if took > 5*time.Second {
			t.Errorf("fifty typed, hidden %v, took %v", hidden, took)
		}
	}
}

// A FRAME OF ANOTHER ORIGIN IS A PAGE OF ITS OWN, and what is typed in the page around it is not typed in it.
func TestRealChromeKeepsAFramesTypingItsOwn(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)

	// The frame says what it holds as it changes, and once it has the focus.
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		writeBody(w, `<!doctype html><input id=f type=password><script>
f.oninput = () => parent.postMessage({ holds: f.value }, '*');
f.onfocus = () => parent.postMessage({ has: true }, '*');
onmessage = (e) => {
  if (e.data === 'take') f.focus();
  else if (e.data === 'clear') f.value = '';
  else parent.postMessage({ holds: f.value, answers: e.data }, '*');
};
parent.postMessage({ ready: true }, '*');</script>`)
	}))
	t.Cleanup(inner.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		// ANOTHER SITE, and so a process of its own.
		writeBody(w, `<!doctype html><input id=secret type=password><script>
window.frame = { holds: '', has: 0, ready: false, answers: 0 };
onmessage = (e) => { if ('holds' in e.data) frame.holds = e.data.holds; if (e.data.answers) frame.answers = e.data.answers; if (e.data.has) frame.has++; if (e.data.ready) frame.ready = true; };
</script><iframe id=other src="`+strings.Replace(inner.URL, "127.0.0.1", "localhost", 1)+`"></iframe>`)
	}))
	t.Cleanup(srv.Close)

	if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, compactUTC()), nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, srv.URL)
	y := newRealTyping(t, addrs["input"])

	until := func(what, js string) {
		t.Helper()

		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			var yes bool

			r.eval(t, session, js, &yes)

			if yes {
				return
			}

			if time.Now().After(end) {
				t.Fatalf("never: %s", what)
			}
		}
	}
	holds := func() (string, string) {
		t.Helper()

		var got [2]string

		r.eval(t, session, `[secret.value, frame.holds]`, &got)

		return got[0], got[1]
	}

	until("the frame was ready", `frame.ready && !other.contentDocument`)

	for name, take := range map[string]string{
		"the frame takes it":            `other.contentWindow.postMessage('take', '*')`,
		"the page gives it":             `other.contentWindow.focus(), other.contentWindow.postMessage('take', '*')`,
		"the page gives its element it": `other.focus(), other.contentWindow.postMessage('take', '*')`,
	} {
		r.eval(t, session, `(secret.value = '', frame.holds = '', frame.has = 0, other.contentWindow.postMessage('clear', '*'), true)`, new(bool))
		y.press(r, session, `secret`)
		y.text("a", true)
		y.told("in its field")

		r.eval(t, session, `(`+take+`, true)`, new(bool))
		until(name, `frame.has > 0`)
		y.text("b", true)

		refused := y.n

		if f := y.told(name); f.Refused != uint64(refused) || f.Tag != "" {
			t.Errorf("%s: told %+v, want %d refused and no field named", name, f, refused)
		}

		// THE FRAME DOES TAKE WHAT IS TYPED THERE, or none of this says anything: from one who numbers nothing.
		y.put(kindText, map[string]any{"text": "c", "n": 0})
		until(name+", and typed in", `frame.holds !== ''`)

		if page, frame := holds(); page != "a" || frame != "c" {
			t.Errorf("%s: the page holds %q and the frame %q, want what was typed for each", name, page, frame)
		}
	}

	// TAKEN IN THE MIDDLE OF TYPING, nothing lands there.
	const rounds, letters = 40, 30

	for round := range rounds {
		r.eval(t, session, `(secret.value = '', frame.holds = '', frame.has = 0, other.contentWindow.postMessage('clear', '*'), true)`, new(bool))
		y.press(r, session, `secret`)
		// ONE IS IN THE PAGE before the frame is to take the focus, however slow the host.
		y.text("x", true)
		y.told("a round's first")
		r.eval(t, session, fmt.Sprintf(`(setTimeout(() => other.contentWindow.postMessage('take', '*'), %d), true)`, 5+round), new(bool))

		for range letters - 1 {
			y.text("x", true)
			time.Sleep(2 * time.Millisecond)
		}

		y.told("a round")
		// THE FRAME'S OWN WORD, asked once it had the focus and everything typed was done with.
		until("the frame took the focus", `frame.has > 0`)
		r.eval(t, session, fmt.Sprintf(`(other.contentWindow.postMessage(%d, '*'), true)`, round+1), new(bool))
		until("the frame said what it holds", fmt.Sprintf(`frame.answers === %d`, round+1))

		if page, frame := holds(); frame != "" || page == "" || len(page) == letters {
			t.Errorf("round %d: the page holds %d letters and the frame %d, want the typing stopped, and none there",
				round, len(page), len(frame))
		}
	}
}

// WHERE A PERSON CHOSE TO TYPE IS WHERE IT GOES, whatever the field is in: each is pressed, and typed in as the
// viewer would for what the engine then says of it.
func TestRealChromeTypesWhereAPersonChose(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)

	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		writeBody(w, `<!doctype html><body style="margin:0"><input id=f type=password style="margin:0"><script>
f.oninput = () => parent.postMessage(f.value, '*');
f.onpointermove = () => parent.postMessage('ready', '*');</script>`)
	}))
	t.Cleanup(inner.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		writeBody(w, `<!doctype html>
<iframe id=other style="display:block;height:30px" src="`+strings.Replace(inner.URL, "127.0.0.1", "localhost", 1)+`"></iframe>
<iframe id=same style="display:block;height:30px" srcdoc="<body style='margin:0'><input type=password>"></iframe>
<div id=opened></div><div id=sealed></div>
<a id=claims type=password contenteditable style="display:block;height:20px"></a>
<input id=eyed type=password><button id=eye type=button>show</button>
<div id=code><input type=password maxlength=1><input type=password maxlength=1><input type=password maxlength=1><input type=password maxlength=1></div>
<input id=tracked type=password><button id=go disabled>go</button>
<script>
let framed = '', ready = false;
onmessage = (e) => { if (e.data === 'ready') ready = true; else framed = e.data; };
const shut = sealed.attachShadow({ mode: 'closed' });
opened.attachShadow({ mode: 'open' }).innerHTML = shut.innerHTML = '<input type=password>';
eye.onclick = () => { eyed.type = eyed.type === 'password' ? 'text' : 'password'; eyed.focus(); };
const boxes = [...code.children];
boxes.forEach((b, i) => { b.oninput = () => { if (b.value && boxes[i + 1]) boxes[i + 1].focus(); }; });
// A LIBRARY THAT KEEPS THE FIELD'S VALUE ITSELF hears of a change by its event, and puts back what it did not hear of.
let state = '';
const own = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value');
tracked.addEventListener('input', () => { state = own.get.call(tracked); go.disabled = state.length < 3; own.set.call(tracked, state); });
</script>`)
	}))
	t.Cleanup(srv.Close)

	// AT SCALE 1, since from Chrome 159 on another site's frame has the wrong size at any other (#2757).
	phone := compactUTC()
	phone.Scale = 1

	if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, phone), nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, srv.URL)
	y := newRealTyping(t, addrs["input"])

	until := func(what, js string) {
		t.Helper()

		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			var yes bool

			r.eval(t, session, js, &yes)

			if yes {
				return
			}

			if time.Now().After(end) {
				t.Fatalf("never: %s", what)
			}
		}
	}

	// UNTIL IT IS DRAWN, Chrome gives a press on another site's frame to the page around it: the mouse is felt in it first.
	for ready, end := false, time.Now().Add(30*time.Second); !ready; time.Sleep(20 * time.Millisecond) {
		y.put(kindPointer, map[string]any{"type": "move", "x": 48, "y": 20, "button": "none", "buttons": 0})
		r.eval(t, session, `ready && !other.contentDocument`, &ready)

		if time.Now().After(end) {
			t.Fatal("the frame never felt the mouse")
		}
	}

	for _, c := range []struct {
		field, holds string
		// secret is whether the engine can say that it hides what is typed.
		secret bool
	}{
		{`other`, `framed`, false},
		{`same.contentDocument.querySelector("input")`, `same.contentDocument.querySelector("input").value`, true},
		{`opened.shadowRoot.querySelector("input")`, `opened.shadowRoot.querySelector("input").value`, true},
		{`shut.querySelector("input")`, `shut.querySelector("input").value`, false},
		{`boxes[0]`, `boxes.map((b) => b.value).join("")`, true},
		{`tracked`, `state`, true},
	} {
		if f := y.press(r, session, c.field); (f.Type == "password") != c.secret {
			t.Errorf("%s: told %+v", c.field, f)
		}

		for _, letter := range []string{"1", "2", "3", "4"} {
			y.text(letter, c.secret)
		}

		if f := y.told(c.field); f.Refused != 0 {
			t.Errorf("%s: told %+v, want nothing lost", c.field, f)
		}

		until(c.field+" held what was typed", c.holds+` === "1234"`)
	}

	until("the button was ready", `!go.disabled`)

	// WHAT ONLY CALLS ITSELF SUCH A FIELD shows what is typed, and gets nothing typed for one that hides it.
	y.press(r, session, `claims`)
	y.text("s", true)

	if f := y.told("what only calls itself one"); f.Refused != uint64(y.n) {
		t.Errorf("typed for what only calls itself a password field: told %+v, want it lost", f)
	}

	until("it held nothing", `claims.textContent === ""`)

	// SHOWN AT THE PRESS OF A BUTTON, and typed on in.
	y.press(r, session, `eyed`)
	y.text("a", true)

	if f := y.press(r, session, `eye`); f.Type != "text" {
		t.Errorf("a field that shows what it holds: told %+v", f)
	}

	y.text("b", false)

	if f := y.press(r, session, `eye`); f.Type != "password" {
		t.Errorf("a field that hides it again: told %+v", f)
	}

	y.text("c", true)
	y.told("typed on in it")
	until("it held all three", `eyed.value === "abc"`)
}

// realTyping is a view that types into the page shown, each thing numbered.
type realTyping struct {
	t       *testing.T
	input   net.Conn
	meta    frameMeta
	reports chan Focus
	n       int
}

func newRealTyping(t *testing.T, addr string) *realTyping {
	t.Helper()

	y := &realTyping{t: t, input: dial(t, addr), reports: make(chan Focus, 4096)}
	admit(t, y.input)

	frames := make(chan frameMeta, 1)

	go func() {
		defer close(y.reports)

		for {
			kind, payload, err := readLiveFrame(y.input, maxEngineFrame)
			if err != nil {
				return
			}

			var f Focus

			switch {
			case kind == kindFrame:
				if meta, ok := metaOf(payload); ok {
					latestMeta(frames, meta)
				}
			case kind == kindFocus && json.Unmarshal(payload, &f) == nil:
				y.reports <- f
			}
		}
	}()

	time.Sleep(4 * firstPaintMargin)

	select {
	case y.meta = <-frames:
	case <-time.After(30 * time.Second):
		t.Fatal("no picture of the page came")
	}

	return y
}

// put sends p for the page shown, with the number of the last thing typed.
func (y *realTyping) put(kind byte, p map[string]any) {
	y.t.Helper()

	p["page"], p["doc"] = y.meta.Page, y.meta.Doc
	if p["n"] == nil && p["type"] != "move" {
		p["n"] = y.n
	}

	if err := writeLiveFrame(y.input, kind, mustMarshal(y.t, p)); err != nil {
		y.t.Fatal(err)
	}
}

func (y *realTyping) text(s string, hidden bool) {
	y.t.Helper()

	y.n++
	y.put(kindText, map[string]any{"text": s, "hidden": hidden})
}

// press presses the element js names in session's page, a choice of where to type, and answers what the page has in
// focus after it.
func (y *realTyping) press(r *realEngine, session, js string) Focus {
	y.t.Helper()

	var at [2]float64

	r.eval(y.t, session, `(() => {
  const el = `+js+`;
  let { left, top, width, height } = el.getBoundingClientRect();
  for (let w = el.ownerDocument.defaultView; w !== window; w = w.parent) {
    const f = w.frameElement.getBoundingClientRect();
    left += f.left + w.frameElement.clientLeft;
    top += f.top + w.frameElement.clientTop;
  }
  return [left + Math.min(width / 2, 40), top + Math.min(height / 2, 12)];
})()`, &at)

	y.n++
	y.put(kindPointer, map[string]any{"type": "down", "x": at[0], "y": at[1], "button": "left", "buttons": 1, "clicks": 1})
	y.n++
	y.put(kindPointer, map[string]any{"type": "up", "x": at[0], "y": at[1], "button": "left", "buttons": 0, "clicks": 1})
	// READ ONCE ITS LIFT WAS DONE WITH, which is when a button acts.
	time.Sleep(2 * focusEvery)

	f := y.told(js)

	for {
		select {
		case f = <-y.reports:
		default:
			return f
		}
	}
}

// told is the first report that counts the last thing typed.
func (y *realTyping) told(what string) Focus {
	y.t.Helper()

	late := time.After(10 * time.Second)

	for {
		select {
		case f, ok := <-y.reports:
			if !ok {
				y.t.Fatalf("%s: the view ended", what)
			}

			if f.Keys == uint64(y.n) {
				return f
			}
		case <-late:
			y.t.Fatalf("%s: no report counted what was typed", what)
		}
	}
}

func latestMeta(slot chan frameMeta, meta frameMeta) {
	select {
	case <-slot:
	default:
	}

	slot <- meta
}
