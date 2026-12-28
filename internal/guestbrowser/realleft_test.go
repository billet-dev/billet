//go:build linux

package guestbrowser

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// leftPage logs what a page hears of a touch, a press and a drag.
const leftPage = `(() => {
	document.body.innerHTML = '<style>*{margin:0}div{position:fixed;width:200px;height:200px;left:0}</style>' +
		'<div id="a" style="top:0;background:#cde;touch-action:none">a</div>' +
		'<div id="s" draggable="true" style="top:220px;background:#edc">s</div>' +
		'<div id="z" style="top:220px;left:300px;background:#dec">z</div>';
	window.heard = [];
	const hear = (n, of) => n.addEventListener(of, (e) => {
		if (of === "dragover") { e.preventDefault(); if (heard.at(-1) === "z dragover") return; }
		heard.push(n.id + " " + of);
	});
	for (const of of ["touchstart", "touchend", "touchcancel", "mousedown", "mouseup", "click"]) hear(a, of);
	for (const of of ["dragstart", "dragend", "click"]) hear(s, of);
	for (const of of ["dragover", "drop"]) hear(z, of);
	window.addEventListener("mouseup", (e) => { if (e.target === document.documentElement) heard.push("html mouseup"); });
	return true;
})()`

// WHAT IS LEFT DOWN ON A PAGE IS ENDED THERE, AS CHROME TELLS THE PAGE (#2612): a drag is ended with no
// drop, and nothing pressed or touched hears a click; and back on it a tap is a tap. Chrome keeps a
// touch's cancel until its page is seen again, and lets a button go on the document.
func TestRealChromeEndsWhatIsLeftDownOnAPage(t *testing.T) {
	r := newRealEngine(t)
	_ = startSite(t)

	if _, err := r.Start(t.Context(), r.learned(t, desktopIdentity()), false, nil, false, nil); err != nil {
		t.Fatal(err)
	}

	first := r.page(t, "http://"+siteAddr+"/field")

	h := r.running(t).hub
	v, _ := h.join(true)

	defer h.leave(v)

	var ok bool
	r.eval(t, first, leftPage, &ok)

	t.Run("the page's own", func(t *testing.T) { r.endsWhatIsLeft(t, v, first, first) })

	// IN A FRAME OF ANOTHER SITE, over the whole page: Chrome keeps it apart, and tells it only by its own
	// session.
	r.eval(t, first, `new Promise((done) => {
		document.documentElement.innerHTML = "<body style='margin:0'><iframe style='position:fixed;inset:0;width:100%;height:100%;border:0'></iframe>";
		const f = document.querySelector("iframe");
		f.onload = () => done(true);
		f.src = "`+strings.Replace("http://"+siteAddr, "127.0.0.1", "localhost", 1)+`/field";
	})`, &ok)

	frame := ""

	for by := time.Now().Add(10 * time.Second); frame == "" && time.Now().Before(by); time.Sleep(20 * time.Millisecond) {
		h.mu.Lock()
		for f, page := range h.frames {
			if page == first {
				frame = f
			}
		}
		h.mu.Unlock()
	}

	if frame == "" {
		t.Fatal("the frame of another site has no session")
	}

	r.eval(t, frame, leftPage, &ok)
	t.Run("a frame's of another site", func(t *testing.T) { r.endsWhatIsLeft(t, v, first, frame) })
}

