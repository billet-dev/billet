//go:build linux

package guestbrowser

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"net"
	"os"
	"testing"
	"time"
)

// A POINT ON THE LIVE VIEW'S PICTURE LANDS WHERE THE VIEWER MAPS IT (#1332).
//
// The viewer maps a point on a frame's picture onto the page by the frame's width and
// height alone (sdk/live-view/viewer/core.js toPage), and the engine sends
// Input.dispatchMouseEvent and Input.dispatchTouchEvent at what it is given. Chrome's
// screencast also says the page's scale, its top offset and its scroll offsets, which
// toPage leaves out. Measured on Chrome 158 on 2026-12-05: under the engine's
// emulation, which is not a mobile one, the page's scale stays 1 and a page with no
// viewport meta is laid out at the device's width as one with it is; a click and a
// touch at toPage's point land on the target, scrolled or not, and adding the frame's
// scroll offsets lands them off it, since an input's coordinates are the viewport's,
// not the document's, as the picture is. (Emulation.setPageScaleFactor and
// Input.synthesizePinchGesture changed no frame's scale.)
//
// This holds it on a real Chrome under the engine with a phone's identity, on a page
// with a red square at a known place: under each viewport (a page that fits, scrolled
// across and down; one with no viewport meta, at its top and scrolled) it reads a frame
// of the page as it stands, finds the square in its picture, and sends a click and a
// touch through the engine's input port at toPage's point and, wherever the page is
// scrolled, at the point with the frame's scroll added. toPage's must land on the
// target where the page saw it sent, and the other must land, off it.
func TestRealChromeMapsAPointOnThePictureOntoThePage(t *testing.T) {
	r := newRealEngine(t)
	addrs := serveReal(t, r)
	_ = startSite(t)

	// A PHONE'S IDENTITY, so its touches are a phone's, in a zone every container
	// holds.
	phone := compactIdentity()
	phone.Timezone, phone.Locale, phone.Languages = "UTC", "en-US", []string{"en-US", "en"}

	id := r.learned(t, phone)

	if _, err := Start(t.Context(), dial(t, addrs["control"]), id, nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	session := r.page(t, "http://"+siteAddr+"/target")
	input := dial(t, addrs["input"])
	admit(t, input)

	// THE INPUT'S VIEW IS READ AWAY, so its frames never fill the socket and hold the
	// engine's write to it past its bound; the read ends when the test closes it. Its
	// end is said by closing drained, which every case may see, and kept in drainErr.
	drained := make(chan struct{})

	var drainErr error

	go func() {
		defer close(drained)

		_, drainErr = io.Copy(io.Discard, input)
	}()

	// THE READ IS JOINED however the test ends: closed here, before dial's own close.
	t.Cleanup(func() {
		if err := input.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Logf("closing the input's view: %v", err)
		}

		<-drained
	})

	// open fails a case whose input's view has ended, the engine's clean close (nil) or
	// anything else.
	open := func(t *testing.T, when string) {
		t.Helper()

		select {
		case <-drained:
			t.Fatalf("the input's view ended %s: %v (nil is the engine's own close)", when, drainErr)
		default:
		}
	}

	// EACH CASE NAVIGATES, so a frame of the last case's document is never taken for one of
	// its own (squareInAFrame refuses the document before), to an address of its own, since
	// navigate knows the page has loaded by its address.
	var lastDoc uint64

	for _, setup := range []struct {
		name   string
		path   string
		scroll [2]float64
	}{
		{"fitting, scrolled", "/target?case=1", [2]float64{100, 300}},
		{"wide, at its top", "/target-wide?case=2", [2]float64{0, 0}},
		{"wide, scrolled", "/target-wide?case=3", [2]float64{0, 300}},
	} {
		t.Run(setup.name, func(t *testing.T) {
			open(t, "before this case's taps")

			r.navigate(t, session, "http://"+siteAddr+setup.path)
			r.eval(t, session, fmt.Sprintf(`(window.scrollTo(%v, %v), true)`, setup.scroll[0], setup.scroll[1]),
				new(bool))

			var vv map[string]float64

			r.eval(t, session, `(() => { const v = window.visualViewport, b = document.getElementById("t").getBoundingClientRect();
				return {scale: v.scale, offsetLeft: v.offsetLeft, offsetTop: v.offsetTop, pageLeft: v.pageLeft, pageTop: v.pageTop,
				width: v.width, height: v.height, scrollX: window.scrollX, scrollY: window.scrollY, innerWidth: window.innerWidth,
				rectLeft: b.left, rectTop: b.top}; })()`, &vv)

			// THE PAGE SCROLLED WHERE ASKED, or the control below would hold nothing.
			if math.Abs(vv["pageLeft"]-setup.scroll[0]) > 1 || math.Abs(vv["pageTop"]-setup.scroll[1]) > 1 {
				t.Fatalf("the page is scrolled to (%v, %v), want %v", vv["pageLeft"], vv["pageTop"], setup.scroll)
			}

			meta, centre, size := squareInAFrame(t, addrs["view"], vv["scale"], vv["pageLeft"], vv["pageTop"], lastDoc)
			lastDoc = meta.Doc

			t.Logf("viewport %v; frame meta %+v; picture %v, the square's centre in it %v", vv, meta, size, centre)

			fx, fy := centre[0]/size[0], centre[1]/size[1]

			// THE SCALE MEASURED: toPage's mapping is held here only at 1.
			if meta.PageScale != 1 {
				t.Errorf("the page's scale is %v, want 1 as measured: toPage's mapping is held only at 1",
					meta.PageScale)
			}

			toPage := [2]float64{fx * meta.Width, fy * meta.Height}
			withScroll := [2]float64{meta.ScrollX + toPage[0], meta.ScrollY + toPage[1]}

			for _, kind := range []string{"mouse", "touch"} {
				hit, seen, ok := tapAt(t, r, session, input, meta, kind, toPage)

				switch {
				case !ok:
					t.Errorf("a %s at toPage's (%.1f, %.1f) reached no page", kind, toPage[0], toPage[1])
				case hit != "t":
					t.Errorf("a %s at toPage's (%.1f, %.1f) landed on %q, the page seeing (%.1f, %.1f), want the target",
						kind, toPage[0], toPage[1], hit, seen[0], seen[1])
				case math.Abs(seen[0]-toPage[0]) > 1 || math.Abs(seen[1]-toPage[1]) > 1:
					t.Errorf("a %s sent at (%.1f, %.1f) was seen by the page at (%.1f, %.1f)", kind, toPage[0], toPage[1],
						seen[0], seen[1])
				}

				// THE CONTROL: with the frame's scroll added, a scrolled page is given
				// the event and it lands off the target, where the page saw it sent.
				if meta.ScrollX == 0 && meta.ScrollY == 0 {
					continue
				}

				hit, seen, ok = tapAt(t, r, session, input, meta, kind, withScroll)

				switch {
				case !ok:
					t.Errorf("a %s with the frame's scroll added, at (%.1f, %.1f), reached no page: the control proves nothing",
						kind, withScroll[0], withScroll[1])
				case hit == "t":
					t.Errorf("a %s with the frame's scroll added also landed on the target: the scroll did not move it", kind)
				case math.Abs(seen[0]-withScroll[0]) > 1 || math.Abs(seen[1]-withScroll[1]) > 1:
					t.Errorf("a %s sent at (%.1f, %.1f) was seen by the page at (%.1f, %.1f)", kind, withScroll[0],
						withScroll[1], seen[0], seen[1])
				}
			}

			open(t, "during this case's taps")
		})
	}

	// THE INPUT'S VIEW ENDED ONLY BY ITS CLOSE here, never by the engine: a local close
	// of a TCP connection ends its read with net.ErrClosed, and the engine's clean close
	// with nil.
	if err := input.Close(); err != nil {
		t.Errorf("closing the input's view: %v", err)
	}

	<-drained

	if !errors.Is(drainErr, net.ErrClosed) {
		t.Errorf("the input's view ended other than by its close: %v (nil is the engine's own close)", drainErr)
	}
}

