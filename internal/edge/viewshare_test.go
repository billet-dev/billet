package edge

import (
	"bytes"
	"fmt"
	"testing"
	"time"
)

// EACH APPLICATION HAS A SHARE OF THE EDGE'S BUDGET WHILE IT IS CONTENDED (#2082): with two applications'
// views sending, each application's frames are held to half the edge's rate, so one application's burst never
// spends the other's; one sending alone has the whole of it, an application whose views are open and idle
// taking no part; and an application with no view open has no share.
func TestEachApplicationHasAShareOfTheEdgesBudget(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	v := &views{byApp: map[string]int{"a": 1}, shares: map[string]*appShare{"a": {p: pace{cap: time.Hour}}},
		edgeRate: 1000}

	// ALONE, A SECOND'S BURST OF THE WHOLE: 1,000 bytes wait nothing.
	if got := v.share("a", 1000, start); got != 0 {
		t.Errorf("one application alone waits %s for a second of the edge's budget", got)
	}

	// B SENDS TOO: its half's burst is its own, untouched by a's spending.
	v.byApp["b"], v.shares["b"] = 1, &appShare{p: pace{cap: time.Hour}}
	if got := v.share("b", 500, start); got != 0 {
		t.Errorf("the second application waits %s within its own share's burst", got)
	}

	// WHILE BOTH SEND, EACH HAS HALF: a's next second's worth of the whole is two seconds of its share.
	if got := v.share("a", 1000, start); got != 2*time.Second {
		t.Errorf("an application sharing the edge with another sending waits %s for a second's worth of "+
			"the whole, want 2s", got)
	}

	// ONCE THE OTHERS ARE IDLE, ONE HAS THE WHOLE AGAIN: ten seconds on, b and c (open, never sending) take no
	// part, so a second's worth of the whole waits nothing.
	v.byApp["c"], v.shares["c"] = 1, &appShare{p: pace{cap: time.Hour}}
	if got := v.share("a", 1000, start.Add(10*time.Second)); got != 0 {
		t.Errorf("an application sending alone beside idle ones waits %s for a second of the whole", got)
	}

	// AN APPLICATION WITH NO VIEW OPEN HAS NO SHARE, and waits for none.
	if got := v.share("gone", 1<<30, start); got != 0 {
		t.Errorf("an application with no view open waits %s", got)
	}
}

// WHETHER AN APPLICATION IS SENDING IS WHEN IT LAST SENT, WHATEVER ITS FRAMES' SIZE: a tiny frame keeps it
// counted for the second after it, and a frame far past its share leaves it counted no longer.
func TestSendingIsWhenAnApplicationLastSent(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	for name, n := range map[string]int64{"a tiny frame": 1, "a frame past its share": 1 << 40} {
		v := &views{byApp: map[string]int{"a": 1, "b": 1}, edgeRate: 1000, shares: map[string]*appShare{
			"a": {p: pace{cap: time.Hour}}, "b": {p: pace{cap: time.Hour}}}}
		v.share("b", n, start)

		// HALF A SECOND ON, B IS SENDING: a's second's worth of the whole waits a second of its half.
		if got := v.share("a", 1000, start.Add(500*time.Millisecond)); got != time.Second {
			t.Errorf("%s: half a second after b sent, a waits %s, want 1s", name, got)
		}
		// A SECOND AND A HALF ON, B IS NOT: a's second's worth of the whole waits nothing.
		v2 := &views{byApp: map[string]int{"a": 1, "b": 1}, edgeRate: 1000, shares: map[string]*appShare{
			"a": {p: pace{cap: time.Hour}}, "b": {p: pace{cap: time.Hour}}}}
		v2.share("b", n, start)
		if got := v2.share("a", 1000, start.Add(1500*time.Millisecond)); got != 0 {
			t.Errorf("%s: a second and a half after b sent, a waits %s, want nothing", name, got)
		}
	}
}

