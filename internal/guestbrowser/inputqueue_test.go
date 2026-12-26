package guestbrowser

import (
	"context"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// ONLY NEIGHBOURS A BROWSER WOULD JOIN ARE JOINED (#2600): each case differs from one that is in the one
// thing it names.
func TestOnlyAMoveOrATurnLikeTheLastIsJoined(t *testing.T) {
	t.Parallel()

	const mouse, touch = "Input.dispatchMouseEvent", "Input.dispatchTouchEvent"

	on := inputTarget{"T1", 7}
	with := func(base, changed map[string]any) map[string]any {
		m := maps.Clone(base)
		maps.Copy(m, changed)

		return m
	}
	wheel := map[string]any{"type": "mouseWheel", "x": 1.0, "y": 2.0, "button": "none", "buttons": 0, "clickCount": 0,
		"deltaX": 0.0, "deltaY": 30.0, "modifiers": 0}
	move := with(wheel, map[string]any{"type": "mouseMoved", "deltaY": 0.0, "button": "left", "buttons": 1})
	finger := func(id int, x float64) map[string]any { return map[string]any{"x": x, "y": 5.0, "id": id} }
	drag := func(points ...map[string]any) map[string]any {
		return map[string]any{"type": "touchMove", "touchPoints": points, "modifiers": 0}
	}

	for name, c := range map[string]struct {
		method     string
		last, next map[string]any
		target     inputTarget
		want       map[string]any
	}{
		"turns add up":                  {mouse, wheel, with(wheel, map[string]any{"deltaX": 4.0}), on, with(wheel, map[string]any{"deltaX": 4.0, "deltaY": 60.0})},
		"a mouse moving":                {mouse, move, with(move, map[string]any{"x": 9.0}), on, with(move, map[string]any{"x": 9.0})},
		"fingers moving":                {touch, drag(finger(1, 1), finger(2, 2)), drag(finger(1, 3), finger(2, 4)), on, drag(finger(1, 3), finger(2, 4))},
		"another page":                  {mouse, wheel, wheel, inputTarget{"T2", 7}, nil},
		"another document":              {mouse, wheel, wheel, inputTarget{"T1", 8}, nil},
		"a turn with a key held":        {mouse, wheel, with(wheel, map[string]any{"modifiers": 2}), on, nil},
		"a turn elsewhere across":       {mouse, wheel, with(wheel, map[string]any{"x": 5.0}), on, nil},
		"a turn elsewhere down":         {mouse, wheel, with(wheel, map[string]any{"y": 5.0}), on, nil},
		"a turn back down":              {mouse, wheel, with(wheel, map[string]any{"deltaY": -30.0}), on, nil},
		"a turn back up":                {mouse, with(wheel, map[string]any{"deltaY": -30.0}), wheel, on, nil},
		"a turn back across":            {mouse, with(wheel, map[string]any{"deltaX": 3.0}), with(wheel, map[string]any{"deltaX": -3.0}), on, nil},
		"a sum past one turn's bound":   {mouse, with(wheel, map[string]any{"deltaY": 99_990.0}), wheel, on, nil},
		"a turn down after one across":  {mouse, with(wheel, map[string]any{"deltaX": 30.0, "deltaY": 0.0}), wheel, on, nil},
		"a turn across after one down":  {mouse, wheel, with(wheel, map[string]any{"deltaX": 30.0, "deltaY": 0.0}), on, nil},
		"a turn with a button pressed":  {mouse, wheel, with(wheel, map[string]any{"buttons": 1}), on, nil},
		"a move after a button changed": {mouse, move, with(move, map[string]any{"buttons": 0}), on, nil},
		"a turn after a move":           {mouse, move, with(wheel, map[string]any{"button": "left", "buttons": 1}), on, nil},
		"a press":                       {mouse, with(move, map[string]any{"type": "mousePressed"}), with(move, map[string]any{"type": "mousePressed"}), on, nil},
		"a lift":                        {mouse, with(move, map[string]any{"type": "mouseReleased"}), with(move, map[string]any{"type": "mouseReleased"}), on, nil},
		"another finger":                {touch, drag(finger(1, 1)), drag(finger(2, 1)), on, nil},
		"one finger more":               {touch, drag(finger(1, 1)), drag(finger(1, 1), finger(2, 1)), on, nil},
		"a key": {"Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "a", "modifiers": 0},
			map[string]any{"type": "keyDown", "key": "a", "modifiers": 0}, on, nil},
		"text": {"Input.insertText", map[string]any{"text": "a"}, map[string]any{"text": "a"}, on, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, ok := joinInputs(queuedInput{target: on, method: c.method, params: maps.Clone(c.last)},
				queuedInput{target: c.target, method: c.method, params: maps.Clone(c.next)})

			switch {
			case ok != (c.want != nil):
				t.Errorf("joined is %v, want %v", ok, c.want != nil)
			case ok && (got.target != on || got.method != c.method || !reflect.DeepEqual(got.params, any(c.want))):
				t.Errorf("joined as %+v, want %v", got, c.want)
			}
		})
	}
}

