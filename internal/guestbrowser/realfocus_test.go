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

	phone := compactIdentity()
	phone.Timezone, phone.Locale, phone.Languages = "UTC", "en-US", []string{"en-US", "en"}

	if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, phone), nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, srv.URL)
	r.eval(t, session, `(window.scrollTo(0, 250), true)`, new(bool))

	input := dial(t, addrs["input"])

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

	meta := <-frames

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
