package guestbrowser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// confirmHub is signInHub with a viewer whose edge is asked, and a sign-in answered with hunter2: a frame's
// as it is answered, a page's own as its reload is challenged. deliver begins giving it, on a goroutine.
func confirmHub(t *testing.T, frame bool) (*hub, *fakeCaller, *viewer) {
	t.Helper()

	h, f, v := signInHub(t)
	v.confirms = true
	signInAsked(t, h, v, frame)

	if frame {
		go h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))
	} else {
		h.answerDialog(t.Context(), v, signInAnswer(1, true, "u", "hunter2"))

		call, _ := h.challenged("J1", challenge("r2", "T1", "https://a.example"))

		go func() {
			if err := h.deliver(t.Context(), call); err != nil {
				t.Error(err)
			}
		}()
	}

	synctest.Wait()

	return h, f, v
}

// askedToConfirm is the word v's edge was asked last, or "".
func askedToConfirm(t *testing.T, v *viewer) string {
	t.Helper()

	word := ""

	for {
		select {
		case b := <-v.ctrl:
			if b[0] == kindConfirm {
				if word = string(b[5:]); !launchShape.MatchString(word) {
					t.Fatalf("asked by %q", word)
				}
			}
		default:
			return word
		}
	}
}

// askedAgain is the word v's edge was asked after the question last.
func askedAgain(t *testing.T, v *viewer, last string) string {
	t.Helper()

	next := askedToConfirm(t, v)
	if next == "" || next == last {
		t.Fatalf("asked %q after %q", next, last)
	}

	return next
}

// waits has the turn of each answer to a challenge come only d after it was asked for.
func (f *fakeCaller) waits(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.before = func(method string) {
		if method == "Fetch.continueWithAuth" {
			time.Sleep(d)
		}
	}
}

// saysYes is the edge's yes to the question word, on a connection of its own to h's input port.
func saysYes(t *testing.T, h *hub, word string) {
	t.Helper()

	node, guest := net.Pipe()
	defer node.Close()

	done := make(chan struct{})

	go func() {
		defer close(done)

		serveInput(t.Context(), guest, h, (&inputPlaces{}).take(), quiet())
	}()

	if _, err := node.Write(slices.Concat(frameBytes(kindHold, nil), frameBytes(kindConfirmed, []byte(word)))); err != nil {
		t.Fatal(err)
	}

	<-done
	synctest.Wait()
}

// gave says whether what was typed reached Chrome in any call.
func (f *fakeCaller) gave() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range f.calls {
		if strings.Contains(said(c), "hunter2") {
			return true
		}
	}

	return false
}