// heldInput is a viewer holding input on a page being shown, over its own connection.
type heldInput struct {
	f      *fakeCaller
	h      *hub
	ctx    context.Context
	node   net.Conn
	served chan struct{}
}

func holdInput(t *testing.T, f *fakeCaller) *heldInput {
	t.Helper()

	h, ctx := startedHub(t, f)
	h.addPage("S1", "T1", "", "")

	node, guest := net.Pipe()
	in := &heldInput{f: f, h: h, ctx: ctx, node: node, served: make(chan struct{})}

	go func() {
		defer close(in.served)

		serveViewer(ctx, guest, h, true, quiet())
	}()

	go func() {
		for {
			if _, _, err := readLiveFrame(node, maxEngineFrame); err != nil {
				return
			}
		}
	}()

	// ADMITTED as the edge admits it, or the viewer waits for its first byte.
	if err := writeLiveFrame(node, kindJoin, nil); err != nil {
		t.Fatal(err)
	}

	synctest.Wait()
	show(t, ctx, h, "S1")

	return in
}

// send writes one frame naming the page shown, body its other fields.
func (in *heldInput) send(t *testing.T, kind byte, body string) {
	t.Helper()

	if err := writeLiveFrame(in.node, kind, fmt.Appendf(nil, `{"page":"T1","doc":%d,%s}`, castDoc(in.h), body)); err != nil {
		t.Fatal(err)
	}
}

// did is each input the page was sent, in order.
func (in *heldInput) did() []string {
	in.f.mu.Lock()
	defer in.f.mu.Unlock()

	var got []string

	for _, c := range in.f.calls {
		p, ok := c.params.(map[string]any)
		if !ok {
			continue
		}

		switch c.method {
		case "Input.dispatchMouseEvent":
			got = append(got, fmt.Sprintf("%v %v,%v %v", p["type"], p["x"], p["y"], p["deltaY"]))
		case "Input.insertText":
			got = append(got, fmt.Sprintf("text %v", p["text"]))
		case "Input.dispatchKeyEvent":
			got = append(got, fmt.Sprintf("%v %v", p["type"], p["key"]))
		}
	}

	return got
}

const turn = `"type":"wheel","x":1,"y":2,"dy":30`

