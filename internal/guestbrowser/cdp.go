package guestbrowser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// The bounds of the engine's own CDP connection. A screencast frame is the largest
// thing on it, a JPEG of at most maxEngineFrame bytes in base64. The queue is short:
// an event past it waits in Chrome's pipe, not in the engine's memory.
const (
	maxCDPMessage = 24 << 20
	cdpEventQueue = 32
	// cdpWriteBound bounds a command's write when its context has no deadline.
	cdpWriteBound = 10 * time.Second
)

// errCDPClosed is a call on a connection whose Chrome has gone, or whose pipe takes no bounded write.
var errCDPClosed = errors.New("guestbrowser: the browser's CDP connection has closed")

// errCDPResult is a result that did not decode. It says nothing of the result, which a
// page wrote.
var errCDPResult = errors.New("guestbrowser: a CDP result did not decode")

// engineEvents are the events the engine acts on; every other is dropped as it is
// read, so what a page makes Chrome say about it costs the engine nothing.
var engineEvents = map[string]bool{
	"Target.attachedToTarget":   true,
	"Target.detachedFromTarget": true,
	"Target.targetDestroyed":    true,
	"Target.targetInfoChanged":  true,
	"Page.screencastFrame":      true,
	"Page.frameNavigated":       true,
	// A recording launch's network events (#1587), which only its Network.enable makes
	// Chrome send.
	"Network.requestWillBeSent": true,
	"Network.responseReceived":  true,
	"Network.loadingFailed":     true,
	"Network.loadingFinished":   true,
	// A WebSocket's, which Chrome never says as a request (#1587).
	"Network.webSocketCreated":                   true,
	"Network.webSocketHandshakeResponseReceived": true,
	"Network.webSocketClosed":                    true,
}

// hookEvents are the events the engine reads only as they are read (tellOnRead), never queued: a
// page's lifecycle, whose first paint releases its held frame (#2191), and whose every other event
// costs the engine its decoding alone.
var hookEvents = map[string]bool{
	"Page.lifecycleEvent": true,
	// A page's script's dialogs (#2452).
	"Page.javascriptDialogOpening": true,
	"Page.javascriptDialogClosed":  true,
	// A page's HTTP sign-ins (#2452), and a frame gone, whose sign-in goes with it, or one that loads no more.
	"Fetch.requestPaused":      true,
	"Fetch.authRequired":       true,
	"Page.frameDetached":       true,
	"Page.frameStoppedLoading": true,
	// What a frame moves to, by the loader its commit names.
	"Page.frameStartedNavigating": true,
	// Chrome's windows about accounts (#2452).
	"FedCm.dialogShown":  true,
	"FedCm.dialogClosed": true,
}

// cdpCaller is what the engine asks Chrome through: a command in a session ("" is the
// browser's), decoded into result; and one sent only under a commit that holds when it is
// written, in the writer's turn, so nothing that changed while it waited to be written is
// overtaken.
type cdpCaller interface {
	Call(ctx context.Context, session, method string, params, result any) error
	CallIf(ctx context.Context, w *commit, session, method string, params, result any) error
}

// errCDPRefused is a command Chrome answered with a refusal, and did not act on.
var errCDPRefused = errors.New("refused")

// errCDPNotSent is a command not written because what it was for no longer held.
var errCDPNotSent = errors.New("guestbrowser: a CDP command was not sent: what it was for had changed")

// cdpEvent is one event: the session it came on ("" for the browser's), its method and
// its parameters, undecoded.
type cdpEvent struct {
	Session string
	Method  string
	Params  json.RawMessage
	// Frame is what the engine stamped the event with as it was read, if it is a screencast's frame.
	Frame frameStamp
	// Armed is a network event read once its launch's record was armed (#1587), so one read
	// before it (the verification page's, queued) is never counted, whenever it is handled.
	Armed bool
}

