package ceph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// NEARLY FULL IS FIVE POINTS PAST THE THRESHOLD, OR HALFWAY TO THE CEILING where that is less.
func TestWhereAPoolIsNearlyFull(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		threshold, ceiling float64
		read               bool
		want               float64
	}{
		"far below its ceiling":        {threshold: 0.75, ceiling: 0.86, read: true, want: 0.80},
		"close to its ceiling":         {threshold: 0.75, ceiling: 0.79, read: true, want: 0.77},
		"at the ceiling Ceph sets":     {threshold: 0.70, ceiling: 0.70, read: true, want: 0.70},
		"past nearfull already":        {threshold: 0, ceiling: 0, read: true, want: 0},
		"a ceiling not read":           {threshold: 0.75, want: 0.80},
		"a threshold close to the end": {threshold: 0.96, want: 0.98},
	} {
		got := nearlyFullFrom(tc.threshold, PoolReading{Ceiling: tc.ceiling, CeilingRead: tc.read})
		if math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: nearly full from %v, want %v", name, got, tc.want)
		}
	}
}

// fullPool is a client of a pool as full as *fill says, unread while it is negative, on a clock its
// waits move, whose log and count of waits it returns.
func fullPool(t *testing.T, fill *float64) (*cacheFake, *Client, *time.Time, *bytes.Buffer, *int) {
	t.Helper()

	var (
		logged bytes.Buffer
		pauses int
	)
	f := newCacheFake()
	clock := time.Now()
	f.dfAnswer = func() string {
		if *fill < 0 {
			return "{}"
		}

		return fmt.Sprintf(`{"pools":[{"name":"billet-cache","stats":{"percent_used":%v,"stored":%d}}]}`, *fill,
			int(*fill*1000))
	}
	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(f.run),
		WithLockLog(slog.New(slog.NewTextHandler(&logged, nil))), withIOPressure(
			func() (float64, bool) { return 40, true },
			func(_ context.Context, d time.Duration) bool { pauses++; clock = clock.Add(d); return true }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.clock, c.evictSettle = func() time.Time { return clock }, time.Microsecond

	return f, c, &clock, &logged, &pauses
}

const (
	saysNearlyFull = "cache pool is nearly full, so until"
	saysNoLonger   = "no longer cleared as nearly full"
)

// IT BEGINS AT ITS OWN MARK AND ENDS AT THE THRESHOLD, a reading between the two changing neither,
// and one that could not be made ends it only after nearlyFullUnread.
func TestNearlyFullBeginsAndEndsOnce(t *testing.T) {
	t.Parallel()

	fill := 0.78
	_, c, clock, logged, _ := fullPool(t, &fill)
	for i, step := range []struct {
		fill   float64
		after  time.Duration
		on     bool
		begins int
		ends   int
	}{
		{fill: 0.78},
		{fill: 0.81, after: nearlyFullLook, on: true, begins: 1},
		{fill: 0.76, after: nearlyFullLook, on: true, begins: 1},
		// NOT READ AGAIN SOONER than nearlyFullLook.
		{fill: 0.70, after: nearlyFullLook - time.Second, on: true, begins: 1},
		{fill: 0.70, after: time.Second, begins: 1, ends: 1},
		{fill: 0.78, after: nearlyFullLook, begins: 1, ends: 1},
		{fill: 0.90, after: nearlyFullLook, on: true, begins: 2, ends: 1},
		{fill: -1, after: nearlyFullLook, on: true, begins: 2, ends: 1},
		// A REFUSED READING JUST BEFORE THE MINUTE does not put the end off by another nearlyFullLook.
		{fill: -1, after: nearlyFullUnread - nearlyFullLook - time.Second, on: true, begins: 2, ends: 1},
		{fill: -1, after: time.Second, begins: 2, ends: 2},
	} {
		fill, *clock = step.fill, clock.Add(step.after)
		if on := c.lookNearlyFull(t.Context()); on != step.on || on != c.clearsNearlyFull() {
			t.Errorf("step %d, at %v: nearly full %t, want %t", i, step.fill, on, step.on)
		}
		begins, ends := strings.Count(logged.String(), saysNearlyFull), strings.Count(logged.String(), saysNoLonger)
		if begins != step.begins || ends != step.ends {
			t.Errorf("step %d: said %d times that it began and %d that it ended, want %d and %d", i, begins, ends,
				step.begins, step.ends)
		}
	}
	if !strings.Contains(logged.String(), "lasted=30s") || !strings.Contains(logged.String(), "stored_before=810 stored=700") {
		t.Errorf("the end does not say how long it lasted and what went: %s", logged.String())
	}
}

// A PURGE WAITS FOR NOTHING WHILE THE POOL IS NEARLY FULL, AND WAITS AGAIN WITHIN ITS OWN PASS once
// it is below its threshold; short of nearly full it waits as ever, and until the pool fills.
func TestAPurgeOfANearlyFullPoolWaitsForNoDisk(t *testing.T) {
	t.Parallel()

	each := int(purgeQuietMax / purgeQuietPoll)
	for name, tc := range map[string]struct {
		// fills is the pool's fill once that many deletions ran.
		fills []float64
		// waits are the pauses before each deletion.
		waits   []int
		says    string
		flipsAt int
	}{
		"past its threshold": {fills: []float64{0.78, 0.78, 0.78, 0.78}, waits: []int{each, each, each, each}},
		"nearly full":        {fills: []float64{0.82, 0.82, 0.82, 0.82}, waits: []int{0, 0, 0, 0}, says: saysNearlyFull},
		"emptied on the way": {fills: []float64{0.82, 0.82, 0.7, 0.7}, waits: []int{0, 0, each, each}, says: "deleted_on_busy_disks=2"},
		"filled while it waits": {fills: []float64{0.78, 0.78, 0.78, 0.78}, flipsAt: 3, waits: []int{3, 0, 0, 0},
			says: saysNearlyFull},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fill := tc.fills[0]
			f, c, clock, logged, pauses := fullPool(t, &fill)
			var waits []int
			before := 0
			c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if tc.flipsAt > 0 && *pauses >= tc.flipsAt {
					fill = 0.9
				}
				if slices.Contains(args, "trash") && slices.Contains(args, "rm") {
					waits, before = append(waits, *pauses-before), *pauses
					if len(waits) < len(tc.fills) && tc.flipsAt == 0 {
						fill = tc.fills[len(waits)]
					}
					*clock = clock.Add(nearlyFullLook)
				}

				return f.run(ctx, bin, args)
			}
			for i := range 4 {
				f.trash[fmt.Sprintf("id-%d", i)] = fmt.Sprintf("cache-v-%d-0123456789abcdef01234567", 1790048184+i)
			}

			if n, err := c.PurgeTrash(t.Context()); n != 4 || err != nil {
				t.Fatalf("PurgeTrash = %d, %v, want all four", n, err)
			}
			if !slices.Equal(waits, tc.waits) {
				t.Errorf("the deletions waited %v polls, want %v", waits, tc.waits)
			}
			if !strings.Contains(logged.String(), tc.says) {
				t.Errorf("it logged %q, want it to say %q", logged.String(), tc.says)
			}
		})
	}
}