// WHAT WAITS FOR A BUSY PAGE IS JOINED, IN ORDER (#2600): never with the input the page is still taking,
// nor across anything between them.
func TestInputsWaitingForABusyPageAreJoined(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		answered := make(chan struct{})
		in := holdInput(t, &fakeCaller{reply: map[string]chan struct{}{"Input.dispatchMouseEvent": answered}})

		for range 4 {
			in.send(t, kindPointer, turn)
			synctest.Wait()
		}

		in.send(t, kindText, `"text":"a"`)

		for _, x := range []int{10, 11, 12} {
			in.send(t, kindPointer, fmt.Sprintf(`"type":"move","x":%d,"y":2`, x))
		}

		in.send(t, kindPointer, `"type":"down","x":12,"y":2,"button":"left","buttons":1,"clicks":1`)
		in.send(t, kindPointer, turn)
		synctest.Wait()

		if got := in.did(); !slices.Equal(got, []string{"mouseWheel 1,2 30"}) {
			t.Errorf("a page that has not answered its first input was sent %q", got)
		}

		close(answered)
		synctest.Wait()

		want := []string{"mouseWheel 1,2 30", "mouseWheel 1,2 90", "text a", "mouseMoved 12,2 0", "mousePressed 12,2 0",
			"mouseWheel 1,2 30"}
		if got := in.did(); !slices.Equal(got, want) {
			t.Errorf("the page was sent %q, want %q", got, want)
		}

		_ = in.node.Close()
		<-in.served
	})
}

// A PAGE THAT KEEPS UP IS SENT EVERY MOVE, so a drag keeps its path.
func TestAPageThatKeepsUpIsSentEveryMove(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		in := holdInput(t, &fakeCaller{})

		var want []string

		for x := range 20 {
			in.send(t, kindPointer, fmt.Sprintf(`"type":"move","x":%d,"y":2,"button":"left","buttons":1`, x))
			synctest.Wait()

			want = append(want, fmt.Sprintf("mouseMoved %d,2 0", x))
		}

		if got := in.did(); !slices.Equal(got, want) {
			t.Errorf("the page was sent %q, want %q", got, want)
		}

		_ = in.node.Close()
		<-in.served
	})
}

// WHAT WAITS OUTLIVES NEITHER ITS VIEWER'S HOLD OF THE INPUT NOR ITS VIEWER'S END, and what a person sent
// last before their connection closed still reaches the page.
func TestWaitingInputEndsWithItsViewersHold(t *testing.T) {
	t.Parallel()

	first, all := []string{"mouseWheel 1,2 30"}, []string{"mouseWheel 1,2 30", "text last"}

	for name, c := range map[string]struct {
		then func(t *testing.T, in *heldInput)
		want []string
	}{
		"another takes the input": {func(t *testing.T, in *heldInput) {
			t.Helper()

			// ITS JOIN WAITS for the input in flight, so it is on its way while the page is still busy.
			go in.h.join(true)
		}, first},
		"the viewer is ended": {func(_ *testing.T, in *heldInput) {
			in.h.mu.Lock()
			defer in.h.mu.Unlock()

			for v := range in.h.viewers {
				v.end()
			}
		}, first},
		"the connection closes": {func(_ *testing.T, in *heldInput) { _ = in.node.Close() }, all},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				answered := make(chan struct{})
				in := holdInput(t, &fakeCaller{reply: map[string]chan struct{}{"Input.dispatchMouseEvent": answered}})

				in.send(t, kindPointer, turn)
				synctest.Wait()
				in.send(t, kindText, `"text":"last"`)
				synctest.Wait()
				c.then(t, in)
				synctest.Wait()
				close(answered)
				synctest.Wait()

				if got := in.did(); !slices.Equal(got, c.want) {
					t.Errorf("the page was sent %q, want %q", got, c.want)
				}

				_ = in.node.Close()
				<-in.served
			})
		})
	}
}

