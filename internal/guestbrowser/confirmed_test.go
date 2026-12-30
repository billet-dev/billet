package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// line is a viewer at the end of a line that carries rate bytes a second, trip there and back, which takes
// whatever it is written at once, as the buffers on the way do. It answers how many pictures of size came in a
// second and how late the latest was in the second half, for a page that draws every draws.
func line(rate, size int, trip, draws, lasts time.Duration, confirms bool) (perSecond float64, late time.Duration) {
	c := newConfirmed()

	var (
		came  atomic.Int64
		free  = time.Now()
		begun = time.Now()
		waits bool
		send  func()
	)

	// THE NEWEST PICTURE GOES as soon as it may, by the page's drawing it or by a confirmation.
	send = func() {
		if !waits || !c.may() {
			return
		}

		now := time.Now()
		c.sends(now)

		waits, free = false, laterOf(free, now).Add(time.Duration(size)*time.Second/time.Duration(rate))
		n := c.sent

		if time.Since(begun) > lasts/2 {
			late = max(late, free.Sub(now))
		}

		time.AfterFunc(free.Sub(now)+trip/2, func() { came.Add(1) })

		if confirms {
			time.AfterFunc(free.Sub(now)+trip, func() { c.has(n, time.Now()) })
		}
	}

	for time.Since(begun) < lasts {
		waits = true

		send()

		// A CONFIRMATION WAKES THE WRITER before the next is drawn.
		for next := time.After(draws); next != nil; {
			select {
			case <-c.room:
				send()
			case <-next:
				next = nil
			}
		}
	}

	return float64(came.Load()) / lasts.Seconds(), late
}

func laterOf(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}

	return a
}

// A SLOW LINE HOLDS A FEW PICTURES and a fast one is kept as busy as its page draws, whatever its length.
func TestPicturesOnTheirWayFitTheLine(t *testing.T) {
	t.Parallel()

	const picture = 12 << 10

	for name, c := range map[string]struct {
		kbit     int
		trip     time.Duration
		confirms bool
		least    float64
		late     time.Duration
	}{
		"slow and long":               {500, 200 * time.Millisecond, true, 4.8, 650 * time.Millisecond},
		"a phone's":                   {1000, 200 * time.Millisecond, true, 8.5, 300 * time.Millisecond},
		"between":                     {1500, 200 * time.Millisecond, true, 14, 250 * time.Millisecond},
		"fast and long":               {50000, 200 * time.Millisecond, true, 28, 50 * time.Millisecond},
		"fast and short":              {50000, 10 * time.Millisecond, true, 28, 50 * time.Millisecond},
		"fast and across the world":   {50000, 350 * time.Millisecond, true, 27, 50 * time.Millisecond},
		"a viewer from before this's": {50000, 200 * time.Millisecond, false, 28, 50 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				got, late := line(c.kbit*125, picture, c.trip, 33*time.Millisecond, 5*time.Minute, c.confirms)
				if got < c.least || late > c.late {
					t.Errorf("%.1f pictures a second and the last %v late, want %.1f and %v", got, late, c.least, c.late)
				}

				time.Sleep(time.Minute)
			})
		})
	}
}

// A LINE THAT BECOMES LONGER is measured again, so its pictures do not stay as few as if they waited.
func TestALongerLineIsMeasuredAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := newConfirmed()

		goes := func(took time.Duration, times int) {
			for range times {
				for c.may() && c.sent-c.seen < mostUnconfirmed {
					c.sends(time.Now())
				}

				time.Sleep(took)
				c.has(c.sent, time.Now())
			}
		}

		goes(20*time.Millisecond, 100)

		if c.most != mostUnconfirmed {
			t.Fatalf("%d may be unconfirmed on a short line, want %d", c.most, mostUnconfirmed)
		}

		goes(400*time.Millisecond, 20)

		if c.most != leastUnconfirmed {
			t.Fatalf("%d may be unconfirmed as confirmations come late, want %d", c.most, leastUnconfirmed)
		}

		goes(400*time.Millisecond, 100)

		if c.most != mostUnconfirmed {
			t.Fatalf("%d may be unconfirmed once the line was measured again, want %d", c.most, mostUnconfirmed)
		}
	})
}

// A VIEWER'S WORD IS HELD TO WHAT IT WAS SENT, and an older one changes nothing.
func TestAViewerHasNoMoreThanItWasSent(t *testing.T) {
	t.Parallel()

	c := newConfirmed()
	c.sends(time.Now())
	c.has(1000, time.Now())
	c.has(0, time.Now())

	for range leastUnconfirmed {
		if !c.may() {
			t.Fatal("a picture may not be sent to a viewer that has every one")
		}

		c.sends(time.Now())
	}

	c.has(1, time.Now())

	if c.may() {
		t.Fatalf("one more may be sent with %d unconfirmed", leastUnconfirmed)
	}
}