// A PASSWORD IS GIVEN ONLY ON THE EDGE'S YES to the question asked of it, in its time, and while its viewer
// still holds the input: whatever happens between the question and the write, it is not.
func TestAPasswordIsGivenOnlyOnceTheEdgeSaysSo(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		then func(t *testing.T, h *hub, f *fakeCaller, v *viewer, ask string)
		// given is whether the site has it, and stopped whether the next to be asked is told it was not.
		given, stopped bool
	}{
		"yes": {func(t *testing.T, h *hub, _ *fakeCaller, _ *viewer, ask string) {
			t.Helper()
			saysYes(t, h, ask)
		}, true, false},
		"no answer in time": {func(*testing.T, *hub, *fakeCaller, *viewer, string) { time.Sleep(confirmWait) }, false, true},
		"a yes to the last question": {func(t *testing.T, h *hub, _ *fakeCaller, v *viewer, ask string) {
			t.Helper()

			for range 2 {
				time.Sleep(confirmHolds)
				synctest.Wait()

				ask = askedAgain(t, v, ask)
			}

			saysYes(t, h, ask)
		}, true, false},
		"a yes too late": {func(t *testing.T, h *hub, _ *fakeCaller, _ *viewer, ask string) {
			t.Helper()

			time.Sleep(confirmWait)
			saysYes(t, h, ask)
		}, false, true},
		"a yes to nothing asked": {func(t *testing.T, h *hub, _ *fakeCaller, _ *viewer, _ string) {
			t.Helper()

			saysYes(t, h, strings.Repeat("0", confirmWordLen))
			time.Sleep(confirmWait)
		}, false, true},
		"a yes to one over": {func(t *testing.T, h *hub, _ *fakeCaller, v *viewer, ask string) {
			t.Helper()

			time.Sleep(confirmHolds)
			synctest.Wait()
			askedAgain(t, v, ask)
			saysYes(t, h, ask)
			time.Sleep(confirmWait)
		}, false, true},
		"its view ended": {func(_ *testing.T, h *hub, _ *fakeCaller, v *viewer, _ string) { h.leave(v) }, false, false},
		"its view ended, and yes": {func(t *testing.T, h *hub, _ *fakeCaller, v *viewer, ask string) {
			t.Helper()
			h.leave(v)
			saysYes(t, h, ask)
		}, false, false},
		"another took the input": {func(_ *testing.T, h *hub, _ *fakeCaller, _ *viewer, _ string) { _, _ = h.join(true) }, false, false},
		"another took it as the yes came": {func(t *testing.T, h *hub, f *fakeCaller, v *viewer, ask string) {
			t.Helper()

			// THE YES IS READ, AND THE WRITE'S TURN COMES AFTER.
			f.mu.Lock()
			f.before = func(method string) {
				if method == "Fetch.continueWithAuth" {
					v.act.stop()
				}
			}
			f.mu.Unlock()
			saysYes(t, h, ask)
		}, false, false},
		"its write waited past the yes, and then no answer": {func(t *testing.T, h *hub, f *fakeCaller, v *viewer, ask string) {
			t.Helper()
			f.waits(confirmHolds)
			saysYes(t, h, ask)
			time.Sleep(confirmHolds)
			synctest.Wait()
			askedAgain(t, v, ask)
			// ITS CANCELLATION waits as long.
			time.Sleep(confirmWait)
		}, false, true},
		"its write always waited past the yes": {func(t *testing.T, h *hub, f *fakeCaller, v *viewer, ask string) {
			t.Helper()
			f.waits(confirmHolds)

			for asked := 1; ; asked++ {
				saysYes(t, h, ask)
				time.Sleep(confirmHolds)
				synctest.Wait()

				next := askedToConfirm(t, v)
				if next == "" {
					if asked != 3 {
						t.Errorf("the edge was asked %d times, want 3", asked)
					}

					time.Sleep(confirmHolds)

					return
				}

				ask = next
			}
		}, false, true},
	} {
		for _, frame := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a frame's %v", name, frame), func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					h, f, v := confirmHub(t, frame)

					ask := askedToConfirm(t, v)
					if ask == "" || f.gave() {
						t.Fatalf("asked %q, and given before it was answered: %v", ask, f.gave())
					}

					c.then(t, h, f, v, ask)
					synctest.Wait()

					if f.gave() != c.given {
						t.Fatalf("given to the site: %v, want %v", !c.given, c.given)
					}

					if c.given {
						return
					}

					// THE SIGN-IN IS STILL TO BE ANSWERED, by whoever holds the input then, and says why.
					if !frame {
						h.frameCommitted("S1", "T1", true, signInPageAt, "L401")
					}

					f.mu.Lock()
					f.before = nil
					f.mu.Unlock()

					next, _ := h.join(true)

					got := toldDialogTo(t, next)
					if !strings.Contains(got, `"type":"signin"`) || strings.Contains(got, `"stopped":true`) != c.stopped {
						t.Errorf("the next to hold the input was told %q, want it stopped: %v", got, c.stopped)
					}
				})
			})
		}
	}
}