// A FULL QUEUE HOLDS ITS READER BACK and loses nothing: room made lets it on, and so does its end.
func TestAFullQueueHoldsItsReaderBack(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		text := func(i int) queuedInput {
			return queuedInput{method: "Input.insertText", params: map[string]any{"text": fmt.Sprint(i)}}
		}

		ended := make(chan struct{})

		q := newInputQueue(ended)
		for i := range maxQueued {
			q.put(text(i))
		}

		var took []bool

		done := make(chan struct{})

		go func() {
			defer close(done)

			took = append(took, q.put(text(maxQueued)), q.put(text(maxQueued+1)))
		}()

		synctest.Wait()

		if n := len(q.waiting); n != maxQueued {
			t.Fatalf("%d wait, want the bound of %d", n, maxQueued)
		}

		if in, ok := q.take(); !ok || !reflect.DeepEqual(in.params, text(0).params) {
			t.Errorf("took %+v, %v; want the first", in, ok)
		}

		synctest.Wait()

		if last := q.waiting[len(q.waiting)-1]; !reflect.DeepEqual(last.params, text(maxQueued).params) {
			t.Errorf("the last waiting is %+v, want the one that waited for room", last)
		}

		close(ended)

		if in, ok := q.take(); ok {
			t.Errorf("an ended queue gave %+v", in)
		}

		<-done

		if !slices.Equal(took, []bool{true, false}) {
			t.Errorf("the queue took %v, want the one it had room for alone", took)
		}
	})
}

// A FINGER'S LAST TWO WAITING MOVES ARE KEPT, each saying when it came, and its lift is never before them:
// Chrome reads a flick's speed from them, and from one alone it often read none (#2600).
func TestAWaitingFingerKeepsItsLastTwoMovesAndTheirTimes(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		answered := make(chan struct{})
		in := holdInput(t, &fakeCaller{reply: map[string]chan struct{}{"Input.dispatchTouchEvent": answered}})

		began := time.Now()

		in.send(t, kindTouch, `"type":"start","points":[{"x":1,"y":0,"id":3}]`)
		synctest.Wait()

		for y := 1; y <= 5; y++ {
			time.Sleep(16 * time.Millisecond)
			in.send(t, kindTouch, fmt.Sprintf(`"type":"move","points":[{"x":1,"y":%d,"id":3}]`, y))
			synctest.Wait()
		}

		time.Sleep(10 * time.Millisecond)
		in.send(t, kindTouch, `"type":"end","points":[]`)
		synctest.Wait()
		time.Sleep(time.Second)
		close(answered)
		synctest.Wait()

		var got []string

		in.f.mu.Lock()
		for _, c := range in.f.calls {
			p, ok := c.params.(map[string]any)
			if !ok || c.method != "Input.dispatchTouchEvent" {
				continue
			}

			at, ok := p["timestamp"].(float64)
			if !ok {
				t.Errorf("%v says no time it came", p["type"])
			}

			y := any("-")
			if points, ok := p["touchPoints"].([]map[string]any); ok && len(points) == 1 {
				y = points[0]["y"]
			}

			got = append(got, fmt.Sprintf("%v %v +%.0fms", p["type"], y, at*1000-float64(began.UnixMicro())/1000))
		}
		in.f.mu.Unlock()

		want := []string{"touchStart 0 +0ms", "touchMove 4 +64ms", "touchMove 5 +80ms", "touchEnd - +90ms"}
		if !slices.Equal(got, want) {
			t.Errorf("the page was sent %q, want %q", got, want)
		}

		_ = in.node.Close()
		<-in.served
	})
}