// squareInAFrame reads frames from a new view until one of the page as it stands (its
// scale and its scroll, and a document other than before), and answers its meta, the red
// square's centre in its picture and the picture's size, in its pixels.
func squareInAFrame(t *testing.T, addr string, scale, left, top float64, before uint64,
) (frameMeta, [2]float64, [2]float64) {
	t.Helper()

	view := dial(t, addr)
	defer view.Close()

	deadline := time.Now().Add(30 * time.Second)

	// THE NEWEST SUCH FRAME, once the view has settled (#2155): once one shows the square,
	// frames are read for twice the first frame's hold after a commit, and the last that shows it is
	// the one tapped, a frame the engine takes input on.
	var (
		found                 bool
		foundMeta             frameMeta
		foundCentre, foundDim [2]float64
	)

	for time.Now().Before(deadline) {
		if err := view.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}

		kind, payload, err := readLiveFrame(view, maxEngineFrame)
		if found && errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}

		if err != nil {
			t.Fatalf("the view ended: %v", err)
		}

		if kind != kindFrame || len(payload) < 4 {
			continue
		}

		n := uint64(binary.BigEndian.Uint32(payload[:4]))
		if n > uint64(len(payload)-4) {
			continue
		}

		var meta frameMeta
		if err := json.Unmarshal(payload[4:4+n], &meta); err != nil || meta.Doc <= before ||
			math.Abs(meta.PageScale-scale) > 0.01 ||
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
			if !found {
				deadline = time.Now().Add(4 * firstPaintMargin)
			}

			found, foundMeta = true, meta
			foundCentre = [2]float64{sx/count + 0.5, sy/count + 0.5}
			foundDim = [2]float64{float64(b.Dx()), float64(b.Dy())}
		}
	}

	if found {
		// PAST THE HOLD'S BOUND, whatever frame was last.
		time.Sleep(2 * firstPaintMargin)

		return foundMeta, foundCentre, foundDim
	}

	t.Fatalf("no frame at page scale %v and scroll (%v, %v) showed the square within 30s", scale, left, top)

	return frameMeta{}, [2]float64{}, [2]float64{}
}

// tapAt sends a click or a touch through the engine's input port at at, on the page and
// document meta names, and answers the id of what the page says the first event of that
// kind since landed on and where the page saw it, or false when none came within five
// seconds. A touch's compatibility mouse events are never taken for a mouse's: each case
// taps by mouse before it touches, on a document of its own.
func tapAt(t *testing.T, r *realEngine, session string, input net.Conn, meta frameMeta, kind string, at [2]float64,
) (string, [2]float64, bool) {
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

		for i := before; i < len(hits); i++ {
			if hits[i].Kind == kind {
				return hits[i].ID, [2]float64{hits[i].X, hits[i].Y}, true
			}
		}
	}

	return fmt.Sprintf("nothing (no %s event within 5s)", kind), [2]float64{math.NaN(), math.NaN()}, false
}