// ONE YES GIVES ONE PASSWORD: the next is asked about anew, by another word.
func TestAYesIsForOnePassword(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := confirmHub(t, true)

		first := askedToConfirm(t, v)
		time.Sleep(confirmWait)
		synctest.Wait()

		var told struct {
			Dialog struct {
				ID int `json:"id"`
			} `json:"dialog"`
		}
		if err := json.Unmarshal([]byte(toldDialogTo(t, v)), &told); err != nil || told.Dialog.ID == 1 {
			t.Fatalf("asked again as %+v (%v), want under another number", told, err)
		}

		go h.answerDialog(t.Context(), v, signInAnswer(told.Dialog.ID, true, "u", "hunter2"))
		synctest.Wait()

		second := askedToConfirm(t, v)
		if second == "" || second == first {
			t.Fatalf("asked %q after %q", second, first)
		}

		saysYes(t, h, first)

		if f.gave() {
			t.Fatal("given on the yes to an earlier question")
		}

		// SAID TWICE, the second says nothing.
		h.questions.yes(second)
		saysYes(t, h, second)

		if !f.gave() {
			t.Error("not given on its own yes")
		}

		if len(h.questions.open) != 0 {
			t.Errorf("%d questions are kept once they are over", len(h.questions.open))
		}
	})
}

// WHAT CARRIES NO PASSWORD IS ASKED ABOUT BY NOBODY, nor is any of a viewer whose edge does not answer.
func TestOnlyAPasswordOfAnAnsweringEdgesViewerIsAskedAbout(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		confirms, accept bool
	}{"declined": {true, false}, "an edge that does not answer": {false, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, f, v := signInHub(t)
				v.confirms = c.confirms
				signInAsked(t, h, v, true)

				before := len(f.of("Fetch.continueWithAuth"))

				ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				defer cancel()

				h.answerDialog(ctx, v, signInAnswer(1, c.accept, "u", "hunter2"))

				if n := askedToConfirm(t, v); n != "" || len(f.of("Fetch.continueWithAuth")) != before+1 {
					t.Errorf("asked %q, and answered %d times", n, len(f.of("Fetch.continueWithAuth"))-before)
				}
			})
		})
	}
}

// AN ANSWER IS READ ONLY WHOLE, AS ITSELF AND IN ITS TIME, on whichever place it came to, and what is none
// is closed and answers nothing: one that says nothing, or stops halfway, for no longer than a yes counts.
func TestOnlyAWholeAnswerIsOne(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		sent func(word string) []byte
		// yes is whether it answers the question, and view whether a connection in a view's place is a view's.
		yes, view bool
	}{
		"whole": {func(w string) []byte {
			return slices.Concat(frameBytes(kindHold, nil), frameBytes(kindConfirmed, []byte(w)))
		}, true, false},
		"with no hold before it": {func(w string) []byte { return frameBytes(kindConfirmed, []byte(w)) }, true, false},
		"cut short": {func(w string) []byte {
			b := slices.Concat(frameBytes(kindHold, nil), frameBytes(kindConfirmed, []byte(w)))

			return b[:len(b)-1]
		}, false, false},
		"too short":     {func(w string) []byte { return frameBytes(kindConfirmed, []byte(w[1:])) }, false, false},
		"too long":      {func(w string) []byte { return frameBytes(kindConfirmed, []byte(w+"0")) }, false, false},
		"nothing":       {func(string) []byte { return nil }, false, true},
		"half a hold":   {func(string) []byte { return frameBytes(kindHold, nil)[:3] }, false, false},
		"a hold alone":  {func(string) []byte { return frameBytes(kindHold, nil) }, false, false},
		"a view's join": {func(string) []byte { return frameBytes(kindJoin, nil) }, false, true},
		"a view's join, and then a yes": {func(w string) []byte {
			return slices.Concat(frameBytes(kindJoin, nil), frameBytes(kindConfirmed, []byte(w)))
		}, false, true},
	} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, past the views' places %v", name, late), func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					h, ctx := startedHub(t, &fakeCaller{})
					h.addPage("S1", "T1", "", "")

					holder, _ := h.join(true)

					word, yes, _, err := h.questions.ask()
					if err != nil {
						t.Fatal(err)
					}

					places := &inputPlaces{}
					if late {
						places.views = maxInputViewers + pendingViewers
					}

					node, guest := net.Pipe()
					defer node.Close()

					place := places.take()
					over := make(chan struct{})

					go func() {
						defer close(over)

						serveInput(ctx, guest, h, place, quiet())
					}()
					go func() { _, _ = io.Copy(io.Discard, node) }() //nolint:errcheck // what a view is told is not looked at

					if sent := c.sent(word); sent != nil {
						// WHAT IS CLOSED BEFORE ALL OF IT WAS READ is written no further.
						if _, err := node.Write(sent); err != nil && !errors.Is(err, io.ErrClosedPipe) {
							t.Fatal(err)
						}
					}

					time.Sleep(AdmitWait)
					synctest.Wait()

					h.mu.Lock()
					took := h.holder != holder
					h.mu.Unlock()

					if want := c.view && !late; took != want {
						t.Errorf("it took the input: %v, want %v", took, want)
					}

					said := false

					select {
					case <-yes:
						said = true
					default:
					}

					if said != c.yes {
						t.Errorf("the question was answered: %v, want %v", said, c.yes)
					}

					// A VIEW'S PLACE MAY WAIT for the edge's word as long as it takes.
					select {
					case <-over:
					default:
						if late || c.yes {
							t.Error("the connection is still served")
						}
					}
				})
			})
		}
	}
}

