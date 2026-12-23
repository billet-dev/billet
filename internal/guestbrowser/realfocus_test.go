//go:build linux

package guestbrowser

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A TAP IS MATCHED TO THE FIELD IT LANDED ON (#1347), on a real Chrome through the engine's own ports:
// after each touch the report that counts it says what the touch left focused and where that is, the
// point tapped inside it exactly when the touch was on the field or its label, in a frame and on a
// scrolled page too.
func TestRealChromeSaysWhatATapFocusedAndWhere(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		writeBody(w, `<!doctype html><meta name=viewport content="width=device-width">
<style>body>*{display:block;height:40px;margin:10px;width:200px}</style><div style="height:300px"></div>
<input id=plain><label id=label>words <input id=labelled type=email style="width:60px;float:right"></label>
<input id=secret type=password><button id=button onclick="secret.focus()">b</button><button id=frame onclick="requestAnimationFrame(()=>plain.focus())">f</button>
<div id=blank>blank</div><iframe id=inner style="padding:7px;border:5px solid" srcdoc="<body style='margin:0'><input type=tel style='width:150px;height:30px'>"></iframe>
<div style="height:3000px"></div>`)
	}))
	t.Cleanup(srv.Close)

	if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, compactUTC()), nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, srv.URL)
	r.eval(t, session, `(window.scrollTo(0, 250), true)`, new(bool))

	input := dial(t, addrs["input"])
	admit(t, input)

	frames := make(chan frameMeta, 1)
	reports := make(chan Focus, 256)

	go func() {
		defer close(reports)

		for {
			kind, payload, err := readLiveFrame(input, maxEngineFrame)
			if err != nil {
				return
			}

			switch kind {
			case kindFrame:
				if meta, ok := metaOf(payload); ok {
					select {
					case <-frames:
					default:
					}
					frames <- meta
				}
			case kindFocus:
				var f Focus
				if json.Unmarshal(payload, &f) == nil {
					reports <- f
				}
			}
		}
	}()

	time.Sleep(4 * firstPaintMargin)

	var meta frameMeta

	select {
	case meta = <-frames:
	case <-time.After(30 * time.Second):
		t.Fatal("no picture of the page came")
	}

	for i, c := range []struct {
		on, tag, kind string
		inside        bool
	}{
		{"plain", "input", "text", true},
		{"label", "input", "email", true},
		{"secret", "input", "password", true},
		{"blank", "", "", false},
		{"button", "input", "password", false},
		{"inner", "input", "tel", true},
		{"frame", "input", "text", false},
		{"inner", "input", "tel", true},
	} {
		var at [2]float64

		r.eval(t, session, fmt.Sprintf(`(() => { const b = document.getElementById(%q).getBoundingClientRect();
			return [Math.round(b.left + 30), Math.round(b.top + 20)]; })()`, c.on), &at)

		for _, touch := range []map[string]any{
			{"type": "start", "points": []map[string]any{{"x": at[0], "y": at[1], "id": 1}}},
			{"type": "end", "points": []map[string]any{}},
		} {
			touch["page"], touch["doc"] = meta.Page, meta.Doc
			if err := writeLiveFrame(input, kindTouch, mustMarshal(t, touch)); err != nil {
				t.Fatal(err)
			}
		}

		began := time.Now()
		late := time.After(5 * time.Second)

		for counted := false; !counted; {
			select {
			case f, ok := <-reports:
				if !ok {
					t.Fatalf("%s: the view ended", c.on)
				}

				if f.Touches != uint64(i+1) {
					continue
				}

				counted = true
				t.Logf("%s: told in %v: %+v", c.on, time.Since(began).Round(time.Millisecond), f)

				var boxes [][4]float64
				if f.Boxes != "" {
					if err := json.Unmarshal([]byte(f.Boxes), &boxes); err != nil {
						t.Fatal(err)
					}
				}

				// WHERE IT IS, as the page measures it: inside the frame's border and padding.
				if c.on == "inner" {
					var want [4]float64

					r.eval(t, session, `(() => { const f = document.getElementById("inner"), a = f.getBoundingClientRect(),
						b = f.contentDocument.activeElement.getBoundingClientRect();
						return [a.left + 12 + b.left, a.top + 12 + b.top, b.width, b.height].map(Math.round); })()`, &want)

					if len(boxes) != 1 || boxes[0] != want {
						t.Errorf("the frame's field is at %v, want %v", boxes, want)
					}
				}

				inside := false
				for _, b := range boxes {
					inside = inside || at[0] >= b[0] && at[0] <= b[0]+b[2] && at[1] >= b[1] && at[1] <= b[1]+b[3]
				}

				if f.Tag != c.tag || f.Type != c.kind || inside != c.inside {
					t.Errorf("a tap on %s at %v: told %+v, the tap inside %v; want %s %s, inside %v", c.on, at, f, inside,
						c.tag, c.kind, c.inside)
				}
			case <-late:
				t.Fatalf("%s: no report counted the tap", c.on)
			}
		}
	}
}

// WHAT ITS FRAME DOES NOT SHOW OF A FIELD is no place a tap lands on it (#1347).
func TestRealChromeCutsAFieldToWhatItsFrameShows(t *testing.T) {
	r := newRealEngine(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		writeBody(w, `<!doctype html><body style="margin:0"><iframe id=f style="border:0;width:200px;height:100px"
srcdoc="<body style='margin:0'><input style='display:block;box-sizing:border-box;width:150px;height:40px'><div style='height:900px'>"></iframe>`)
	}))
	t.Cleanup(srv.Close)

	addrs := serveReal(t, r)
	if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, compactUTC()), nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, srv.URL)

	for scroll, want := range map[int]boxList{0: "[[0,0,150,40]]", 30: "[[0,0,150,10]]", 60: ""} {
		var read string

		r.eval(t, session, fmt.Sprintf(`(() => { const w = document.getElementById("f").contentWindow;
			w.document.querySelector("input").focus({preventScroll: true}); w.scrollTo(0, %d); return true; })()`, scroll), new(bool))
		r.eval(t, session, focusExpression, &read)

		if got := parseFocus(read); got.Tag != "input" || got.Boxes != want {
			t.Errorf("scrolled %d in its frame: %+v, want boxes %q", scroll, got, want)
		}
	}
}

// compactUTC is a phone's identity in a zone every container holds.
func compactUTC() Identity {
	phone := compactIdentity()
	phone.Timezone, phone.Locale, phone.Languages = "UTC", "en-US", []string{"en-US", "en"}

	return phone
}

// metaOf is a screencast frame's meta.
func metaOf(payload []byte) (frameMeta, bool) {
	var meta frameMeta

	if len(payload) < 4 {
		return meta, false
	}

	n := uint64(binary.BigEndian.Uint32(payload[:4]))
	if n > uint64(len(payload)-4) {
		return meta, false
	}

	err := json.Unmarshal(payload[4:4+n], &meta)

	return meta, err == nil
}