// NO WAIT FOR WHAT CANNOT BE DELETED: a writer whose clone lives is kept without a wait and without
// being asked for, one whose clone is gone waits its turn, and a question unanswered is no answer.
func TestAPurgeWaitsForNothingItCannotDelete(t *testing.T) {
	t.Parallel()

	each := int(purgeQuietMax / purgeQuietPoll)
	for name, tc := range map[string]struct {
		cloned, unread bool
		answer         string
		err            error
		pauses, asks   int
	}{
		"its clone lives":    {cloned: true},
		"no clone reads it":  {pauses: each, asks: 1},
		"its clones unread":  {cloned: true, unread: true, err: errors.New("exit status 5"), pauses: each, asks: 1},
		"a list naming none": {cloned: true, unread: true, answer: `[{"image":""}]`, pauses: each, asks: 1},
		"no list":            {cloned: true, unread: true, answer: "{}", pauses: each, asks: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fill := 0.5
			f, c, _, _, pauses := fullPool(t, &fill)
			writer := "cache-v-1790048184-0123456789abcdef01234567"
			f.trash["id-w"] = writer
			child := expiredGeneration(time.Now(), 'a')
			if tc.cloned {
				// IN THE TRASH ITSELF, where only --all names it.
				f.parents[child] = "billet-cache/" + writer + "@g1"
			}
			asks := 0
			c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if slices.Contains(args, "children") && tc.unread {
					return []byte(tc.answer), tc.err
				}
				if slices.Contains(args, "trash") && slices.Contains(args, "rm") {
					asks++
				}

				return f.run(ctx, bin, args)
			}
			if _, err := c.PurgeTrash(t.Context()); err != nil {
				t.Fatalf("PurgeTrash: %v", err)
			}
			if *pauses != tc.pauses || asks != tc.asks {
				t.Errorf("it waited %d polls and asked %d times, want %d and %d", *pauses, asks, tc.pauses, tc.asks)
			}
			if _, held := c.trashHeld["billet-cache/id-w"]; held != tc.cloned {
				t.Errorf("the writer is held %t, want %t", held, tc.cloned)
			}
			if !tc.cloned || tc.unread {
				return
			}

			// DUE AS SOON AS ITS CLONE IS DELETED, as one the deletion was refused is.
			f.trash["id-c"] = strings.TrimPrefix(child, "billet-cache/")
			if n, err := c.PurgeTrash(t.Context()); n != 2 || err != nil {
				t.Errorf("with its clone in the trash: PurgeTrash = %d, %v, want both deleted", n, err)
			}
		})
	}
}