// VIEWS NEVER LEAVE AN ANSWER WITHOUT A PLACE, NOR ANSWERS A VIEW: each has its own, an answer's being its
// own from its first byte, and each is given back.
func TestAnswersAndViewsHavePlacesOfTheirOwn(t *testing.T) {
	t.Parallel()

	const views = maxInputViewers + pendingViewers

	p := &inputPlaces{}
	held := make([]*inputPlace, 0, views+maxAnswers)

	for i := range views + maxAnswers {
		place := p.take()
		if place == nil || place.answer != (i >= views) {
			t.Fatalf("connection %d was given %+v", i, place)
		}

		held = append(held, place)
	}

	if p.take() != nil {
		t.Fatal("a connection past every place was given one")
	}

	if held[0].answers() {
		t.Error("an answer past the answers' places was given one")
	}

	held[views].leave()

	if !held[0].answers() || p.views != views-1 || p.answers != maxAnswers {
		t.Errorf("an answer in a view's place left %d views and %d answers", p.views, p.answers)
	}

	if view := p.take(); view == nil || view.answer {
		t.Errorf("the view's place it left was given as %+v", view)
	} else {
		view.leave()
	}

	for i, place := range held {
		if i != views {
			place.leave()
		}
	}

	if p.views != 0 || p.answers != 0 {
		t.Errorf("left %d views and %d answers, want none", p.views, p.answers)
	}
}

// THE PORT ITSELF GIVES AN ANSWER ITS PLACE while every view's is taken by connections that say nothing.
func TestAnAnswerIsReadWhileTheInputPortIsFull(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx := startedHub(t, &fakeCaller{})
		ctx, stop := context.WithCancel(ctx)

		l := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
		served := make(chan struct{})

		go func() {
			defer close(served)

			_ = serveLive(ctx, l, func() *hub { return h }, true, quiet()) //nolint:errcheck // it ends with ctx
		}()

		dial := func(b []byte) net.Conn {
			node, guest := net.Pipe()
			l.conns <- guest

			if _, err := node.Write(b); err != nil {
				t.Fatal(err)
			}

			return node
		}

		var idle []net.Conn

		for range maxInputViewers + pendingViewers {
			idle = append(idle, dial(frameBytes(kindHold, nil)))
		}

		defer func() {
			for _, conn := range idle {
				_ = conn.Close()
			}
		}()

		word, yes, _, err := h.questions.ask()
		if err != nil {
			t.Fatal(err)
		}

		defer dial(slices.Concat(frameBytes(kindHold, nil), frameBytes(kindConfirmed, []byte(word)))).Close()

		select {
		case <-yes:
		case <-time.After(time.Minute):
			t.Error("the answer was not read")
		}

		stop()
		<-served
	})
}

