package guesthome

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/kmsg"
)

// line is one record of the kernel's log, at seconds since its boot.
type line struct {
	at      float64
	message string
}

// logOf is a read of a log holding lines, their sequence numbers from first.
func logOf(first uint64, lines ...line) kmsg.Log {
	log := kmsg.Log{Read: true, First: first, Last: first + uint64(max(len(lines), 1)) - 1}
	for i, l := range lines {
		log.Records = append(log.Records, kmsg.Record{Seq: first + uint64(i), Micros: uint64(l.at * 1e6),
			Message: l.message})
	}

	return log
}

var boot = time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)

// at is boot and seconds after it.
func at(seconds float64) time.Time { return boot.Add(time.Duration(seconds * float64(time.Second))) }

func up(seconds float64) time.Duration { return time.Duration(seconds * float64(time.Second)) }

const (
	loaded  = "ceph: loaded (mds proto 32)"
	mounted = "libceph: client9897 fsid 11561156-1156-4156-8156-115611561156"
	stale   = "ceph: mds0 caps stale"
	renewed = "ceph: mds0 caps renewed"
	hung    = "ceph: mds0 hung"
	denied  = "ceph: mds0 reconnect denied"
	blocked = "ceph: mds0 session blocklisted"
	back    = "ceph: auto reconnect after blocklisted"
)