// cdpConn is the engine's CDP connection over Chrome's --remote-debugging-pipe:
// NUL-terminated JSON, commands to Chrome's fd 3 and replies and events from its fd 4.
// Chrome exits when the pipe closes, so a dead engine takes its browser with it.
//
// EVENTS ARE DELIVERED IN ORDER, AND NEVER DROPPED: an attach dropped is a page left
// paused for ever. The reader waits for its consumer, so the consumer must not wait on a
// call itself; it hands each event to work of its own.
type cdpConn struct {
	r   io.ReadCloser
	w   io.WriteCloser
	wmu sync.Mutex

	mu     sync.Mutex
	next   int64
	waits  map[int64]chan cdpReply
	closed bool

	events chan cdpEvent
	done   chan struct{}

	// onRead, when set, is told each event the engine reads as the reader reads it,
	// before anything read after it: what must take effect before input is checked
	// again (a page's commit) cannot wait its turn in the queue.
	onRead atomic.Pointer[func(*cdpEvent)]
}

// tellOnRead has f told each event as it is read, and stamp it.
func (c *cdpConn) tellOnRead(f func(*cdpEvent)) { c.onRead.Store(&f) }

type cdpReply struct {
	result json.RawMessage
	code   int
	failed bool
}

// cdpMessage is any message Chrome writes.
type cdpMessage struct {
	ID        *int64          `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *struct {
		Code int `json:"code"`
	} `json:"error"`
}

// newCDP starts reading r, Chrome's output, and writes commands to w, its input.
func newCDP(r io.ReadCloser, w io.WriteCloser) *cdpConn {
	c := &cdpConn{r: r, w: w, waits: map[int64]chan cdpReply{}, events: make(chan cdpEvent, cdpEventQueue),
		done: make(chan struct{})}

	go c.read(r)

	return c
}

// Events is the stream of events, closed once Chrome's output ends.
func (c *cdpConn) Events() <-chan cdpEvent { return c.events }

// Done is closed once Chrome's output ends.
func (c *cdpConn) Done() <-chan struct{} { return c.done }

// Close closes both ends of the pipe, which ends Chrome, and ends the reader.
func (c *cdpConn) Close() error { return errors.Join(c.w.Close(), c.r.Close()) }

func (c *cdpConn) read(r io.Reader) {
	defer close(c.done)
	defer close(c.events)
	defer c.failAll()

	// A CONNECTION NOTHING CAN READ IS OVER: its pipe closes, and Chrome, whose CDP it
	// was, exits with it rather than running on unwatched.
	defer func() { _ = c.w.Close() }()

	br := bufio.NewReaderSize(r, 64<<10)

	for {
		msg, err := readNUL(br, maxCDPMessage)
		if err != nil {
			return
		}

		var m cdpMessage
		if json.Unmarshal(msg, &m) != nil {
			continue
		}

		if m.ID != nil {
			c.reply(*m.ID, m)

			continue
		}

		if engineEvents[m.Method] || hookEvents[m.Method] {
			ev := cdpEvent{Session: m.SessionID, Method: m.Method, Params: m.Params}

			if f := c.onRead.Load(); f != nil {
				(*f)(&ev)
			}

			if hookEvents[m.Method] {
				continue
			}

			c.events <- ev
		}
	}
}

// readNUL reads one NUL-terminated message of at most limit bytes, without its NUL.
func readNUL(br *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte

	for {
		chunk, err := br.ReadSlice(0)
		if len(buf)+len(chunk) > limit+1 {
			return nil, fmt.Errorf("guestbrowser: a CDP message over %d bytes", limit)
		}

		buf = append(buf, chunk...)

		if err == nil {
			return bytes.TrimSuffix(buf, []byte{0}), nil
		}

		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, err
		}
	}
}

func (c *cdpConn) reply(id int64, m cdpMessage) {
	// GIVEN UNDER THE LOCK ITS WAITER IS TAKEN OUT UNDER, so a wait that ends finds the answer or was there to be
	// taken out itself, never neither. The channel has room for the one answer it is ever given.
	c.mu.Lock()
	defer c.mu.Unlock()

	ch := c.waits[id]
	delete(c.waits, id)

	if ch == nil {
		return
	}

	r := cdpReply{result: m.Result}
	if m.Error != nil {
		r.failed, r.code = true, m.Error.Code
	}

	ch <- r
}

// failAll ends every call still waiting once the connection is gone.
func (c *cdpConn) failAll() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true

	for id, ch := range c.waits {
		close(ch)
		delete(c.waits, id)
	}
}

// Call sends method in session and waits for its reply, decoding the result into
// result when it is not nil. A refusal names the method and Chrome's code, and never
// its message.
func (c *cdpConn) Call(ctx context.Context, session, method string, params, result any) error {
	return c.CallIf(ctx, nil, session, method, params, result)
}

// CallIf is Call, written only under w, asked in the writer's turn; one it said no to is
// errCDPNotSent.
func (c *cdpConn) CallIf(ctx context.Context, w *commit, session, method string, params, result any) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()

		return errCDPClosed
	}

	c.next++
	id := c.next
	ch := make(chan cdpReply, 1)
	c.waits[id] = ch
	c.mu.Unlock()

	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}

	if session != "" {
		msg["sessionId"] = session
	}

	body, err := json.Marshal(msg)
	if err != nil {
		c.forget(id)

		return err
	}

	// A CHROME THAT STOPPED READING ITS PIPE MUST NOT HOLD A CALL FOR EVER, and with it a
	// stop. The write is bounded by the call's deadline, and one that did not finish
	// may have left half a message in the pipe, so the connection goes, and with it
	// the wedged Chrome.
	//
	// A CALL WHOSE CONTEXT ENDED WHILE IT WAITED TO WRITE never writes, and a write that
	// sent nothing leaves the connection as it was: only half a message ends it.
	c.wmu.Lock()

	// ASKED IN THE TURN, not only before it: the write this one waited for may have been cut short.
	if err := c.turn(ctx, w.bound()); err != nil {
		c.wmu.Unlock()
		c.forget(id)

		return err
	}

	if !w.begin() {
		c.wmu.Unlock()
		c.forget(id)

		return errCDPNotSent
	}

	n, err := c.w.Write(append(body, 0))
	cut := err != nil && n > 0

	// CLOSED BEFORE THE TURN IS GIVEN UP, so whoever waits for it adds nothing to half a message;
	// and before the reader says so, which it does only once it sees its pipe end.
	if cut {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
	}

	w.end(err == nil)
	c.wmu.Unlock()

	if err != nil {
		c.forget(id)

		if cut {
			_ = c.Close()
		}

		return errCDPClosed
	}

	answered := func(r cdpReply, ok bool) error {
		if !ok {
			return errCDPClosed
		}

		if r.failed {
			return fmt.Errorf("guestbrowser: CDP %s %w (code %d)", method, errCDPRefused, r.code)
		}

		if result == nil || len(r.result) == 0 {
			return nil
		}

		if json.Unmarshal(r.result, result) != nil {
			return fmt.Errorf("%w: %s", errCDPResult, method)
		}

		return nil
	}

	select {
	case r, ok := <-ch:
		return answered(r, ok)
	case <-ctx.Done():
		c.forget(id)

		// AN ANSWER ALREADY HERE is what became of the call, whatever ended the wait with it.
		select {
		case r, ok := <-ch:
			return answered(r, ok)
		default:
			return ctx.Err()
		}
	}
}

// turn says whether a call may write now, in its turn: its context lasts, the connection is open, and
// its write has a bound: the context's, and most when it is not 0. A pipe with no deadlines, as a
// test's, is bounded by its reader alone.
func (c *cdpConn) turn(ctx context.Context, most time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()

	if closed {
		return errCDPClosed
	}

	if d, ok := c.w.(interface{ SetWriteDeadline(t time.Time) error }); ok {
		deadline, set := ctx.Deadline()
		if !set {
			deadline = time.Now().Add(cdpWriteBound)
		}

		if by := time.Now().Add(most); most > 0 && by.Before(deadline) {
			deadline = by
		}

		if d.SetWriteDeadline(deadline) != nil {
			return errCDPClosed
		}
	}

	return nil
}

func (c *cdpConn) forget(id int64) {
	c.mu.Lock()
	delete(c.waits, id)
	c.mu.Unlock()
}
