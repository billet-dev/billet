package guestbrowser

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeChrome is the other end of a cdpConn: it reads the commands the engine writes and
// writes what a test tells it to.
type fakeChrome struct {
	conn     *cdpConn
	commands chan map[string]any
	out      *io.PipeWriter
	in       *io.PipeReader
}

func newFakeChrome(t *testing.T) *fakeChrome {
	t.Helper()

	outR, outW := io.Pipe()
	inR, inW := io.Pipe()

	f := &fakeChrome{conn: newCDP(outR, inW), commands: make(chan map[string]any, 64), out: outW, in: inR}

	go func() {
		br := bufio.NewReader(inR)

		for {
			msg, err := readNUL(br, maxCDPMessage)
			if err != nil {
				close(f.commands)

				return
			}

			var m map[string]any
			if json.Unmarshal(msg, &m) == nil {
				f.commands <- m
			}
		}
	}()

	t.Cleanup(func() {
		_ = outW.Close()
		_ = f.conn.Close()
	})

	return f
}

func (f *fakeChrome) write(t *testing.T, msg string) {
	t.Helper()

	if _, err := io.WriteString(f.out, msg+"\x00"); err != nil {
		t.Fatalf("the fake could not write: %v", err)
	}
}

func (f *fakeChrome) next(t *testing.T) map[string]any {
	t.Helper()

	select {
	case m, ok := <-f.commands:
		if !ok {
			t.Fatal("the engine's pipe closed")
		}

		return m
	case <-time.After(10 * time.Second):
		t.Fatal("no command arrived")

		return nil
	}
}

// A REPLY IS MATCHED BY ITS ID, in whatever order Chrome answers.
func TestCallsAreAnsweredByTheirOwnReplies(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)

	type answer struct {
		v   struct{ Product string }
		err error
	}

	first, second := make(chan answer, 1), make(chan answer, 1)

	go func() {
		var a answer
		a.err = f.conn.Call(t.Context(), "", "Browser.getVersion", nil, &a.v)
		first <- a
	}()

	one := f.next(t)

	go func() {
		var a answer
		a.err = f.conn.Call(t.Context(), "S1", "Page.enable", map[string]any{}, &a.v)
		second <- a
	}()

	two := f.next(t)

	if two["sessionId"] != "S1" || one["method"] != "Browser.getVersion" {
		t.Fatalf("commands: %v then %v", one, two)
	}

	// ANSWERED IN THE OTHER ORDER.
	f.write(t, `{"id":`+jsonNum(two["id"])+`,"result":{"Product":"second"}}`)
	f.write(t, `{"id":`+jsonNum(one["id"])+`,"result":{"Product":"first"}}`)

	if a := <-first; a.err != nil || a.v.Product != "first" {
		t.Errorf("first call: %+v", a)
	}

	if a := <-second; a.err != nil || a.v.Product != "second" {
		t.Errorf("second call: %+v", a)
	}
}

func jsonNum(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}

	return string(b)
}

// A REFUSAL NAMES THE METHOD AND CHROME'S CODE, never its message, which can carry what a
// page put there.
func TestARefusalNeverQuotesChromesMessage(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)
	done := make(chan error, 1)

	go func() { done <- f.conn.Call(t.Context(), "S", "Runtime.evaluate", nil, nil) }()

	m := f.next(t)
	f.write(t, `{"id":`+jsonNum(m["id"])+`,"error":{"code":-32000,"message":"page secret hunter2"}}`)

	err := <-done
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "-32000") ||
		!errors.Is(err, errCDPRefused) {
		t.Errorf("Call = %v, want a refusal naming the code and not the message", err)
	}
}