// WHAT MUST ARRIVE GOES BEFORE ANY PICTURE, a question among it, which a slow link would bring too late.
func TestAQuestionGoesBeforeAPicture(t *testing.T) {
	t.Parallel()

	// OFTEN, since what is ready together is taken in no order.
	for range 32 {
		v := newViewer(true)
		v.frame <- frameBytes(kindFrame, nil)
		v.focus <- frameBytes(kindFocus, nil)
		v.sendCtrl(frameBytes(kindConfirm, nil))
		v.sendCtrl(frameBytes(kindEnded, nil))

		edge, engine := net.Pipe()

		go func() {
			writeViewer(engine, v)

			_ = engine.Close()
		}()

		got, err := io.ReadAll(edge)
		if want := append(frameBytes(kindConfirm, nil), frameBytes(kindEnded, nil)...); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("wrote %q, %v, want the question and then the end", got, err)
		}
	}
}

// NO PICTURE JOINS THOSE A SLOW LINK STILL CARRIES while a question is open, or each question asked again
// would stand behind as many as the last. A PERSON'S PICTURE IS NEVER STILL FOR LONG either: the newest goes
// after pictureHeld and then one every pictureEvery, and each as it comes once the question is over, whether
// by a yes or by its end.
func TestPicturesAreFewWhileAQuestionIsOpen(t *testing.T) {
	t.Parallel()

	for name, yes := range map[string]bool{"a yes": true, "its viewer over": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, _, v := confirmHub(t, false)
				sent := writes(t, v)

				picture := func(p string) {
					h.mu.Lock()
					latest(v.frame, frameBytes(kindFrame, []byte(p)))
					h.mu.Unlock()
					synctest.Wait()
				}

				want := func(when string, want ...string) {
					t.Helper()
					synctest.Wait()

					if got, _ := sent(); !slices.Equal(got, want) {
						t.Fatalf("wrote pictures %q %s, want %q", got, when, want)
					}
				}

				picture("one")
				time.Sleep(pictureHeld - time.Millisecond)
				picture("two")
				want("while they are held")
				time.Sleep(time.Millisecond)
				want("once they were held long enough", "two")

				picture("three")
				time.Sleep(pictureEvery - time.Millisecond)
				picture("four")
				want("within a second of the last", "two")
				time.Sleep(time.Millisecond)
				want("a second after the last", "two", "four")

				picture("five")
				want("at once after it", "two", "four")

				_, words := sent()
				if len(words) != 2 {
					t.Fatalf("asked %d times, want twice", len(words))
				}

				// OVER BEFORE THE NEXT IS DUE, so what sends the picture is the question's end.
				if yes {
					saysYes(t, h, words[1])
				} else {
					v.act.stop()
				}

				want("once it was over", "two", "four", "five")
				picture("six")
				want("after it", "two", "four", "five", "six")
			})
		})
	}
}

// writes has v's writer write to an edge that reads all of it, and answers the pictures and the questions'
// words written so far.
func writes(t *testing.T, v *viewer) func() (pictures, words []string) {
	t.Helper()

	edge, engine := net.Pipe()

	return writesTo(t, v, edge, engine)
}

func writesTo(t *testing.T, v *viewer, edge, engine net.Conn) func() (pictures, words []string) {
	t.Helper()

	var (
		mu             sync.Mutex
		pictures, asks []string
	)

	go func() {
		for {
			kind, payload, err := readLiveFrame(edge, maxViewerFrame)
			if err != nil {
				return
			}

			mu.Lock()

			switch kind {
			case kindFrame:
				pictures = append(pictures, string(payload))
			case kindConfirm:
				asks = append(asks, string(payload))
			}
			mu.Unlock()
		}
	}()

	over := make(chan struct{})

	go func() {
		defer close(over)

		writeViewer(engine, v)
	}()

	t.Cleanup(func() {
		v.end()
		<-over

		_ = engine.Close()
		_ = edge.Close()
	})

	synctest.Wait()

	return func() ([]string, []string) {
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(pictures), slices.Clone(asks)
	}
}

