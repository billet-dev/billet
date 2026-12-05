//go:build linux

package guestbrowser

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"math"
	"net"
	"testing"
	"time"
)

// A POINT ON THE LIVE VIEW'S PICTURE LANDS WHERE THE VIEWER MAPS IT (#1332).
//
// The viewer maps a point on a frame's picture onto the page by the frame's width and height
// alone (sdk/live-view/viewer/core.js toPage), and the engine sends Input.dispatchMouseEvent
// and Input.dispatchTouchEvent at what it is given. Chrome's screencast also says the page's
// scale, its top offset and its scroll offsets, which toPage leaves out. Measured on Chrome 158
// on 2026-12-05: under the engine's phone emulation the page's scale stays 1, a page with no
// viewport meta laid out at the device's width too, and a click and a touch at toPage's point
// land on the target, scrolled or not, while adding the frame's scroll offsets lands them off it,
// since the input's coordinates are the visual viewport's, as the picture is. This holds it, on a
// real Chrome under the
// engine, a page with a red square at a known place, on a phone: under each viewport (a page
// that fits the phone, scrolled; a page with no viewport meta, which the phone lays out wide
// and shows zoomed out, at its top and scrolled), it reads a frame of the page as it stands
// (its meta's scale and scroll the page's own), finds the square in the frame's picture, and
// sends a click and a touch through the engine's input port at the point toPage gives and at
// the scroll-adding mapping, and asserts toPage's lands on the target and the other does not
// wherever the page is scrolled.
// (Emulation.setPageScaleFactor and Input.synthesizePinchGesture changed no frame's scale on
// Chrome 158 here, measured 2026-12-05.)
func TestRealChromeMapsAPointOnThePictureOntoThePage(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)
	_ = startSite(t)

	// A PHONE'S IDENTITY, so its touches are a phone's, in a zone every container holds.
	phone := compactIdentity()
	phone.Timezone, phone.Locale, phone.Languages = "UTC", "en-US", []string{"en-US", "en"}

	id := r.learned(t, phone)

	if _, err := Start(t.Context(), dial(t, addrs["control"]), id, nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, "http://"+siteAddr+"/target")
	input := dial(t, addrs["input"])

	for _, setup := range []struct {
		name  string
		apply func()
	}{
		{"fitting, scrolled", func() {
			r.eval(t, session, `(window.scrollTo(0, 300), true)`, new(bool))
		}},
		{"wide, at its top", func() {
			r.navigate(t, session, "http://"+siteAddr+"/target-wide")
		}},
		{"wide, scrolled", func() {
			r.eval(t, session, `(window.scrollTo(0, 300), true)`, new(bool))
		}},
	} {
		t.Run(setup.name, func(t *testing.T) {
			setup.apply()

			var vv map[string]float64

			r.eval(t, session, `(() => { const v = window.visualViewport, b = document.getElementById("t").getBoundingClientRect();
				return {scale: v.scale, offsetLeft: v.offsetLeft, offsetTop: v.offsetTop, pageLeft: v.pageLeft, pageTop: v.pageTop,
				width: v.width, height: v.height, scrollX: window.scrollX, scrollY: window.scrollY, innerWidth: window.innerWidth,
				rectLeft: b.left, rectTop: b.top}; })()`, &vv)

			meta, centre, size := squareInAFrame(t, addrs["view"], vv["scale"], vv["pageLeft"], vv["pageTop"])

			t.Logf("viewport %v; frame meta %+v; picture %v, the square's centre in it %v", vv, meta, size, centre)

			fx, fy := centre[0]/size[0], centre[1]/size[1]

			if meta.PageScale != 1 {
				t.Logf("the page's scale is %v: toPage's mapping is held here only at scale 1", meta.PageScale)
			}

			toPage := [2]float64{fx * meta.Width, fy * meta.Height}
			withScroll := [2]float64{meta.ScrollX + toPage[0], meta.ScrollY + toPage[1]}

			for _, kind := range []string{"mouse", "touch"} {
				if hit, seen := tapAt(t, r, session, input, meta, kind, toPage); hit != "t" {
					t.Errorf("a %s at toPage's (%.1f, %.1f) landed on %q, the page seeing (%.1f, %.1f), want the target",
						kind, toPage[0], toPage[1], hit, seen[0], seen[1])
				}

				// THE CONTROL: adding the frame's scroll lands it off the target once the page is scrolled.
				if meta.ScrollY > 0 {
					if hit, _ := tapAt(t, r, session, input, meta, kind, withScroll); hit == "t" {
						t.Errorf("a %s with the frame's scroll added also landed on the target: the scroll did not move it",
							kind)
					}
				}
			}
		})
	}
}

