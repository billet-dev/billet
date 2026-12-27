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

	var ok bool
	r.eval(t, first, leftPage, &ok)

	h := r.running(t).hub
	v, _ := h.join(true)

	defer h.leave(v)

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
		r.eval(t, first, `heard.splice(0).join("|")`, &said)

		return slices.DeleteFunc(strings.Split(said, "|"), func(s string) bool { return s == "" })
	}

	finger := map[string]any{"x": 50, "y": 50, "id": 1}

	for _, c := range []struct {
		name  string
		begin func(at inputTarget)
		want  []string
	}{
		{"a touch", func(at inputTarget) { touch(at, "touchStart", finger) }, []string{"a touchstart"}},
		{"a press", func(at inputTarget) { mouse(at, "mousePressed", 50, 50, 1) }, []string{"a mousedown", "html mouseup"}},
		{"a drag", func(at inputTarget) {
			mouse(at, "mousePressed", 50, 270, 1)

			for x := 60; x <= 380; x += 20 {
				mouse(at, "mouseMoved", x, 300, 1)
			}
		}, []string{"s dragstart", "z dragover", "s dragend", "html mouseup"}},
	} {
		c.begin(shown(first))

		other := r.page(t, "http://"+siteAddr+"/field")
		h.choose(v, r.targetOf(t, other))
		_ = shown(other)

		var got []string
		for by := time.Now().Add(3 * time.Second); time.Now().Before(by) && len(got) < len(c.want); time.Sleep(50 * time.Millisecond) {
			got = append(got, heard()...)
		}

		time.Sleep(300 * time.Millisecond)

		if got = append(got, heard()...); !slices.Equal(got, c.want) {
			t.Errorf("%s: the page left heard %q, want %q", c.name, got, c.want)
		}

		// BACK ON IT, A TAP IS A TAP.
		h.choose(v, r.targetOf(t, first))
		at := shown(first)
		touch(at, "touchStart", finger)
		touch(at, "touchEnd")
		time.Sleep(500 * time.Millisecond)

		got = heard()
		t.Logf("%s: back on the page it heard %q", c.name, got)

		if !slices.Contains(got, "a touchstart") || !slices.Contains(got, "a click") {
			t.Errorf("%s: back on the page a tap was heard as %q", c.name, got)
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