// ONE OF TWO PASSWORDS OVER leaves the pictures held for the other, and a writer that waited for a picture
// as the first was asked about holds them too.
func TestPicturesAreHeldUntilTheLastPasswordIsOver(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		v := newViewer(true)
		sent := writes(t, v)

		want := func(when string, want ...string) {
			t.Helper()

			if got, _ := sent(); !slices.Equal(got, want) {
				t.Fatalf("wrote pictures %q %s, want %q", got, when, want)
			}
		}

		first, second := v.holdPictures(), v.holdPictures()
		v.sendCtrl(frameBytes(kindConfirm, nil))
		synctest.Wait()
		latest(v.frame, frameBytes(kindFrame, []byte("one")))
		first()
		want("while the second was asked about")
		second()
		want("once both were over", "one")

		// THE NEXT PASSWORD HOLDS THEM ANEW, however long ago the last was.
		time.Sleep(time.Minute)

		third := v.holdPictures()
		defer third()

		v.sendCtrl(frameBytes(kindConfirm, nil))
		synctest.Wait()
		latest(v.frame, frameBytes(kindFrame, []byte("two")))
		time.Sleep(pictureHeld - time.Millisecond)
		want("while a third was asked about", "one")
		time.Sleep(time.Millisecond)
		want("once it was held long enough", "one", "two")
	})
}

// slowPipe is a connection whose next write waits until it is let go.
type slowPipe struct {
	net.Conn
	held chan struct{}
}

func (s *slowPipe) Write(b []byte) (int, error) {
	<-s.held

	return s.Conn.Write(b)
}

// A PASSWORD ASKED ABOUT WHILE A WRITE GOES ON holds the pictures for its own time, though the last was over
// and it begun in that write.
func TestAPasswordAskedAboutInAWriteHoldsPicturesAnew(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		v := newViewer(true)
		edge, engine := net.Pipe()
		slow := &slowPipe{Conn: engine, held: make(chan struct{}, 8)}
		sent := writesTo(t, v, edge, slow)

		first := v.holdPictures()

		slow.held <- struct{}{}
		v.sendCtrl(frameBytes(kindConfirm, nil))
		synctest.Wait()
		v.sendCtrl(frameBytes(kindConfirm, nil))
		synctest.Wait()
		time.Sleep(pictureHeld + time.Second)
		first()

		second := v.holdPictures()
		defer second()

		latest(v.frame, frameBytes(kindFrame, []byte("one")))
		close(slow.held)

		if got, _ := sent(); len(got) != 0 {
			t.Fatalf("wrote pictures %q as the second was asked about", got)
		}

		time.Sleep(pictureHeld)

		if got, _ := sent(); len(got) != 1 {
			t.Fatalf("wrote pictures %q once it was held long enough, want one", got)
		}
	})
}

// A QUESTION WAITS FOR NO PICTURE'S CONFIRMATION, and a picture held for a password still waits for one.
func TestAQuestionIsAskedOfAViewerThatOwesConfirmations(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, _, v := confirmHub(t, false)

		// ITS LINE IS FULL as it is asked: it confirmed one, and owes as many as it may.
		now := time.Now()
		v.confirmed.sends(now)
		v.confirmed.has(1, now)

		for v.confirmed.may() {
			v.confirmed.sends(now)
		}

		sent := writes(t, v)

		h.mu.Lock()
		latest(v.frame, frameBytes(kindFrame, []byte("one")))
		h.mu.Unlock()

		time.Sleep(pictureHeld + pictureEvery/2)

		if pictures, words := sent(); len(pictures) != 0 || len(words) != 2 {
			t.Fatalf("wrote pictures %q and asked %d times of a viewer that owes, want none and twice", pictures, len(words))
		}

		v.confirmed.has(2, time.Now())

		if pictures, _ := sent(); !slices.Equal(pictures, []string{"one"}) {
			t.Fatalf("wrote pictures %q once it confirmed one, want the one held", pictures)
		}

		time.Sleep(confirmWait)

		if _, words := sent(); len(words) != 3 || isDone(v) {
			t.Errorf("asked %d times in all, want 3, and its viewer ended: %t", len(words), isDone(v))
		}
	})
}