// A CONFIRMATION OF ONE SENT TOO LONG AGO for its time to be known measures nothing.
func TestAnOldPicturesConfirmationMeasuresNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := newConfirmed()
		c.sends(time.Now())

		for range len(c.at) {
			time.Sleep(10 * time.Millisecond)
			c.sends(time.Now())
		}

		time.Sleep(5 * time.Millisecond)
		c.has(1, time.Now())

		if c.seen != 1 || c.quickest != 0 {
			t.Fatalf("%d seen and the quickest %v, want 1 and none", c.seen, c.quickest)
		}

		c.has(2, time.Now())

		if want := 635 * time.Millisecond; c.quickest != want {
			t.Fatalf("the quickest is %v, want %v", c.quickest, want)
		}
	})
}

// THE NEWEST PICTURE WAITS for a viewer that confirms, and everything else goes past it.
func TestTheNewestPictureWaitsForAConfirmation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		v := newViewer(true)
		edge, engine := net.Pipe()
		got := make(chan string, 16)

		go func() {
			for {
				kind, payload, err := readLiveFrame(edge, maxEngineFrame)
				if err != nil {
					close(got)

					return
				}

				got <- string(kind) + string(payload)
			}
		}()

		over := make(chan struct{})

		go func() {
			defer close(over)

			writeViewer(engine, v)
		}()

		picture := func(p string) {
			latest(v.frame, frameBytes(kindFrame, []byte(p)))
			synctest.Wait()
		}
		want := func(want ...string) {
			t.Helper()
			synctest.Wait()

			for _, w := range want {
				select {
				case g := <-got:
					if g != w {
						t.Fatalf("wrote %q, want %q", g, w)
					}
				default:
					t.Fatalf("wrote nothing, want %q", w)
				}
			}

			if len(got) != 0 {
				t.Fatalf("wrote %q besides", <-got)
			}
		}

		for _, p := range []string{"1", "2", "3", "4"} {
			picture(p)
		}

		want("f1", "f2", "f3", "f4")
		v.confirmed.has(4, time.Now())

		for _, p := range []string{"5", "6", "7", "8"} {
			picture(p)
		}

		want("f5", "f6")
		latest(v.focus, frameBytes(kindFocus, []byte("focus")))
		want("cfocus")
		v.confirmed.has(5, time.Now())
		want("f8")
		v.end()
		<-over

		_ = engine.Close()
		_ = edge.Close()
	})
}

// takes writes v's pictures to a viewer that confirms each one it has while awake, and answers each as it comes.
func takes(t *testing.T, v *viewer, awake func() bool) <-chan string {
	t.Helper()

	edge, engine := net.Pipe()
	got := make(chan string, 1024)

	go writeViewer(engine, v)

	go func() {
		var n uint64

		for {
			kind, payload, err := readLiveFrame(edge, maxEngineFrame)
			if err != nil {
				return
			}

			if kind != kindFrame {
				continue
			}

			n++
			got <- string(payload)

			if awake() {
				v.confirmed.has(n, time.Now())
			}
		}
	}()

	t.Cleanup(func() {
		v.end()

		_ = edge.Close()
		_ = engine.Close()
	})

	return got
}

// A VIEWER THAT SAYS NOTHING FOR A WHILE, as one whose page hangs or whose phone is locked, is sent nothing
// meanwhile, and the newest picture as soon as it is back; and one beside it misses none.
func TestAViewerThatFallsSilentGetsTheNewestPictureOnceBack(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		awake := true
		slow, fast := newViewer(false), newViewer(true)
		ofSlow := takes(t, slow, func() bool { return awake })
		ofFast := takes(t, fast, func() bool { return true })

		shown := 0
		show := func(times int) {
			for range times {
				shown++

				for _, v := range []*viewer{slow, fast} {
					latest(v.frame, frameBytes(kindFrame, []byte(fmt.Sprint(shown))))
				}

				synctest.Wait()
				time.Sleep(33 * time.Millisecond)
			}
		}

		drain := func(c <-chan string) (n int, last string) {
			for len(c) > 0 {
				n, last = n+1, <-c
			}

			return n, last
		}

		show(10)

		if n, last := drain(ofSlow); n != 10 || last != "10" {
			t.Fatalf("%d pictures and the last %q while it confirms, want all 10", n, last)
		}

		awake = false

		show(600)

		if n, _ := drain(ofSlow); n == 0 || n > mostUnconfirmed {
			t.Errorf("%d pictures went to a viewer that says nothing, want at most %d", n, mostUnconfirmed)
		}

		awake = true

		slow.confirmed.has(slow.confirmed.sent, time.Now())
		synctest.Wait()

		if n, last := drain(ofSlow); n != 1 || last != "610" {
			t.Errorf("%d pictures and the last %q as it is back, want the newest alone", n, last)
		}

		show(10)

		if n, last := drain(ofSlow); n != 10 || last != "620" {
			t.Errorf("%d pictures and the last %q once it is back, want all 10", n, last)
		}

		if n, last := drain(ofFast); n != 620 || last != "620" {
			t.Errorf("the viewer beside it had %d pictures and the last %q, want all 620", n, last)
		}
	})
}