func TestEventsArriveInOrderWithTheirSession(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)

	f.write(t, `{"method":"Target.attachedToTarget","params":{"n":1}}`)
	f.write(t, `{"method":"Page.screencastFrame","sessionId":"S2","params":{"n":2}}`)

	for i, want := range []cdpEvent{{Method: "Target.attachedToTarget"}, {Method: "Page.screencastFrame", Session: "S2"}} {
		select {
		case ev := <-f.conn.Events():
			if ev.Method != want.Method || ev.Session != want.Session {
				t.Errorf("event %d: %+v, want %+v", i, ev, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("event %d never arrived", i)
		}
	}
}

// A LIFECYCLE EVENT IS TOLD AS IT IS READ AND NEVER QUEUED (#2191): the read hook sees it in its
// place, and the events loop is handed only what it acts on.
func TestALifecycleEventIsToldAsReadAndNeverQueued(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)

	told := make(chan string, 4)
	f.conn.tellOnRead(func(ev *cdpEvent) { told <- ev.Method })

	f.write(t, `{"method":"Page.lifecycleEvent","sessionId":"S1","params":{"name":"firstPaint"}}`)
	f.write(t, `{"method":"Page.screencastFrame","sessionId":"S1","params":{"n":1}}`)

	select {
	case ev := <-f.conn.Events():
		if ev.Method != "Page.screencastFrame" {
			t.Errorf("the events loop was handed %s first, want the frame: a lifecycle event is not its", ev.Method)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no event arrived")
	}

	for _, want := range []string{"Page.lifecycleEvent", "Page.screencastFrame"} {
		select {
		case got := <-told:
			if got != want {
				t.Errorf("the read hook was told %s, want %s", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the read hook was never told %s", want)
		}
	}
}

// A CALL WAITING WHEN CHROME GOES IS ENDED, and so is every call after.
func TestCallsEndWhenChromeGoes(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)
	done := make(chan error, 1)

	go func() { done <- f.conn.Call(t.Context(), "", "Browser.close", nil, nil) }()

	f.next(t)

	if err := f.out.Close(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; !errors.Is(err, errCDPClosed) {
		t.Errorf("a waiting call: %v, want errCDPClosed", err)
	}

	<-f.conn.Done()

	if err := f.conn.Call(t.Context(), "", "Browser.getVersion", nil, nil); !errors.Is(err, errCDPClosed) {
		t.Errorf("a call after: %v, want errCDPClosed", err)
	}

	if _, open := <-f.conn.Events(); open {
		t.Error("the events stayed open")
	}
}

func TestACallEndsWithItsContext(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- f.conn.Call(ctx, "", "Browser.getVersion", nil, nil) }()

	f.next(t)
	cancel()

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Call = %v, want context.Canceled", err)
	}
}

// A CHROME THAT STOPPED READING ITS PIPE DOES NOT HOLD A CALL FOR EVER: the write is
// bounded by the call's deadline, and the connection is closed behind it.
func TestACallToAChromeThatStoppedReadingEnds(t *testing.T) {
	t.Parallel()

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = outW.Close()
		_ = inR.Close()
	})

	c := newCDP(outR, inW)

	// A DEADLINE THE WRITE BEGINS WELL INSIDE, however loaded the machine: one that passed
	// before the write began would rightly send nothing and leave the connection open.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)

	// LARGER THAN A PIPE HOLDS, which nothing reads.
	go func() {
		done <- c.Call(ctx, "", "Runtime.evaluate", map[string]string{"x": strings.Repeat("a", 1<<20)}, nil)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, errCDPClosed) {
			t.Fatalf("Call = %v, want errCDPClosed: the write was not cut short in the pipe", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a write nobody reads held the call")
	}

	// HALF A MESSAGE IN THE PIPE ENDS THE CONNECTION, whatever the next call would do.
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()

	if !closed {
		t.Fatal("a write cut short in the pipe left the connection open")
	}

	// AND A CALL AFTER IS REFUSED AT ONCE, never written: bounded all the same, so a
	// connection left open fails here by name rather than waiting on a reply.
	after, cancelAfter := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelAfter()

	began := time.Now()

	if err := c.Call(after, "", "Browser.getVersion", nil, nil); !errors.Is(err, errCDPClosed) || time.Since(began) > time.Second {
		t.Errorf("a call after a write cut short in the pipe: %v after %v, want errCDPClosed at once", err, time.Since(began))
	}
}

// cutPipe is Chrome's input that takes the first part of the first command given it, once let, and
// everything after.
type cutPipe struct {
	begun, let chan struct{}
	writes     atomic.Int32
	noDeadline error
}

func (p *cutPipe) Write(b []byte) (int, error) {
	if p.writes.Add(1) > 1 {
		return len(b), nil
	}

	close(p.begun)
	<-p.let

	return 3, os.ErrDeadlineExceeded
}

func (p *cutPipe) SetWriteDeadline(time.Time) error { return p.noDeadline }
func (p *cutPipe) Close() error                     { return nil }