// A HOLD LASTS A SECOND SHORT OF NEARLY FULL AND FIVE FROM THERE, each finishing its removal, in both
// directions and in a superseded sweep too; and a stop ends a long one as it ends a short one.
func TestEvictionHoldsLongerWhileThePoolIsNearlyFull(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f, nodes, taken := siteOf(t, 1, 600, 600*time.Millisecond, 10*time.Millisecond)
		c, fill := nodes[0], 0.76
		var logged bytes.Buffer
		WithLockLog(slog.New(slog.NewTextHandler(&logged, nil)))(c)
		c.evictSettle = time.Millisecond
		// empties is when the pool falls below its threshold by itself, zero for never.
		// And fills is when it passes the level's mark.
		var empties, fills time.Time
		f.dfAnswer = func() string {
			now := fill
			if !empties.IsZero() && time.Now().After(empties) {
				now = 0.7
			}
			if !fills.IsZero() && time.Now().After(fills) {
				now = 0.9
			}

			return fmt.Sprintf(`{"pools":[{"name":"billet-cache","stats":{"percent_used":%v}}]}`, now)
		}
		longest := func(sweep func()) time.Duration {
			c.lockLine.mu.Lock()
			c.lockLine.stats = nil
			c.lockLine.mu.Unlock()
			sweep()
			c.lockLine.mu.Lock()
			defer c.lockLine.mu.Unlock()
			held := time.Duration(0)
			for _, use := range c.lockLine.stats {
				held = max(held, use.longestHeld)
			}

			return held
		}
		during := func(d time.Duration) func() {
			return func() {
				ctx, end := context.WithTimeout(t.Context(), d)
				defer end()
				ended(t, ctx, c.EvictSuperseded(ctx))
			}
		}

		for i, step := range []struct {
			fill        float64
			least, most time.Duration
		}{
			{fill: 0.79, least: time.Second, most: 2500 * time.Millisecond},
			{fill: 0.81, least: evictionHoldLimit, most: evictionHoldLimit + 1500*time.Millisecond},
			{fill: 0.76, least: evictionHoldLimit, most: evictionHoldLimit + 1500*time.Millisecond},
			{fill: 0.74, least: time.Second, most: 2500 * time.Millisecond},
		} {
			fill = step.fill
			long := step.least == evictionHoldLimit
			if report, err := c.EvictUnderPressure(t.Context()); err != nil || report.NearlyFull != long {
				t.Fatalf("step %d: EvictUnderPressure = %+v, %v, want nearly full %t", i, report, err, long)
			}
			if held := longest(during(40 * time.Second)); held < step.least || held > step.most {
				t.Errorf("step %d, at %v: the longest hold was %s, want %s to %s", i, step.fill, held, step.least, step.most)
			}
		}

		// MIDWAY IN A SWEEP TOO, by the reading a hold begins with.
		fill = 0.9
		if _, err := c.EvictUnderPressure(t.Context()); err != nil {
			t.Fatalf("EvictUnderPressure: %v", err)
		}
		empties = time.Now().Add(20 * time.Second)
		during(60 * time.Second)()
		// WHAT THE SWEEP HAD REMOVED BY THEN is in its end, though the sweep went on.
		if _, end, _ := strings.Cut(logged.String()[strings.LastIndex(logged.String(), saysNearlyFull):], saysNoLonger); !strings.Contains(end, " evicted=") || strings.Contains(end, " evicted=0 ") {
			t.Errorf("its end does not say what was evicted: %q", end)
		}
		if c.clearsNearlyFull() {
			t.Error("a sweep went on with long holds after the pool was below its threshold")
		}

		// AND A POOL THAT FILLS MIDWAY is cleared as nearly full from then on.
		fill, empties = 0.7, time.Time{}
		fills = time.Now().Add(20 * time.Second)
		if held := longest(during(time.Minute)); held < evictionHoldLimit || !c.clearsNearlyFull() {
			t.Errorf("a pool that filled during a sweep had holds of %s at most, want %s", held, evictionHoldLimit)
		}
		fill, fills = 0.9, time.Time{}
		if _, err := c.EvictUnderPressure(t.Context()); err != nil {
			t.Fatalf("EvictUnderPressure: %v", err)
		}
		ctx, stop := context.WithCancel(t.Context())
		before := taken(0)
		var all sync.WaitGroup
		all.Go(func() {
			if err := c.EvictSuperseded(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("the stopped sweep answered %v, want that it was cancelled", err)
			}
		})
		for range 6000 {
			if taken(0) >= before+2 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		stopped, had := time.Now(), taken(0)
		if had < before+2 {
			t.Error("the sweep removed nothing in a minute")
		}
		stop()
		all.Wait()
		if took := time.Since(stopped); took > 2*time.Second || taken(0) > had+1 {
			t.Errorf("a stop in a long hold took %s and %d removals to end it", took, taken(0)-had)
		}
	})
}