// WHAT THE KERNEL LOGGED IN EACH CUT MEASURED ON 2026-12-23 SAYS WHAT BECAME OF THE HOME: gone
// from its caps going stale, back when its client replaced itself, or was refused and never
// blocklisted; nothing lost where its caps were renewed; and a fresh mount waits for nothing.
func TestTheWatchReadsWhatTheKernelLoggedOfEachCut(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		lines []line
		now   float64
		want  Record
	}{
		"never cut": {[]line{{1, loaded}, {3, mounted}}, 60, Record{State: StateAnswering}},
		"cut": {[]line{{3, mounted}, {103, "libceph: mon0 (2)172.31.158.11:3300 session lost, hunting for new mon"},
			{120, stale}}, 130, Record{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"cut for long": {[]line{{3, mounted}, {121, stale}, {355, hung}, {428,
			"libceph: mon2 (2)172.31.158.13:3300 session established"}}, 430,
			Record{State: StateNotAnswering, At: "2026-12-23T15:02:01Z"}},
		"back within its session": {[]line{{3, mounted}, {118, stale}, {515, renewed}}, 520,
			Record{State: StateAnswering}},
		"refused, not yet replaced": {[]line{{3, mounted}, {120, stale}, {171.36, denied}, {171.63, blocked}}, 174,
			Record{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"replaced": {[]line{{3, mounted}, {120, stale}, {171.36, denied}, {171.63, blocked}, {174.9, back}}, 180,
			Record{State: StateReconnected, At: "2026-12-23T15:02:54Z"}},
		"refused just now": {[]line{{3, mounted}, {118, stale}, {521.5, denied}}, 522,
			Record{State: StateNotAnswering, At: "2026-12-23T15:01:58Z"}},
		"refused and never blocklisted": {[]line{{3, mounted}, {118, stale}, {521.5, denied}}, 525,
			Record{State: StateReconnected, At: "2026-12-23T15:08:41Z"}},
		"gone again": {[]line{{3, mounted}, {120, stale}, {174.9, back}, {400, stale}}, 410,
			Record{State: StateNotAnswering, At: "2026-12-23T15:06:40Z"}},
		"gone again and back within its session": {[]line{{120, stale}, {174.9, back}, {400, stale}, {420, renewed}},
			430, Record{State: StateReconnected, At: "2026-12-23T15:02:54Z"}},
		"mounted afresh": {[]line{{3, mounted}, {120, stale}, {200, mounted}}, 210, Record{State: StateAnswering}},
		"stale said twice": {[]line{{120, stale}, {180, stale}}, 190,
			Record{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"blocklisted and long not replaced": {[]line{{120, stale}, {171.36, denied}, {171.63, blocked}}, 190,
			Record{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"both servers gone": {[]line{{120, stale}, {130, "ceph: mds1 caps stale"}}, 150,
			Record{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"one of two refused, the other gone": {[]line{{120, stale}, {130, "ceph: mds1 caps stale"}, {140, denied}},
			150, Record{State: StateNotAnswering, At: "2026-12-23T15:02:10Z"}},
		"refused, then gone again": {[]line{{140, denied}, {142, stale}}, 150,
			Record{State: StateNotAnswering, At: "2026-12-23T15:02:22Z"}},
		"refused, gone again and back": {[]line{{140, denied}, {142, stale}, {160, renewed}}, 170,
			Record{State: StateReconnected, At: "2026-12-23T15:02:20Z"}},
		"refused, then renewed": {[]line{{120, stale}, {140, denied}, {140.1, renewed}}, 140.2,
			Record{State: StateReconnected, At: "2026-12-23T15:02:20Z"}},
		"refused with nothing said before": {[]line{{140, denied}}, 140.1,
			Record{State: StateNotAnswering, At: "2026-12-23T15:02:20Z"}},
		"another mount's reconnection": {[]line{{120, stale}, {174.9, back}, {200, mounted}}, 210,
			Record{State: StateAnswering}},
		"another mount's refusal": {[]line{{120, stale}, {199, denied}, {200, mounted}}, 210,
			Record{State: StateAnswering}},
		"the first of two servers gone": {[]line{{120, stale}, {130, "ceph: mds1 caps stale"},
			{140, "ceph: mds1 caps renewed"}}, 150, Record{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"a restarted server": {[]line{{120, stale}, {130, "ceph: mds0 reconnect success"}}, 150,
			Record{State: StateAnswering}},
		"a kernel that names its client": {[]line{{120, "ceph: [11561156-1156-4156-8156-115611561156 9897]: " +
			"mds0 caps stale"}}, 150, Record{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}},
		"words that only hold them": {[]line{{120, "app: " + stale}, {121, stale + " now"}}, 150,
			Record{State: StateAnswering}},
	} {
		// READ WHOLE, as a service started late reads it, and as it is logged, five seconds at a time.
		whole := new(Watch)
		whole.Observe(logOf(0, tc.lines...), at(tc.now), up(tc.now))

		if got, ok := whole.Say(at(tc.now), time.Time{}); !ok || got != tc.want {
			t.Errorf("%s: read whole = %+v, %t; want %+v", name, got, ok, tc.want)
		}

		polled := new(Watch)

		for now := 0.0; now < tc.now+5; now += 5 {
			now := min(now, tc.now)

			var so []line

			for _, l := range tc.lines {
				if l.at <= now {
					so = append(so, l)
				}
			}

			polled.Observe(logOf(0, append([]line{{0, "Linux version 6.1.155"}}, so...)...), at(now), up(now))
		}

		if got, ok := polled.Say(at(tc.now), time.Time{}); !ok || got != tc.want {
			t.Errorf("%s: read as it was logged = %+v, %t; want %+v", name, got, ok, tc.want)
		}
	}
}

// A RECONNECTION IS SAID UNTIL THE AGENT IS STARTED AGAIN, OR A DAY HAS PASSED.
func TestAReconnectionIsSaidUntilTheAgentStartsAgain(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		started time.Time
		now     time.Time
		want    State
	}{
		"never started":         {time.Time{}, at(200), StateReconnected},
		"started before":        {at(10), at(200), StateReconnected},
		"started again":         {at(190), at(200), StateAnswering},
		"almost a day":          {at(10), at(180).Add(Told - time.Second), StateReconnected},
		"a day":                 {at(10), at(180).Add(Told), StateAnswering},
		"started as it dropped": {at(180), at(200), StateReconnected},
	} {
		w := new(Watch)
		w.Observe(logOf(0, line{120, stale}, line{180, back}), tc.now, tc.now.Sub(boot))

		if got, ok := w.Say(tc.now, tc.started); !ok || got.State != tc.want {
			t.Errorf("%s: %+v, %t; want %s", name, got, ok, tc.want)
		}
	}
}

// A RECORD IS DATED WHEN IT IS FIRST READ, AND A DAY IS A DAY: a guest whose kernel's clock stood
// still for hours, as one paused or restored on the same mount does, goes on saying when its home came back, and one that slept past the
// day says nothing of it.
func TestAClockThatStoodStillDoesNotMoveAReconnection(t *testing.T) {
	t.Parallel()

	for slept, want := range map[time.Duration]Record{
		3 * time.Hour:         {State: StateReconnected, At: "2026-12-23T15:03:00Z"},
		Told - 11*time.Second: {State: StateReconnected, At: "2026-12-23T15:03:00Z"},
		Told - 10*time.Second: {State: StateAnswering},
		7 * 24 * time.Hour:    {State: StateAnswering},
	} {
		w := new(Watch)
		log := logOf(0, line{120, stale}, line{180, back})
		w.Observe(log, at(185), up(185))
		w.Observe(log, at(190).Add(slept), up(190))

		if got, ok := w.Say(at(190).Add(slept), time.Time{}); !ok || got != want {
			t.Errorf("after a sleep of %s = %+v, %t; want %+v", slept, got, ok, want)
		}
	}
}

// A WATCH THAT CANNOT TELL SAYS SO: one that read nothing, or nothing lately, or missed records
// that may hold an outage's end, until the kernel says more of the home.
func TestAWatchThatCannotTellSaysSo(t *testing.T) {
	t.Parallel()

	w := new(Watch)
	if got, ok := w.Say(at(10), time.Time{}); ok {
		t.Errorf("a watch that read nothing said %+v", got)
	}

	w.Observe(logOf(1, line{3, mounted}, line{120, stale}, line{124, denied}), at(125), up(125))

	if _, ok := w.Say(at(125).Add(watchStale), time.Time{}); !ok {
		t.Error("a watch whose read is not yet too old said nothing")
	}

	if got, ok := w.Say(at(126).Add(watchStale), time.Time{}); ok {
		t.Errorf("a watch that read nothing lately said %+v", got)
	}

	// THE NEXT RECORD IS THE FOURTH: a log that begins at the fifth lost one, which may be the
	// blocklisting that followed the refusal.
	w.Observe(logOf(5, line{130, "eth0: link up"}), at(131), up(131))

	if got, ok := w.Say(at(131), time.Time{}); ok {
		t.Errorf("a watch that missed records said %+v", got)
	}

	// ONE SERVER'S RECOVERY SAYS NOTHING OF ANOTHER'S, nor of a refusal settled; an outage is said.
	for _, step := range []struct {
		seq   uint64
		at    float64
		says  string
		want  State
		after string
	}{
		{6, 140, "ceph: mds1 caps renewed", "", "another server's recovery"},
		{7, 150, denied, StateNotAnswering, "a refusal"},
		{8, 160, "eth0: link up", "", "a refusal settled"},
		{9, 170, stale, StateNotAnswering, "an outage"},
		{10, 180, renewed, "", "that server's recovery"},
		{11, 190, back, StateReconnected, "a client replaced"},
	} {
		w.Observe(logOf(step.seq, line{step.at, step.says}), at(step.at), up(step.at))

		if got, ok := w.Say(at(step.at), time.Time{}); ok != (step.want != "") || got.State != step.want {
			t.Errorf("records missed, then %s: said %+v, %t; want %q", step.after, got, ok, step.want)
		}
	}

	// A HOME MOUNTED AFRESH is whole again, whatever was missed or gone before it.
	w = new(Watch)
	w.Observe(logOf(4, line{120, stale}, line{130, mounted}), at(131), up(131))

	if got, ok := w.Say(at(131), time.Time{}); !ok || got.State != StateAnswering {
		t.Errorf("records missed, then a home mounted = %+v, %t; want answering", got, ok)
	}

	// A FIRST READ OF A LOG WHOSE BEGINNING IS GONE, a read of nothing, and one that lost a record.
	other := line{130, "eth0: link up"}
	holed := logOf(0, line{3, mounted}, other)
	holed.Lost = true

	for name, log := range map[string]kmsg.Log{"a log without its beginning": logOf(1, other), "no record": {},
		"a hole": holed} {
		w := new(Watch)
		w.Observe(log, at(131), up(131))

		if got, ok := w.Say(at(131), time.Time{}); ok {
			t.Errorf("a watch that read %s said %+v", name, got)
		}

		if log.Read && !log.Lost {
			continue
		}

		// AFTER A WHOLE ONE TOO: what it missed may be an outage's beginning, until the next whole one.
		w = new(Watch)
		w.Observe(logOf(0, line{3, mounted}), at(125), up(125))
		w.Observe(log, at(130), up(130))

		if got, ok := w.Say(at(130), time.Time{}); ok {
			t.Errorf("a watch that read %s after a whole log said %+v", name, got)
		}

		w.Observe(logOf(0, line{3, mounted}, line{128, stale}), at(135), up(135))

		if got, ok := w.Say(at(135), time.Time{}); !ok || got.State != StateNotAnswering {
			t.Errorf("a whole read after %s = %+v, %t; want not answering", name, got, ok)
		}
	}
}

// THE LOG IS READ EVERY FIVE SECONDS, and a read that failed is no read.
func TestTheWatchReadsEveryFewSeconds(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		w := new(Watch)

		var (
			reads atomic.Int64
			fails atomic.Bool
		)

		go w.run(ctx, func() (kmsg.Log, time.Duration, error) {
			reads.Add(1)

			if fails.Load() {
				return kmsg.Log{}, 0, errors.New("no log")
			}

			return logOf(0, line{0, mounted}), time.Minute, nil
		})

		time.Sleep(12 * time.Second)
		synctest.Wait()

		if _, ok := w.Say(time.Now(), time.Time{}); reads.Load() != 3 || !ok {
			t.Errorf("in 12 s the log was read %d times and the watch could tell %t, want 3 and true", reads.Load(), ok)
		}

		fails.Store(true)

		time.Sleep(watchStale)
		synctest.Wait()

		if got, ok := w.Say(time.Now(), time.Time{}); ok {
			t.Errorf("a watch whose reads failed for %s said %+v", watchStale, got)
		}
	})
}

// A READ THAT LOST RECORDS AND THEN FAILED is one that lost them: nothing is said at once, not once
// the last whole read is too old.
func TestAFailedReadThatLostRecordsSaysNothingAtOnce(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		lost, says bool
	}{"lost": {true, false}, "failed alone": {false, true}} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			w := new(Watch)

			var reads atomic.Int64

			go w.run(ctx, func() (kmsg.Log, time.Duration, error) {
				log := logOf(0, line{0, mounted})
				if reads.Add(1) == 1 {
					return log, time.Minute, nil
				}

				log.Lost = tc.lost

				return log, 0, errors.New("the log did not end")
			})

			time.Sleep(watchEvery + time.Second)
			synctest.Wait()

			if got, ok := w.Say(time.Now(), time.Time{}); ok != tc.says {
				t.Errorf("%s: said %+v, %t; want it to tell %t", name, got, ok, tc.says)
			}

			// AND NO FAILED READ IS A FRESH ONE.
			time.Sleep(watchStale)
			synctest.Wait()

			if got, ok := w.Say(time.Now(), time.Time{}); ok {
				t.Errorf("%s: said %+v once its last whole read was too old", name, got)
			}
		})
	}
}

// AN ANSWER IS READ ONLY AS A GUEST OF BILLET'S WRITES IT.
func TestAnAnswerIsReadStrictly(t *testing.T) {
	t.Parallel()

	for _, rec := range []Record{{State: StateNone}, {State: StateAnswering},
		{State: StateNotAnswering, At: "2026-12-23T15:02:00Z"}, {State: StateReconnected, At: "2026-12-23T15:02:54Z"}} {
		line, err := rec.Encode()
		if err != nil {
			t.Fatalf("encode %+v: %v", rec, err)
		}

		if got, err := ReadAnswer(strings.NewReader(string(line))); err != nil || got != rec {
			t.Errorf("%s read as %+v, %v", line, got, err)
		}
	}

	for name, raw := range map[string]string{
		"another state":          `{"state":"fine"}` + "\n",
		"no time":                `{"state":"reconnected"}` + "\n",
		"a time of its own":      `{"state":"reconnected","at":"just now, call 555"}` + "\n",
		"another zone":           `{"state":"reconnected","at":"2026-12-23T15:02:54+01:00"}` + "\n",
		"a time beside none":     `{"state":"answering","at":"2026-12-23T15:02:54Z"}` + "\n",
		"another member":         `{"state":"answering","why":"x"}` + "\n",
		"another spelling":       `{"State":"answering"}` + "\n",
		"null":                   "null\n",
		"followed by more":       `{"state":"answering"}` + "\n\n",
		"longer than its bound":  `{"state":"answering"` + strings.Repeat(" ", 200) + "}\n",
		"longer, never one line": strings.Repeat("a", 4096),
	} {
		if got, err := ReadAnswer(strings.NewReader(raw)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s read as %+v, %v; want malformed", name, got, err)
		}
	}

	for _, raw := range []string{"", `{"state":"answering"}`} {
		if got, err := ReadAnswer(strings.NewReader(raw)); err == nil || errors.Is(err, ErrMalformed) {
			t.Errorf("an answer cut short, %q, read as %+v, %v; want the stream's error", raw, got, err)
		}
	}
}