// A CALL WAITING BEHIND A WRITE CUT SHORT ADDS NOTHING TO HALF A MESSAGE: it found the connection
// open as it came, and is refused in its turn, before its own check is asked.
func TestACallWaitingBehindACutWriteIsNotWritten(t *testing.T) {
	t.Parallel()

	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = outW.Close() })

	in := &cutPipe{begun: make(chan struct{}), let: make(chan struct{})}
	c := newCDP(outR, in)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)

	defer cancel()

	first, second := make(chan error, 1), make(chan error, 1)

	go func() { first <- c.Call(ctx, "", "Browser.getVersion", nil, nil) }()

	select {
	case <-in.begun:
	case <-ctx.Done():
		t.Fatal("the first call never wrote")
	}

	var asked atomic.Bool

	go func() {
		second <- c.CallIf(ctx, while(func() bool {
			asked.Store(true)

			return true
		}), "S1", "Input.insertText", map[string]any{"text": "late"}, nil)
	}()

	// ITS WAIT FOR A REPLY IS THERE once it found the connection open, before it waits for its turn.
	for waiting := 0; waiting < 2; {
		c.mu.Lock()
		waiting = len(c.waits)
		c.mu.Unlock()

		if ctx.Err() != nil {
			t.Fatal("the second call never came to wait")
		}

		runtime.Gosched()
	}

	close(in.let)

	if err := <-first; !errors.Is(err, errCDPClosed) {
		t.Errorf("the call cut short = %v, want errCDPClosed", err)
	}

	if err := <-second; !errors.Is(err, errCDPClosed) {
		t.Errorf("the call behind it = %v, want errCDPClosed", err)
	}

	if n := in.writes.Load(); n != 1 {
		t.Errorf("%d writes reached the pipe, want the one cut short alone", n)
	}

	if asked.Load() {
		t.Error("the call behind it was asked whether it still held, as if it would be written")
	}
}

// A CONNECTION CUT SHORT IS CLOSED BEFORE THE TURN IS GIVEN UP: held from being marked closed, the
// call keeps its turn.
func TestACutWriteKeepsItsTurnUntilTheConnectionIsClosed(t *testing.T) {
	t.Parallel()

	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = outW.Close() })

	in := &cutPipe{begun: make(chan struct{}), let: make(chan struct{})}
	c := newCDP(outR, in)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)

	defer cancel()

	done := make(chan error, 1)

	go func() { done <- c.Call(ctx, "", "Browser.getVersion", nil, nil) }()

	select {
	case <-in.begun:
	case <-ctx.Done():
		t.Fatal("the call never wrote")
	}

	c.mu.Lock()
	close(in.let)

	gaveUp := false

	for began := time.Now(); !gaveUp && time.Since(began) < 200*time.Millisecond; runtime.Gosched() {
		if gaveUp = c.wmu.TryLock(); gaveUp {
			c.wmu.Unlock()
		}
	}

	c.mu.Unlock()

	if err := <-done; !errors.Is(err, errCDPClosed) {
		t.Errorf("the call cut short = %v, want errCDPClosed", err)
	}

	if gaveUp {
		t.Error("the turn was given up with the connection not yet closed")
	}
}

// A WRITE NOTHING WOULD BOUND IS NOT BEGUN.
func TestACallWhosePipeTakesNoDeadlineIsNotWritten(t *testing.T) {
	t.Parallel()

	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = outW.Close() })

	in := &cutPipe{noDeadline: os.ErrNoDeadline}
	in.writes.Store(1)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if err := newCDP(outR, in).Call(ctx, "", "Browser.getVersion", nil, nil); !errors.Is(err, errCDPClosed) {
		t.Errorf("Call = %v, want errCDPClosed", err)
	}

	if n := in.writes.Load(); n != 1 {
		t.Errorf("%d commands were written with no bound", n-1)
	}
}

// A CALL WHOSE CONTEXT ENDED BEFORE IT WROTE NEVER WRITES, and leaves a healthy
// connection as it was.
func TestACallThatExpiredBeforeItsWriteLeavesTheConnection(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := f.conn.Call(ctx, "", "Browser.close", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("an expired call: %v, want context.Canceled", err)
	}

	done := make(chan error, 1)

	go func() { done <- f.conn.Call(t.Context(), "", "Browser.getVersion", nil, nil) }()

	m := f.next(t)
	if m["method"] != "Browser.getVersion" {
		t.Fatalf("the first command Chrome saw was %v, not the live one", m["method"])
	}

	f.write(t, `{"id":`+jsonNum(m["id"])+`,"result":{}}`)

	if err := <-done; err != nil {
		t.Errorf("a call after an expired one: %v", err)
	}
}

// A MESSAGE PAST THE BOUND ENDS THE CONNECTION rather than growing without one.
func TestAMessagePastTheBoundEndsTheConnection(t *testing.T) {
	t.Parallel()

	br := bufio.NewReaderSize(strings.NewReader(strings.Repeat("a", 100)+"\x00"), 16)

	if _, err := readNUL(br, 50); err == nil {
		t.Error("a message over the bound was read")
	}

	br = bufio.NewReaderSize(strings.NewReader(strings.Repeat("a", 50)+"\x00next\x00"), 16)

	msg, err := readNUL(br, 50)
	if err != nil || len(msg) != 50 {
		t.Errorf("a message at the bound: %d bytes, %v", len(msg), err)
	}

	if msg, err := readNUL(br, 50); err != nil || string(msg) != "next" {
		t.Errorf("the next message: %q, %v", msg, err)
	}
}