// squareInAFrame reads frames from a new view until one of the page as it stands (its scale
// and its scroll), and answers its meta, the red square's centre in its picture and the
// picture's size, in its pixels.
func squareInAFrame(t *testing.T, addr string, scale, left, top float64) (frameMeta, [2]float64, [2]float64) {
	t.Helper()

	view := dial(t, addr)
	defer view.Close()

	deadline := time.Now().Add(30 * time.Second)

	for time.Now().Before(deadline) {
		if err := view.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}

		kind, payload, err := readLiveFrame(view, maxEngineFrame)
		if err != nil {
			t.Fatalf("the view ended: %v", err)
		}

		if kind != kindFrame {
			continue
		}

		n := binary.BigEndian.Uint32(payload[:4])

		var meta frameMeta
		if err := json.Unmarshal(payload[4:4+n], &meta); err != nil || math.Abs(meta.PageScale-scale) > 0.01 ||
			math.Abs(meta.ScrollX-left) > 1 || math.Abs(meta.ScrollY-top) > 1 {
			continue
		}

		img, err := jpeg.Decode(bytes.NewReader(payload[4+n:]))
		if err != nil {
			continue
		}

		b := img.Bounds()

		var sx, sy, count float64

		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				r, g, bl, _ := img.At(x, y).RGBA()
				if r > 0xc000 && g < 0x5000 && bl < 0x5000 {
					sx, sy, count = sx+float64(x-b.Min.X), sy+float64(y-b.Min.Y), count+1
				}
			}
		}

		if count > 0 {
			return meta, [2]float64{sx/count + 0.5, sy/count + 0.5}, [2]float64{float64(b.Dx()), float64(b.Dy())}
		}
	}

	t.Fatalf("no frame at page scale %v and scroll (%v, %v) showed the square within 30s", scale, left, top)

	return frameMeta{}, [2]float64{}, [2]float64{}
}

// tapAt sends a click or a touch through the engine's input port at at, on the page and
// document meta names, and answers the id of what the page says it landed on and where the
// page saw it.
func tapAt(t *testing.T, r *realEngine, session string, input net.Conn, meta frameMeta, kind string, at [2]float64,
) (string, [2]float64) {
	t.Helper()

	var before int

	r.eval(t, session, `window.__hits.length`, &before)

	send := func(k byte, v map[string]any) {
		v["page"], v["doc"] = meta.Page, meta.Doc
		if err := writeLiveFrame(input, k, mustMarshal(t, v)); err != nil {
			t.Fatal(err)
		}
	}

	if kind == "mouse" {
		send(kindPointer, map[string]any{"type": "down", "x": at[0], "y": at[1], "button": "left", "buttons": 1, "clicks": 1})
		send(kindPointer, map[string]any{"type": "up", "x": at[0], "y": at[1], "button": "left", "buttons": 0, "clicks": 1})
	} else {
		send(kindTouch, map[string]any{"type": "start", "points": []map[string]any{{"x": at[0], "y": at[1], "id": 1}}})
		send(kindTouch, map[string]any{"type": "end", "points": []map[string]any{}})
	}

	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var hits []struct {
			Kind string  `json:"kind"`
			X    float64 `json:"x"`
			Y    float64 `json:"y"`
			ID   string  `json:"id"`
		}

		r.eval(t, session, `window.__hits`, &hits)

		if len(hits) > before {
			h := hits[len(hits)-1]

			return h.ID, [2]float64{h.X, h.Y}
		}
	}

	return fmt.Sprintf("nothing (no %s event within 5s)", kind), [2]float64{math.NaN(), math.NaN()}
}