// WHAT AN APPLICATION OWES IS CARRIED ACROSS A CHANGE OF RATE IN BYTES: owing two seconds at half the edge,
// once the other application stops sending, it owes one second at the whole, less what has passed.
func TestADebtIsRepricedWhenAShareChanges(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	v := &views{byApp: map[string]int{"a": 1, "b": 1}, edgeRate: 1000, shares: map[string]*appShare{
		"a": {p: pace{cap: time.Hour}}, "b": {p: pace{cap: time.Hour}}}}
	v.share("b", 1, start)

	// 1,500 bytes at 500 a second, a second's burst taken: two seconds owed.
	if got := v.share("a", 1500, start); got != 2*time.Second {
		t.Fatalf("a's 1,500 bytes at half the edge wait %s, want 2s", got)
	}

	// 1.1 s ON, B HAS STOPPED: 0.9 s owed at 500 a second is 450 bytes, 450 ms at the whole.
	if got := v.share("a", 0, start.Add(1100*time.Millisecond)); got != 450*time.Millisecond {
		t.Errorf("a's debt after b stopped waits %s, want 450ms", got)
	}
}

// AN APPLICATION WHOSE LAST VIEW CLOSED TAKES NO PART, however recently it sent: its share is kept for its
// debt alone.
func TestAClosedApplicationTakesNoPart(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	v := &views{byApp: map[string]int{"a": 1, "b": 1}, edgeRate: 1000, shares: map[string]*appShare{
		"a": {p: pace{cap: time.Hour}}, "b": {p: pace{cap: time.Hour}}}}
	v.share("b", 1, start)
	delete(v.byApp, "b")

	if got := v.share("a", 1000, start.Add(100*time.Millisecond)); got != 0 {
		t.Errorf("an application beside one whose last view closed waits %s for a second of the whole", got)
	}
}

// A CHARGE READ FROM THE CLOCK BEFORE ANOTHER BUT CHARGED AFTER IT erases none of the later one's debt.
func TestAnEarlierClockReadingErasesNoDebt(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	v := &views{byApp: map[string]int{"a": 2}, edgeRate: 1000, shares: map[string]*appShare{"a": {p: pace{cap: time.Second}}}}

	// THE LATER READING FIRST: 2,500 bytes at 0.5 s, a second's burst taken, owe a second and a half, capped at
	// a second past 0.5 s.
	if got := v.share("a", 2500, start.Add(500*time.Millisecond)); got != time.Second {
		t.Fatalf("the later reading waits %s, want its one-second cap", got)
	}
	// THE EARLIER READING SECOND, charging nothing: it waits as if at 0.5 s, never pulling the debt back to
	// a second past 0.
	if got := v.share("a", 0, start); got != time.Second {
		t.Errorf("an earlier reading charged after a later one waits %s, want the later one's second", got)
	}
	// AND THE DEBT IS STILL THERE: a charge of nothing at 0.5 s still waits its second.
	if got := v.share("a", 0, start.Add(500*time.Millisecond)); got != time.Second {
		t.Errorf("after an earlier reading was charged, the debt at 0.5 s waits %s, want a second", got)
	}
}

// A SHARE REFILLED IS A FRESH ONE, however its rate has changed since: reopened after it refilled, its next
// frame waits what a fresh share's would.
func TestARefilledShareIsAFreshOne(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	kept := &views{byApp: map[string]int{"a": 1}, edgeRate: 1000, shares: map[string]*appShare{
		"a": {p: pace{rate: 500, cap: time.Hour, at: start}, last: start}}}
	fresh := &views{byApp: map[string]int{"a": 1}, edgeRate: 1000, shares: map[string]*appShare{
		"a": {p: pace{cap: time.Hour}}}}

	at := start.Add(1200 * time.Millisecond)
	if k, f := kept.share("a", 1000, at), fresh.share("a", 1000, at); k != f || f != 0 {
		t.Errorf("a refilled share waits %s and a fresh one %s; want both nothing", k, f)
	}
}