// THEY STAY HELD BETWEEN A YES AND THE NEXT QUESTION, asked where the write's turn came too late for it.
func TestPicturesAreHeldWhileAWriteWaitsForItsTurn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, f, v := confirmHub(t, false)
		sent := writes(t, v)
		f.waits(confirmHolds)

		_, words := sent()
		if len(words) != 1 {
			t.Fatalf("asked %d times, want once", len(words))
		}

		saysYes(t, h, words[0])
		h.mu.Lock()
		latest(v.frame, frameBytes(kindFrame, []byte("one")))
		h.mu.Unlock()
		time.Sleep(confirmHolds - time.Millisecond)

		if got, _ := sent(); len(got) != 0 {
			t.Fatalf("wrote pictures %q while its write waited", got)
		}

		time.Sleep(2 * time.Millisecond)

		if _, words = sent(); len(words) != 2 {
			t.Fatalf("asked %d times, want again", len(words))
		}

		f.waits(0)
		v.end()
		time.Sleep(confirmWait)
	})
}

// AN ENGINE ASKS WHAT THE EDGE ALLOWS (its TestTheEdgeAllowsWhatAnEngineAsks), and no more.
func TestAnEngineAsksWhatTheEdgeAllows(t *testing.T) {
	t.Parallel()

	if confirmHolds != 2*time.Second || confirmWait > 3*confirmHolds {
		t.Errorf("a yes counts for %v of %v, want 2s and three questions at most", confirmHolds, confirmWait)
	}
}

// AN ANSWER IN A VIEW'S PLACE is let go at once while the answers' own are taken, and keeps none of a view's.
func TestAnAnswerWithNoPlaceIsLetGo(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx := startedHub(t, &fakeCaller{})
		places := &inputPlaces{answers: maxAnswers}
		node, guest := net.Pipe()
		over := make(chan struct{})

		word, yes, _, err := h.questions.ask()
		if err != nil {
			t.Fatal(err)
		}

		go func() {
			defer close(over)

			serveInput(ctx, guest, h, places.take(), quiet())
		}()

		// It says that it is an answer, and nothing more yet.
		if _, err := node.Write(slices.Concat(frameBytes(kindHold, nil), []byte{kindConfirmed})); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()

		select {
		case <-over:
		default:
			t.Error("it was waited for")
		}

		_ = node.Close()

		<-over

		select {
		case <-yes:
			t.Error(word, "was answered")
		default:
		}
	})
}

// pipeListener accepts the connections it is handed.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })

	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{} }

// ONLY AN EDGE THAT SAYS SO IS ONE THAT ANSWERS, as it joins its viewer and never later.
func TestAnEdgeSaysThatItAnswersAsItJoins(t *testing.T) {
	t.Parallel()

	for payload, want := range map[string]bool{
		`{"confirms":true}`: true, `{"confirms":true,"later":1}`: true, `{"confirms":false}`: false, `{}`: false, ``: false, `x`: false,
	} {
		node, guest := net.Pipe()

		go func() {
			_, _ = node.Write(slices.Concat(frameBytes(kindHold, nil), frameBytes(kindJoin, []byte(payload)))) //nolint:errcheck // what is read says
		}()

		come := admitted(guest, (&inputPlaces{}).take())
		if come == nil || come.answer || come.confirms != want {
			t.Errorf("a join of %q was read as %+v, want it to answer: %v", payload, come, want)
		}

		_ = node.Close()
	}
}