// A WRONG NUMBER RAISES NO LIMIT: more than was sent, less than before, or the same again and again.
func TestAViewersWrongNumbersAllowNoMorePictures(t *testing.T) {
	t.Parallel()

	c := newConfirmed()

	for i := range uint64(10_000) {
		if c.may() {
			c.sends(time.Now())
		}

		c.has([]uint64{0, 1 << 63, i / 2, ^uint64(0), 1, c.sent}[i%6], time.Now())

		if c.seen > c.sent || c.most > mostUnconfirmed || c.most < leastUnconfirmed || c.sent-c.seen > mostUnconfirmed {
			t.Fatalf("after %d words: %d sent, %d seen, at most %d", i+1, c.sent, c.seen, c.most)
		}
	}
}

// WHAT A VIEWER HAS WAITS BEHIND NO INPUT of its own that a page has yet to answer.
func TestAConfirmationWaitsBehindNoInput(t *testing.T) {
	t.Parallel()

	for _, input := range []bool{true, false} {
		t.Run(fmt.Sprintf("a token of input %v", input), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				h := newHub(&fakeCaller{}, slog.New(slog.DiscardHandler))
				v := newViewer(input)
				v.confirmed.sends(time.Now())
				v.confirmed.sends(time.Now())

				// ITS INPUT IS HELD, as by one whose page does not answer.
				h.lockInput()

				edge, engine := net.Pipe()
				over := make(chan struct{})

				go func() {
					defer close(over)

					readViewer(ctx, engine, h, v)
				}()

				for _, f := range [][]byte{
					frameBytes(kindAnswer, []byte(`{"page":"p","id":1,"accept":true}`)),
					frameBytes(kindHas, []byte(`{"pictures":2,"more":1}`)),
					frameBytes(kindHas, mustRaw(t, map[string]int{"pictures": 1})),
				} {
					if _, err := edge.Write(f); err != nil {
						t.Fatal(err)
					}
				}

				synctest.Wait()

				if v.confirmed.seen != 1 {
					t.Error("its confirmation was not read")
				}

				_ = edge.Close()

				// WHAT A TOKEN OF VIEW SENDS besides asks for no input's turn.
				if !input {
					<-over
				}

				h.unlockInput()
				<-over
				v.end()
				synctest.Wait()

				_ = engine.Close()
			})
		})
	}
}

// PICTURES GO ON while a viewer's inputs, and its confirmations behind them, wait unread; and nothing that waited
// is carried out once its connection was cut, as it is when it was closed.
func TestAViewerWhoseInputsWaitUnread(t *testing.T) {
	t.Parallel()

	for _, cut := range []bool{true, false} {
		t.Run(fmt.Sprintf("cut %v", cut), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := &fakeCaller{}
				h, ctx := startedHub(t, f)
				h.addPage("S1", "T1", "", "")

				v, _ := h.join(true)
				defer h.leave(v)

				synctest.Wait()
				show(t, ctx, h, "S1")

				h.mu.Lock()
				doc := h.pages[0].doc
				h.mu.Unlock()

				for range leastUnconfirmed + 1 {
					v.confirmed.sends(time.Now())
				}

				v.confirmed.has(1, time.Now())
				h.lockInput()

				edge, engine := net.Pipe()
				over := make(chan struct{})

				go func() {
					defer close(over)

					readViewer(ctx, engine, h, v)
				}()

				types := func(n int) {
					for range n {
						if _, err := edge.Write(frameBytes(kindText, fmt.Appendf(nil, `{"page":"T1","doc":%d,"text":"a"}`, doc))); err != nil {
							t.Fatal(err)
						}
					}

					synctest.Wait()
				}

				// ONE IS BEING CARRIED OUT, and the others wait.
				types(1 + viewerAhead)

				if v.confirmed.may() {
					t.Fatal("a picture may be sent while the viewer's silence says that it has too many")
				}

				types(1)

				if !v.confirmed.may() {
					t.Error("no picture may be sent though nothing the viewer says is read")
				}

				// ROOM FOR ONE MORE, so that the end is read while the others wait.
				h.unlockInput()
				h.lockInput()
				synctest.Wait()

				if cut {
					// A HEADER WITHOUT ITS PAYLOAD, which only a cut leaves.
					_, _ = edge.Write([]byte{kindText, 0, 0, 0, 9}) //nolint:errcheck // the reader's end is the assertion
				}

				_ = edge.Close()

				synctest.Wait()

				before := len(f.texts())

				h.unlockInput()
				<-over

				if ended := isDone(v); ended != cut {
					t.Errorf("the viewer ended before what waited was carried out: %v, want %v", ended, cut)
				}

				if got, all := len(f.texts()), viewerAhead+2; (cut && got != before) || (!cut && got != all) {
					t.Errorf("%d texts were typed, %d of them before the end, want %d after a close and no more after a cut", got, before, all)
				}

				if v.confirmed.unread {
					t.Error("its confirmations are still said to wait unread")
				}

				v.end()
				synctest.Wait()

				_ = engine.Close()
			})
		})
	}
}