// A VIEW CLOSED AND OPENED AGAIN INHERITS ITS APPLICATION'S DEBT; a share with no view open that has refilled
// goes when any view is taken or released.
func TestAShareOutlivesItsLastViewUntilItRefills(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	s := vr.srv
	release, ok := s.takeView("acme")
	if !ok {
		t.Fatal("a view was refused")
	}
	now := time.Now()
	if got := s.views.share("acme", 1<<40, now); got <= 0 {
		t.Fatalf("a frame far past the share waits %s", got)
	}
	release()

	again, ok := s.takeView("acme")
	if !ok {
		t.Fatal("a view opened again was refused")
	}
	if got := s.views.share("acme", 1, now); got <= 0 {
		t.Error("a view opened again had a fresh burst, its application's debt forgotten")
	}
	again()

	refilled := func(application string) {
		s.views.mu.Lock()
		s.views.shares[application] = &appShare{p: pace{at: time.Now().Add(-time.Minute)}}
		s.views.mu.Unlock()
	}
	gone := func(application string) bool {
		s.views.mu.Lock()
		defer s.views.mu.Unlock()
		_, kept := s.views.shares[application]

		return !kept
	}

	refilled("closed-before-a-take")
	other, ok := s.takeView("other")
	if !ok {
		t.Fatal("another application's view was refused")
	}
	if !gone("closed-before-a-take") {
		t.Error("a refilled share with no view open outlived another view's take")
	}
	refilled("closed-before-a-release")
	other()
	if !gone("closed-before-a-release") {
		t.Error("a refilled share with no view open outlived another view's release")
	}

	// ITS OWN APPLICATION REOPENING sweeps it before counting the view open, so the reopened view starts fresh.
	s.views.mu.Lock()
	s.views.shares["reopened"] = &appShare{p: pace{at: time.Now().Add(-time.Minute)}, last: time.Now()}
	s.views.mu.Unlock()
	reopened, ok := s.takeView("reopened")
	if !ok {
		t.Fatal("a reopened application's view was refused")
	}
	defer reopened()
	s.views.mu.Lock()
	last := s.views.shares["reopened"].last
	s.views.mu.Unlock()
	if !last.IsZero() {
		t.Error("a refilled share was kept for its own application's reopened view")
	}
}

// A VIEW'S FRAMES WAIT FOR ITS APPLICATION'S SHARE THROUGH THE RELAY, at the rate the edge was built with and
// for the bytes the relay carried: with the edge's 300 MiB a second divided among 300 applications sending, a
// fresh share's 1.5 MiB frame takes its second's burst and waits half a second more (at the 256 MiB default
// it would wait three quarters).
func TestAViewsFramesWaitForItsApplicationsShare(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.budget = 1 << 40
	vr.srv.views.edge = &sharedPace{p: pace{rate: 1 << 40, cap: time.Second}}

	waited := make(chan time.Duration, 16)
	vr.srv.views.waiting = func(d time.Duration) {
		select {
		case waited <- d:
		default:
		}
	}

	view, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	toldOfSession(t, view, false)
	engine := vr.engineEnd(t)

	vr.srv.views.mu.Lock()
	for i := range 299 {
		other := fmt.Sprintf("sending-%d", i)
		vr.srv.views.byApp[other] = 1
		vr.srv.views.shares[other] = &appShare{last: time.Now().Add(time.Hour)}
	}
	vr.srv.views.mu.Unlock()

	big := frame('f', string(bytes.Repeat([]byte("x"), 3<<19)))
	go func() { _, _ = engine.Write(big) }() //nolint:errcheck // what the viewer reads is the test's

	if got, err := readWithin(view, len(big), 5*time.Second); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("the view's frame: %d bytes (%v)", len(got), err)
	}

	select {
	case d := <-waited:
		if d < 400*time.Millisecond || d > 600*time.Millisecond {
			t.Errorf("a fresh share's 1.5 MiB frame at a three-hundredth of 300 MiB a second waited %s, want "+
				"about 500ms", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a frame past its application's share waited for nothing")
	}
}