// A SWEEP'S OWN READING BEGINS IT, so a node just started does not spend its first in short holds, and
// an unread fill ends it there too, before pressure gives up on it.
func TestASweepsOwnReadingDecidesNearlyFull(t *testing.T) {
	t.Parallel()

	fill := 0.9
	_, c, clock, logged, _ := fullPool(t, &fill)
	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}
	if !c.clearsNearlyFull() {
		t.Error("a sweep that read 90 percent goes on as if the pool had room")
	}

	fill, *clock = -1, clock.Add(nearlyFullUnread)
	if _, err := c.EvictUnderPressure(t.Context()); err == nil || c.clearsNearlyFull() {
		t.Errorf("a fill unread for a minute answered %v and left the pool nearly full %t", err, c.clearsNearlyFull())
	}
	if !strings.Contains(logged.String(), saysNoLonger) {
		t.Errorf("its end was not said: %s", logged.String())
	}

	// AN OLDER READING THAT ENDED LATER decides nothing.
	c.judgeNearlyFull(*clock, PoolReading{Fill: 0.9})
	c.judgeNearlyFull(clock.Add(-time.Second), PoolReading{Fill: 0.5})
	if !c.clearsNearlyFull() {
		t.Error("a reading asked for before the last one ended it")
	}
}

// ITS WORKERS READ THE FILL ONCE BETWEEN THEM and wait for nothing, nor for each other's reading.
func TestAPurgesWorkersShareTheReading(t *testing.T) {
	t.Parallel()

	fill := 0.9
	f, c, clock, logged, _ := fullPool(t, &fill)
	var (
		mu     sync.Mutex
		reads  int
		others = make(chan struct{})
	)
	c.purgeWorkers = 4
	// THE LEVEL IS ON, and its next reading is due as the purge begins.
	if !c.lookNearlyFull(t.Context()) {
		t.Fatal("a pool at 90 percent is not nearly full")
	}
	*clock = clock.Add(nearlyFullLook)
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		// THE READING ENDS ONLY ONCE ANOTHER WORKER HAS DELETED SOMETHING.
		if slices.Contains(args, "df") {
			select {
			case <-others:
			case <-time.After(30 * time.Second):
				t.Error("no worker went on while another read the fill")
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if slices.Contains(args, "df") {
			reads++
		}
		if slices.Contains(args, "trash") && slices.Contains(args, "rm") {
			select {
			case <-others:
			default:
				close(others)
			}
		}

		return f.run(ctx, bin, args)
	}
	for i := range 12 {
		f.trash[fmt.Sprintf("id-%02d", i)] = fmt.Sprintf("cache-v-%d-0123456789abcdef01234567", 1790048184+i)
	}
	if n, err := c.PurgeTrash(t.Context()); n != 12 || err != nil {
		t.Fatalf("PurgeTrash = %d, %v, want all twelve", n, err)
	}
	if reads != 1 || strings.Count(logged.String(), saysNearlyFull) != 1 {
		t.Errorf("the fill was read %d times and the level begun %d times, want once each", reads,
			strings.Count(logged.String(), saysNearlyFull))
	}
}