// endsWhatIsLeft leaves something down on page first for v, each kind in turn, and asks in, its own
// session or its frame's, what it heard.
func (r *realEngine) endsWhatIsLeft(t *testing.T, v *viewer, first, in string) {
	t.Helper()

	h := r.running(t).hub

	// shown waits until session's page takes input, and answers where it is sent.
	shown := func(session string) inputTarget {
		t.Helper()

		for by := time.Now().Add(20 * time.Second); time.Now().Before(by); time.Sleep(20 * time.Millisecond) {
			h.mu.Lock()
			p, cast := h.castingLocked()
			h.mu.Unlock()

			if cast && p.session == session && p.shown {
				return inputTarget{p.target, p.doc}
			}
		}

		t.Fatal("the page was not shown")

		return inputTarget{}
	}

	touch := func(at inputTarget, kind string, points ...any) {
		h.dispatch(t.Context(), v, at, "Input.dispatchTouchEvent",
			map[string]any{"type": kind, "touchPoints": append([]any{}, points...)})
	}
	mouse := func(at inputTarget, kind string, x, y, down int) {
		button := "left"
		if kind == "mouseMoved" && down == 0 {
			button = "none"
		}

		h.dispatch(t.Context(), v, at, mouseEvent, map[string]any{"type": kind, "x": x, "y": y, "button": button,
			"buttons": down, "clickCount": 1})
	}
	heard := func() []string {
		t.Helper()

		var said string
		r.eval(t, in, `heard.splice(0).join("|")`, &said)

		return slices.DeleteFunc(strings.Split(said, "|"), func(s string) bool { return s == "" })
	}

	// settled is what the page has heard once it has heard all of want, or three seconds have passed,
	// and nothing more for half a second; one never quiet for that long fails.
	settled := func(want []string) []string {
		t.Helper()

		var got []string

		by := time.Now().Add(3 * time.Second)
		for time.Now().Before(by) && len(got) < len(want) {
			got = append(got, heard()...)

			time.Sleep(50 * time.Millisecond)
		}

		for {
			time.Sleep(500 * time.Millisecond)

			more := heard()
			if len(more) == 0 {
				return got
			}

			if got = append(got, more...); time.Now().After(by.Add(10 * time.Second)) {
				t.Fatalf("the page is never quiet: %q", got)
			}
		}
	}

	finger := map[string]any{"x": 50, "y": 50, "id": 1}
	tap := []string{"a touchstart", "a touchend", "a mousedown", "a mouseup", "a click"}

	// A FRAME JUST LOADED is given no touch for a moment: tapped until it hears a whole tap.
	for by := time.Now().Add(10 * time.Second); ; {
		at := shown(first)
		touch(at, "touchStart", finger)
		touch(at, "touchEnd")

		if slices.Contains(settled(tap), "a click") {
			break
		}

		if time.Now().After(by) {
			t.Fatal("the page hears no tap")
		}
	}

	for _, c := range []struct {
		name  string
		begin func(at inputTarget)
		want  []string
		// back is what the page hears of it once it is seen again.
		back []string
	}{
		{"a touch", func(at inputTarget) { touch(at, "touchStart", finger) }, []string{"a touchstart"}, []string{"a touchcancel"}},
		{"a press", func(at inputTarget) { mouse(at, "mousePressed", 50, 50, 1) }, []string{"a mousedown", "html mouseup"}, nil},
		{"a drag", func(at inputTarget) {
			mouse(at, "mousePressed", 50, 270, 1)

			for x := 60; x <= 380; x += 20 {
				mouse(at, "mouseMoved", x, 300, 1)
			}
		}, []string{"s dragstart", "z dragover", "s dragend", "html mouseup"}, nil},
	} {
		c.begin(shown(first))

		other := r.page(t, "http://"+siteAddr+"/field")
		h.choose(v, r.targetOf(t, other))
		_ = shown(other)

		if got := settled(c.want); !slices.Equal(got, c.want) {
			t.Errorf("%s: the page left heard %q, want %q", c.name, got, c.want)
		}

		// BACK ON IT, it hears a touch's cancel and nothing more, and then A TAP IS A TAP.
		h.choose(v, r.targetOf(t, first))
		at := shown(first)

		if got := settled(c.back); !slices.Equal(got, c.back) {
			t.Errorf("%s: seen again the page heard %q, want %q", c.name, got, c.back)
		}

		touch(at, "touchStart", finger)
		touch(at, "touchEnd")

		if got := settled(tap); !slices.Equal(got, tap) {
			t.Errorf("%s: back on the page a tap was heard as %q, want %q", c.name, got, tap)
		}

		r.call(t, "", "Target.closeTarget", map[string]any{"targetId": r.targetOf(t, other)})
	}
}

// targetOf is the target of session's page.
func (r *realEngine) targetOf(t *testing.T, session string) string {
	t.Helper()

	h := r.running(t).hub

	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })
	if i < 0 {
		t.Fatal("the page is not known")
	}

	return h.pages[i].target
}