// WHAT THE ENGINE DOES NOT ACT ON IS DROPPED AS IT IS READ, and a result that does not
// decode is said without a word of it.
func TestUnreadEventsAreDroppedAndBadResultsNotQuoted(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)

	f.write(t, `{"method":"Runtime.consoleAPICalled","params":{"args":["page says hunter2"]}}`)
	f.write(t, `{"method":"Target.targetInfoChanged","params":{"n":1}}`)

	select {
	case ev := <-f.conn.Events():
		if ev.Method != "Target.targetInfoChanged" {
			t.Errorf("the first event delivered was %s, which the engine never reads", ev.Method)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no event was delivered")
	}

	done := make(chan error, 1)

	go func() {
		var out struct {
			N int8 `json:"n"`
		}

		done <- f.conn.Call(t.Context(), "", "Runtime.evaluate", nil, &out)
	}()

	cmd := f.next(t)
	f.write(t, `{"id":`+fmt.Sprint(cmd["id"])+`,"result":{"n":1234567}}`)

	select {
	case err := <-done:
		if !errors.Is(err, errCDPResult) || strings.Contains(err.Error(), "1234567") {
			t.Errorf("Call = %v, want errCDPResult without the value", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call was never answered")
	}
}

// A COMMAND WHOSE CHECK FAILS IN THE WRITER'S TURN IS NEVER WRITTEN, and one whose check
// holds is.
func TestACommandIsWrittenOnlyIfItsCheckHoldsInTheWritersTurn(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)

	if err := f.conn.CallIf(t.Context(), while(func() bool { return false }), "S1", "Input.insertText",
		map[string]any{"text": "stale"}, nil); !errors.Is(err, errCDPNotSent) {
		t.Fatalf("CallIf with a failed check = %v, want errCDPNotSent", err)
	}

	done := make(chan error, 1)

	go func() {
		done <- f.conn.CallIf(t.Context(), while(func() bool { return true }), "S1", "Input.insertText",
			map[string]any{"text": "fresh"}, nil)
	}()

	// THE FIRST COMMAND CHROME SEES IS THE ONE WHOSE CHECK HELD.
	cmd := f.next(t)

	params, ok := cmd["params"].(map[string]any)
	if !ok || params["text"] != "fresh" {
		t.Fatalf("the first command written carried %v, want the one whose check held", params["text"])
	}

	f.write(t, fmt.Sprintf(`{"id":%v,"result":{}}`, cmd["id"]))

	if err := <-done; err != nil {
		t.Errorf("CallIf with a check that held = %v", err)
	}
}

// WHAT THE ENGINE IS TOLD AS AN EVENT IS READ, IT IS TOLD BEFORE THE EVENT WAITS ITS TURN:
// with nothing taking the queue, each is still told, in order, and an event the engine
// does not act on is not.
func TestAnEventIsToldAsItIsRead(t *testing.T) {
	t.Parallel()

	f := newFakeChrome(t)

	told := make(chan string, 4)
	f.conn.tellOnRead(func(ev *cdpEvent) { told <- ev.Method })

	f.write(t, `{"method":"Runtime.consoleAPICalled","params":{}}`)
	f.write(t, `{"method":"Page.frameNavigated","sessionId":"S1","params":{"frame":{"id":"F1"}}}`)
	f.write(t, `{"method":"Target.targetInfoChanged","params":{"targetInfo":{"targetId":"T1"}}}`)

	for _, want := range []string{"Page.frameNavigated", "Target.targetInfoChanged"} {
		select {
		case got := <-told:
			if got != want {
				t.Errorf("told %s, want %s", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s was not told as it was read", want)
		}
	}
}

// answersThenEnds is a pipe on which each command is answered with a refusal and its caller's context then ended, both
// before the write returns.
type answersThenEnds struct {
	io.WriteCloser

	conn *cdpConn
	end  context.CancelFunc
}

func (w *answersThenEnds) Write(b []byte) (int, error) {
	w.conn.mu.Lock()
	defer w.conn.mu.Unlock()

	for id, wait := range w.conn.waits {
		delete(w.conn.waits, id)
		wait <- cdpReply{failed: true, code: -32602}
	}

	w.end()

	return len(b), nil
}

// AN ANSWER THAT CAME BEFORE ITS WAIT ENDED IS THE CALL'S, however the two are found: a dialog opened as Chrome refused a
// touch hides no refusal (#2504).
func TestAnAnswerAlreadyHereIsNotLostToTheWaitsEnd(t *testing.T) {
	t.Parallel()

	for range 64 {
		ctx, end := context.WithCancel(t.Context())
		c := &cdpConn{waits: map[int64]chan cdpReply{}}
		c.w = &answersThenEnds{conn: c, end: end}

		if err := c.Call(ctx, "S", "Input.dispatchTouchEvent", nil, nil); !errors.Is(err, errCDPRefused) {
			t.Fatalf("Call = %v, want Chrome's refusal", err)
		}
	}
}