// A VIEWER THAT CONFIRMED AND FELL SILENT IS TAKEN FOR GONE once a picture has waited long for it, so that its
// place is free again; not one that no picture waits for, nor one from before confirmations.
func TestAViewerSilentForLongIsEnded(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ says, waits, ends bool }{
		"a picture waits":            {true, true, true},
		"nothing waits":              {true, false, false},
		"a viewer from before these": {false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				v := newViewer(false)
				takes(t, v, func() bool { return false })

				draw := func() {
					latest(v.frame, frameBytes(kindFrame, []byte("p")))
					synctest.Wait()
				}

				draw()

				if c.says {
					v.confirmed.has(1, time.Now())
				}

				for range leastUnconfirmed {
					draw()
				}

				if c.waits {
					draw()
				}

				time.Sleep(silentFor - time.Second)

				if isDone(v) {
					t.Fatal("the viewer was ended before its time")
				}

				time.Sleep(silentLook + time.Second)

				if isDone(v) != c.ends {
					t.Errorf("the viewer was ended: %v, want %v", !c.ends, c.ends)
				}
			})
		})
	}
}

// ONLY A VIEWER THAT IS WAITED FOR is silent, however long ago its last picture was sent.
func TestAViewerNobodyWaitsForIsNotSilent(t *testing.T) {
	t.Parallel()

	now := time.Now()
	c := newConfirmed()

	is := func(what string, want bool) {
		t.Helper()

		if got := c.silent(now.Add(silentFor)); got != want {
			t.Errorf("silent is %v for a viewer %s, want %v", got, what, want)
		}
	}

	for range leastUnconfirmed {
		c.sends(now)
	}

	is("that never confirmed one", false)
	c.has(1, now)
	is("that may be sent another", false)
	c.sends(now)
	is("that owes its word", true)
	c.deaf(true, now)
	is("whose words wait unread", false)
	c.deaf(false, now.Add(silentFor))
	is("whose words begin to be read", false)

	now = now.Add(silentFor)

	is("that owes its word since", true)
}

// A LINE SO SLOW that each picture takes most of silentFor ends no viewer, though the one behind it waits longer.
func TestASlowViewerIsNeverSilent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		v := newViewer(false)
		takes(t, v, func() bool { return false })

		draw := func() {
			latest(v.frame, frameBytes(kindFrame, []byte("p")))
			synctest.Wait()
		}

		draw()
		v.confirmed.has(1, time.Now())

		for n := range uint64(20) {
			for range leastUnconfirmed + 1 {
				draw()
			}

			time.Sleep(silentFor - silentLook)

			if isDone(v) {
				t.Fatalf("the viewer was ended though it confirmed %d pictures", n+1)
			}

			v.confirmed.has(n+2, time.Now())
			synctest.Wait()
		}

		// NOR DOES THE TIME COUNT in which a still page sent it nothing to confirm.
		v.confirmed.has(v.confirmed.sent, time.Now())
		synctest.Wait()
		v.confirmed.has(v.confirmed.sent, time.Now())
		time.Sleep(5 * silentFor)

		for v.confirmed.may() {
			draw()
		}

		draw()
		time.Sleep(silentFor - silentLook)

		if isDone(v) {
			t.Error("the viewer was ended for the time its page stood still")
		}
	})
}

func isDone(v *viewer) bool {
	select {
	case <-v.done:
		return true
	default:
		return false
	}
}

func mustRaw(t *testing.T, v any) []byte {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return b
}
