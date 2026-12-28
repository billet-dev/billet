//go:build linux

package guestbrowser

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"
)

// A WINDOW THAT CLOSES AT A CLICK, as a sign-in's does at "Allow", GIVES THE INPUT BACK AT ONCE (#2747),
// on the real Chrome through the input port. Chrome leaves some of those clicks unanswered, more of them
// on a busy host, and each held the page behind for inputCallBound. The page behind hears no click that
// was meant for the window.
func TestRealChromesWindowClosedByAClickGivesTheInputBack(t *testing.T) {
	const (
		rounds   = 40
		inWindow = 40.0
		behind   = 200.0
	)

	r := newRealEngine(t)
	addrs := serveReal(t, r)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/window" {
			writeBody(w, "<!doctype html><title>window</title><body>allow<script>addEventListener('click', () => window.close())</script>")

			return
		}

		writeBody(w, "<!doctype html><title>behind</title><body>behind<script>window.heard = [];"+
			"addEventListener('mousedown', (e) => heard.push({x: e.clientX, at: Date.now()}))</script>")
	}), ReadHeaderTimeout: time.Minute}

	go func() { _ = srv.Serve(l) }() //nolint:errcheck // it ends with the test
	t.Cleanup(func() { _ = srv.Close() })

	if _, err := Start(t.Context(), dial(t, addrs["control"]), r.learned(t, desktopIdentity()), nil, 0); err != nil {
		t.Fatalf("Start: %v", err)
	}

	address := "http://" + l.Addr().String()
	session := r.page(t, address+"/")
	page := r.targetOf(t, session)
	input := dial(t, addrs["input"])
	admit(t, input)

	// newest is the last frame the viewer was sent, as a viewer keeps it.
	var (
		mu     sync.Mutex
		newest frameMeta
	)

	read := make(chan struct{})

	go func() {
		defer close(read)

		for {
			kind, payload, err := readLiveFrame(input, maxEngineFrame)
			if err != nil {
				return
			}

			if kind != kindFrame || len(payload) < 4 {
				continue
			}

			n := uint64(binary.BigEndian.Uint32(payload[:4]))

			var meta frameMeta
			if n > uint64(len(payload)-4) || json.Unmarshal(payload[4:4+n], &meta) != nil {
				continue
			}

			mu.Lock()
			newest = meta
			mu.Unlock()
		}
	}()

	t.Cleanup(func() {
		_ = input.Close()

		<-read
	})

	// shows waits for a frame of the page behind, or of another.
	shows := func(isBehind bool) frameMeta {
		t.Helper()

		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			meta := newest
			mu.Unlock()

			if meta.Page != "" && (meta.Page == page) == isBehind {
				return meta
			}
		}

		t.Fatalf("no frame was shown of the page behind: %v", isBehind)

		return frameMeta{}
	}

	// takes waits until page target takes input, and answers it as a frame of it says it.
	takes := func(target string) frameMeta {
		t.Helper()

		h := r.running(t).hub

		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			h.mu.Lock()
			p, ok := h.castingLocked()
			h.mu.Unlock()

			if ok && p.target == target && p.shown {
				return frameMeta{Page: p.target, Doc: p.doc}
			}
		}

		t.Fatal("the window never took input")

		return frameMeta{}
	}

	click := func(meta frameMeta, x float64) {
		t.Helper()

		for i, kind := range []string{"down", "up"} {
			if err := writeLiveFrame(input, kindPointer, mustMarshal(t, map[string]any{"page": meta.Page, "doc": meta.Doc,
				"type": kind, "x": x, "y": 40.0, "button": "left", "buttons": 1 - i, "clicks": 1})); err != nil {
				t.Fatal(err)
			}
		}
	}

	var took []time.Duration

	for round := range rounds {
		shows(true)

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		err := r.running(t).cdp.Call(ctx, session, "Runtime.evaluate", map[string]any{
			"expression":  fmt.Sprintf("heard.length = 0; window.open('/window?%d', '_blank'); true", round),
			"userGesture": true}, nil)

		cancel()

		if err != nil {
			t.Fatal(err)
		}

		window := takes(shows(false).Page)

		began := time.Now()
		click(window, inWindow)

		// THE PERSON CLICKS ON until the page behind hears one.
		var heard []struct {
			X  float64 `json:"x"`
			At int64   `json:"at"`
		}

		for end := time.Now().Add(20 * time.Second); len(heard) == 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("round %d: the page behind heard no click", round)
			}

			click(shows(true), behind)
			r.eval(t, session, "heard", &heard)
		}

		for _, c := range heard {
			if c.X != behind {
				t.Errorf("round %d: the page behind heard a click at %v, meant for the window", round, c.X)
			}
		}

		took = append(took, time.UnixMilli(heard[0].At).Sub(began))
	}

	slices.Sort(took)
	held := len(slices.DeleteFunc(slices.Clone(took), func(d time.Duration) bool { return d < time.Second }))
	t.Logf("from the window's click to the next one heard behind it: median %v, slowest %v, %d of %d a second or more",
		took[len(took)/2], took[len(took)-1], held, rounds)

	// A BOUND AND NO MEASURE: TestAnInputWhoseWindowWentHoldsNothingBack holds when the wait ends.
	if slowest := took[len(took)-1]; slowest >= inputCallBound {
		t.Errorf("the page behind took no input for %v, want less than the %v an unanswered click is waited for", slowest, inputCallBound)
	}
}