// A CHOICE OF PAGE KEEPS ITS PLACE among the inputs waiting, and nothing is joined across it.
func TestAChoiceOfPageWaitsItsTurn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		answered := make(chan struct{})
		in := holdInput(t, &fakeCaller{reply: map[string]chan struct{}{"Input.dispatchMouseEvent": answered}})
		in.h.addPage("S2", "T2", "", "")

		// THE FIRST PAGE IS WATCHED AGAIN, since a page just opened is watched as it comes.
		if err := writeLiveFrame(in.node, kindSelect, []byte(`{"id":"T1"}`)); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()
		show(t, in.ctx, in.h, "S1")

		selected := func() string {
			in.h.mu.Lock()
			defer in.h.mu.Unlock()

			return in.h.selected
		}

		in.send(t, kindPointer, turn)
		synctest.Wait()
		in.send(t, kindPointer, turn)

		if err := writeLiveFrame(in.node, kindSelect, []byte(`{"id":"T2"}`)); err != nil {
			t.Fatal(err)
		}

		in.send(t, kindPointer, turn)
		synctest.Wait()

		if got := selected(); got != "T1" {
			t.Errorf("%q was chosen while the inputs before the choice waited, want T1 still", got)
		}

		close(answered)
		synctest.Wait()

		// THE LAST TURN may find the first page still shown or not, and is one turn if it does.
		if got := in.did(); len(got) < 2 || slices.ContainsFunc(got, func(s string) bool { return s != "mouseWheel 1,2 30" }) {
			t.Errorf("the page was sent %q, want single turns", got)
		}

		if got := selected(); got != "T2" {
			t.Errorf("%q is chosen, want T2", got)
		}

		_ = in.node.Close()
		<-in.served
	})
}

// A VIEWER ENDED WITH ITS QUEUE FULL and its reader held back is gone once the input in flight is.
func TestAViewerEndsWithItsQueueFull(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		answered := make(chan struct{})
		in := holdInput(t, &fakeCaller{reply: map[string]chan struct{}{"Input.dispatchMouseEvent": answered}})

		in.send(t, kindPointer, turn)
		synctest.Wait()

		// ONE MORE THAN WAITS, which its reader is held with.
		for range maxQueued + 1 {
			in.send(t, kindText, `"text":"a"`)
		}

		synctest.Wait()
		in.h.close()
		synctest.Wait()
		close(answered)
		<-in.served

		if got := in.did(); !slices.Equal(got, []string{"mouseWheel 1,2 30"}) {
			t.Errorf("the page was sent %q after its viewer ended", got)
		}
	})
}

// A TOUCH'S TIMES NEVER GO BACK, and a new touch's are by the clock as it is then: the end owed to the finger of a viewer who lost the
// input is made of that finger's beginning, and was sent the time of it.
func TestAnOwedTouchEndIsNotSentAnEarlierTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		in := holdInput(t, &fakeCaller{})
		began := time.Now()

		in.send(t, kindTouch, `"type":"start","points":[{"x":1,"y":0,"id":3}]`)
		time.Sleep(5 * time.Second)
		in.send(t, kindTouch, `"type":"move","points":[{"x":1,"y":9,"id":3}]`)
		synctest.Wait()

		next, why := in.h.join(true)
		if next == nil {
			t.Fatalf("the next viewer did not join: %d", why)
		}

		// ITS TOUCH IS BY A CLOCK SET BACK two seconds since.
		in.h.dispatch(in.ctx, next, inputTarget{"T1", castDoc(in.h)}, "Input.dispatchTouchEvent", map[string]any{
			"type": "touchStart", "touchPoints": []map[string]any{{"x": 1.0, "y": 1.0, "id": 1}},
			"timestamp": float64(began.Add(3 * time.Second).Unix()),
		})

		var got []string

		in.f.mu.Lock()
		for _, c := range in.f.calls {
			p, ok := c.params.(map[string]any)
			if !ok || c.method != "Input.dispatchTouchEvent" {
				continue
			}

			at, ok := p["timestamp"].(float64)
			if !ok {
				t.Errorf("%v says no time it came", p["type"])
			}

			got = append(got, fmt.Sprintf("%v +%.0fs", p["type"], at-float64(began.Unix())))
		}
		in.f.mu.Unlock()

		if want := []string{"touchStart +0s", "touchMove +5s", "touchCancel +5s", "touchStart +3s"}; !slices.Equal(got, want) {
			t.Errorf("the page was sent %q, want %q", got, want)
		}

		_ = in.node.Close()
		<-in.served
	})
}

