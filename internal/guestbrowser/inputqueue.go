package guestbrowser

import (
	"maps"
	"math"
	"reflect"
	"sync"
)

// maxQueued is how many of a viewer's inputs wait at once. One more is held by the reader, which reads
// nothing after it until one has gone, so a viewer that sends faster than the page takes is held back by
// its connection. FEW ARE ENOUGH, since what a person sends fast is joined to the last of them.
const maxQueued = 8

// queuedInput is one thing a viewer asked for, waiting its turn: an input event, or act, which is
// anything else done in the same order (a choice of page, a dialog's answer).
type queuedInput struct {
	target inputTarget
	method string
	params any
	act    func()
}

// inputQueue holds a viewer's inputs between its reader and their dispatch, in the order they came.
//
// WHAT WAITS IS JOINED, WHERE A BROWSER WOULD JOIN IT (#2600): each input waits for the page to have taken
// the one before, so on a busy page the turns of a wheel queued for seconds after the person stopped. An
// input is joined only to the one waiting right before it, never to one already being dispatched, so what a
// page has taken by the time the next comes is sent as it was.
type inputQueue struct {
	mu      sync.Mutex
	changed *sync.Cond
	waiting []queuedInput
	// closed takes no more, and what waits is still dispatched.
	closed bool
	// ended is closed as its viewer ends, which may be before drop.
	ended <-chan struct{}
}

// newInputQueue is the queue of a viewer that ends as ended closes.
func newInputQueue(ended <-chan struct{}) *inputQueue {
	q := &inputQueue{ended: ended}
	q.changed = sync.NewCond(&q.mu)

	return q
}

// put adds in, waiting for room, and says whether the queue took it.
func (q *inputQueue) put(in queuedInput) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	for {
		if q.closed {
			return false
		}

		// ASKED AGAIN AFTER A WAIT FOR ROOM, since the last one waiting is another by then.
		if n := len(q.waiting); n > 0 {
			joined, ok := joinInputs(q.waiting[n-1], in)

			switch {
			case ok && !isTouch(in):
				q.waiting[n-1] = joined

				return true
			case ok && q.endsInMoves():
				q.waiting[n-2], q.waiting[n-1] = q.waiting[n-1], joined

				return true
			}
		}

		if len(q.waiting) < maxQueued {
			q.waiting = append(q.waiting, in)
			q.changed.Broadcast()

			return true
		}

		q.changed.Wait()
	}
}

// endsInMoves says the last two waiting are moves of the same fingers. A FINGER'S LAST TWO MOVES ARE KEPT,
// each with its own time: Chrome reads a flick's speed from them, and from one alone it often read none.
// Under mu.
func (q *inputQueue) endsInMoves() bool {
	n := len(q.waiting)
	if n < 2 {
		return false
	}

	_, ok := joinInputs(q.waiting[n-2], q.waiting[n-1])

	return ok
}

func isTouch(in queuedInput) bool { return in.method == "Input.dispatchTouchEvent" }

// take is the next input, waiting for one, or false once there will be none. AN ENDED VIEWER'S NEXT IS NOT
// BEGUN, its queue dropped yet or not; the one already begun is finished, and so are the lifts of keys right
// after it.
func (q *inputQueue) take() (queuedInput, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	for {
		ended := false

		select {
		case <-q.ended:
			ended = true

			q.keepLifts()
		default:
		}

		switch {
		case len(q.waiting) > 0:
			in := q.waiting[0]
			q.waiting[0] = queuedInput{}
			q.waiting = q.waiting[1:]
			q.changed.Broadcast()

			return in, true
		case ended || q.closed:
			return queuedInput{}, false
		}

		q.changed.Wait()
	}
}

// close ends the queue once what waits has been taken.
func (q *inputQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.closed = true
	q.changed.Broadcast()
}

// drop ends the queue with whatever waits in it but keepLifts' own.
func (q *inputQueue) drop() {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.closed = true
	q.keepLifts()
	q.changed.Broadcast()
}

// keepLifts leaves waiting only the lifts of keys that come first, WHOSE PRESSES THE PAGE HAS: without
// them a key would stay down. One behind anything else may be the lift of a press never sent. Under mu.
func (q *inputQueue) keepLifts() {
	n := 0

	for ; n < len(q.waiting); n++ {
		if p, ok := q.waiting[n].params.(map[string]any); !ok || p["type"] != "keyUp" {
			break
		}
	}

	q.waiting = q.waiting[:n]
}

// joinInputs is next joined to last, the input waiting right before it, neither of them changed: turns of
// a wheel at one place add up, and a mouse or fingers moving are where they are now. BOTH ARE THE SAME IN ALL ELSE (the page
// and its document, the modifiers, the buttons, the fingers), so nothing is joined across a press, a
// lift, a key or a document.
func joinInputs(last, next queuedInput) (queuedInput, bool) {
	// AN ACT HAS NONE, and so is joined to nothing.
	a, isEvent := last.params.(map[string]any)
	b, isNextEvent := next.params.(map[string]any)

	if !isEvent || !isNextEvent || last.target != next.target ||
		last.method != next.method || a["type"] != b["type"] || a["modifiers"] != b["modifiers"] {
		return queuedInput{}, false
	}

	switch b["type"] {
	case "mouseMoved":
		return next, sameIn(a, b, "button", "buttons", "clickCount")
	case "touchMove":
		return next, sameFingers(a["touchPoints"], b["touchPoints"])
	case "mouseWheel":
		// AT ONE PLACE, since what a turn scrolls is what it is over.
		if !sameIn(a, b, "x", "y", "button", "buttons", "clickCount") {
			return queuedInput{}, false
		}

		dx, okX := addTurns(a["deltaX"], b["deltaX"])
		dy, okY := addTurns(a["deltaY"], b["deltaY"])

		// NOR ONE ACROSS WITH ONE DOWN: a page may take each its own way, and would be given one of both.
		if !okX || !okY || across(a) != across(b) {
			return queuedInput{}, false
		}

		sum := maps.Clone(b)
		sum["deltaX"], sum["deltaY"] = dx, dy
		next.params = sum

		return next, true
	}

	return queuedInput{}, false
}

// across says a turn is more across than down.
func across(turn map[string]any) bool {
	x, _ := turn["deltaX"].(float64) //nolint:errcheck // addTurns refuses what is no number
	y, _ := turn["deltaY"].(float64) //nolint:errcheck // as above

	return math.Abs(x) > math.Abs(y)
}

func sameIn(a, b map[string]any, keys ...string) bool {
	for _, k := range keys {
		if !reflect.DeepEqual(a[k], b[k]) {
			return false
		}
	}

	return true
}

// addTurns adds two turns of a wheel along one axis, ONE WAY ONLY: a turn up and a turn down at a page's
// top are not no turn, since the first moves nothing. Their sum stays within what one turn may be.
func addTurns(a, b any) (float64, bool) {
	x, okA := a.(float64)
	y, okB := b.(float64)

	if !okA || !okB || (x < 0 && y > 0) || (x > 0 && y < 0) || math.Abs(x+y) > maxCoordinate {
		return 0, false
	}

	return x + y, true
}

// sameFingers says two touches are of the same fingers, in the same order.
func sameFingers(a, b any) bool {
	x, okA := a.([]map[string]any)
	y, okB := b.([]map[string]any)

	if !okA || !okB || len(x) != len(y) {
		return false
	}

	for i := range x {
		if x[i]["id"] != y[i]["id"] {
			return false
		}
	}

	return true
}
