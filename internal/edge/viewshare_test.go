package edge

import (
	"bytes"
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
	v := &views{byApp: map[string]int{"a": 1}, shares: map[string]*pace{"a": {cap: time.Hour}}, edgeRate: 1000}

	// ALONE, A SECOND'S BURST OF THE WHOLE: 1,000 bytes wait nothing.
	if got := v.share("a", 1000, start); got != 0 {
		t.Errorf("one application alone waits %s for a second of the edge's budget", got)
	}

	// B SENDS TOO: its half's burst is its own, untouched by a's spending.
	v.byApp["b"], v.shares["b"] = 1, &pace{cap: time.Hour}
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
	v.byApp["c"], v.shares["c"] = 1, &pace{cap: time.Hour}
	if got := v.share("a", 1000, start.Add(10*time.Second)); got != 0 {
		t.Errorf("an application sending alone beside idle ones waits %s for a second of the whole", got)
	}

	// AN APPLICATION WITH NO VIEW OPEN HAS NO SHARE, and waits for none.
	if got := v.share("gone", 1<<30, start); got != 0 {
		t.Errorf("an application with no view open waits %s", got)
	}
}

// A SHARE IS MADE WITH AN APPLICATION'S FIRST VIEW AND GOES WITH ITS LAST.
func TestAShareFollowsItsApplicationsViews(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	s := vr.srv
	first, ok := s.takeView("acme")
	second, ok2 := s.takeView("acme")
	if !ok || !ok2 {
		t.Fatal("two views of one application were refused")
	}
	if _, has := s.views.shares["acme"]; !has {
		t.Fatal("an application with views open has no share")
	}
	first()
	if _, has := s.views.shares["acme"]; !has {
		t.Error("an application's share went with a view while another stayed open")
	}
	second()
	if _, has := s.views.shares["acme"]; has {
		t.Error("an application's share outlived its last view")
	}
}

// A VIEW'S FRAMES WAIT FOR ITS APPLICATION'S SHARE THROUGH THE RELAY: with the edge's budget together and the
// view's own both far above the share, a frame past the share's burst still waits.
func TestAViewsFramesWaitForItsApplicationsShare(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.budget = 1 << 30
	vr.srv.views.edge = &sharedPace{p: pace{rate: 1 << 30, cap: time.Hour}}
	vr.srv.views.mu.Lock()
	vr.srv.views.edgeRate = 10
	vr.srv.views.pauseCap = time.Hour
	vr.srv.views.mu.Unlock()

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

	big := frame('f', string(bytes.Repeat([]byte("x"), 1000)))
	go func() { _, _ = engine.Write(big) }() //nolint:errcheck // what the viewer reads is the test's

	if got, err := readWithin(view, len(big), 5*time.Second); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("the view's frame: %d bytes (%v)", len(got), err)
	}

	select {
	case d := <-waited:
		if d < time.Minute {
			t.Errorf("a frame far past its application's share waited %s", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a frame past its application's share waited for nothing")
	}
}