// A TOUCH'S TIMES NEVER GO BACK THOUGH THE CLOCK DOES, a second finger's beginning among them, a new touch
// is by the clock as it is, another page's touch changes none of it, and what was handed over is as it was.
func TestATouchsTimesNeverGoBack(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)
		h.addPage("S2", "T2", "", "")
		h.addPage("S1", "T1", "", "")

		v, why := h.join(true)
		if v == nil {
			t.Fatalf("the viewer did not join: %d", why)
		}

		synctest.Wait()
		show(t, ctx, h, "S1")

		on := inputTarget{"T1", castDoc(h)}

		var given []map[string]any

		touch := func(kind string, at float64) {
			p := map[string]any{"type": kind, "touchPoints": []map[string]any{{"x": 1.0, "y": 1.0, "id": 1}}, "timestamp": at}
			given = append(given, p)
			h.dispatch(ctx, v, on, "Input.dispatchTouchEvent", p)
		}

		touch("touchStart", 100)
		touch("touchMove", 105)
		touch("touchMove", 103)
		touch("touchStart", 102)

		// ONE THAT WAS NEVER WRITTEN moves no time.
		f.mu.Lock()
		f.unwritten = map[string]int{"Input.dispatchTouchEvent": 1}
		f.mu.Unlock()
		touch("touchMove", 200)

		// ANOTHER PAGE'S, its own document's.
		h.mu.Lock()
		h.gestures = append([]gesture{{by: v, session: "S2", doc: h.pages[0].doc, method: "Input.dispatchTouchEvent", at: 900}},
			h.gestures...)
		h.mu.Unlock()

		touch("touchEnd", 104)
		touch("touchStart", 50)

		var got []float64

		f.mu.Lock()
		for _, c := range f.calls {
			if p, ok := c.params.(map[string]any); ok && c.method == "Input.dispatchTouchEvent" {
				at, _ := p["timestamp"].(float64) //nolint:errcheck // none is 0, which none here is
				got = append(got, at)
			}
		}
		f.mu.Unlock()

		if want := []float64{100, 105, 105, 105, 105, 50}; !slices.Equal(got, want) {
			t.Errorf("the page was sent the times %v, want %v", got, want)
		}

		var kept []float64

		for _, p := range given {
			at, _ := p["timestamp"].(float64) //nolint:errcheck // as above
			kept = append(kept, at)
		}

		if want := []float64{100, 105, 103, 102, 200, 104, 50}; !slices.Equal(kept, want) {
			t.Errorf("what was handed over says %v, want %v", kept, want)
		}
	})
}

// AN ENDED VIEWER'S NEXT INPUT IS NOT BEGUN, its connection closed first or not, but for the lifts
// of keys that come first: the page has their presses, and one behind a press it was never sent is
// not its to have.
func TestAnEndedViewersNextInputIsNotBegun(t *testing.T) {
	t.Parallel()

	key := func(kind, key string) queuedInput {
		return queuedInput{target: inputTarget{key, 1}, method: "Input.dispatchKeyEvent", params: map[string]any{"type": kind}}
	}

	for how, end := range map[string]func(q *inputQueue, ended chan struct{}){
		"ended":                   func(_ *inputQueue, ended chan struct{}) { close(ended) },
		"its connection's closed": func(q *inputQueue, ended chan struct{}) { q.close(); close(ended) },
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()

			ended := make(chan struct{})
			q := newInputQueue(ended)

			for _, in := range []queuedInput{key("keyDown", "a"), key("keyUp", "a"), key("keyUp", "Shift"),
				key("keyDown", "b"), key("keyUp", "b")} {
				q.put(in)
			}

			q.take()

			end(q, ended)

			var got []string

			if in, ok := q.take(); ok {
				got = append(got, in.target.page)
			}

			// ONE THAT COMES NOW IS REFUSED, or the lift of the press just left out would be next.
			if q.put(key("keyUp", "b")) {
				t.Error("the queue took a lift once its viewer had ended")
			}

			for in, ok := q.take(); ok; in, ok = q.take() {
				got = append(got, in.target.page)
			}

			if want := []string{"a", "Shift"}; !slices.Equal(got, want) {
				t.Errorf("took %v once it had ended, want the lifts of %v", got, want)
			}
		})
	}
}

// A TOUCH'S TIMES ARE ONE CLOCK'S, the wall's at its first finger, so a clock set while it goes on moves none
// of it and the next touch is by the clock as it then is.
func TestATouchsClockIsTheWallsAtItsFirstFinger(t *testing.T) {
	t.Parallel()

	wall := time.Unix(1000, 0)

	var c touchClock

	for i, e := range []struct {
		kind     string
		fingers  int
		wall, up time.Duration
		want     time.Duration
	}{
		{"touchStart", 1, 0, 5 * time.Second, 0},
		{"touchMove", 1, time.Second, 6 * time.Second, time.Second},
		{"touchMove", 1, -30 * time.Second, 7 * time.Second, 2 * time.Second},
		{"touchStart", 2, -29 * time.Second, 8 * time.Second, 3 * time.Second},
		{"touchEnd", 0, -28 * time.Second, 9 * time.Second, 4 * time.Second},
		{"touchStart", 1, -20 * time.Second, 17 * time.Second, -20 * time.Second},
		{"touchMove", 1, -19 * time.Second, 18 * time.Second, -19 * time.Second},
		{"touchEnd", 0, -18 * time.Second, 19 * time.Second, -18 * time.Second},
		{"touchStart", 2, 40 * time.Second, 20 * time.Second, 40 * time.Second},
		{"touchCancel", 0, 41 * time.Second, 21 * time.Second, 41 * time.Second},
		{"touchStart", 2, 9 * time.Second, 22 * time.Second, 9 * time.Second},
	} {
		if got := c.at(map[string]any{"type": e.kind, "touchPoints": make([]map[string]any, e.fingers)}, wall.Add(e.wall), e.up).Sub(wall); got != e.want {
			t.Errorf("event %d came at %v, want %v", i, got, e.want)
		}
	}
}

// A KEY'S LIFT ALREADY BEGUN AS ITS VIEWER ENDS IS SENT, or the key would stay down.
func TestALiftBegunAsItsViewerEndsIsSent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		in := holdInput(t, &fakeCaller{})
		v, _ := in.h.join(true)
		synctest.Wait()

		target := inputTarget{"T1", castDoc(in.h)}

		in.h.dispatch(in.ctx, v, target, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "a"})
		v.end()
		in.h.dispatch(in.ctx, v, target, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "a"})

		if did, want := in.did(), []string{"keyDown a", "keyUp a"}; !slices.Equal(did, want) {
			t.Errorf("the page was sent %q, want %q", did, want)
		}

		in.h.leave(v)

		_ = in.node.Close()
		<-in.served
	})
}

// NOR IS WHAT ITS VIEWER SENT AND LEFT WAITING, the page answering the one before just as it ends. Many
// times over, since which of the two is first is the scheduler's.
func TestWhatAViewerLeavesWaitingIsNotBegunAsItEnds(t *testing.T) {
	t.Parallel()

	for range 300 {
		synctest.Test(t, func(t *testing.T) {
			answered := make(chan struct{})
			in := holdInput(t, &fakeCaller{reply: map[string]chan struct{}{"Input.insertText": answered}})

			in.h.mu.Lock()
			v := in.h.holder
			in.h.mu.Unlock()

			for _, text := range []string{"a", "b"} {
				in.send(t, kindText, fmt.Sprintf(`"text":%q`, text))
				synctest.Wait()
			}

			v.end()
			close(answered)
			<-in.served

			if did := in.did(); !slices.Equal(did, []string{"text a"}) {
				t.Errorf("the page was sent %q, want the one already begun alone", did)
			}

			_ = in.node.Close()
		})
	}
}
