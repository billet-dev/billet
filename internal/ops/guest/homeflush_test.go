package guest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentguest"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestcheckout"
)

// newTestFlusher is a flusher over a test's own barrier directory whose flush is flush, and
// the home its suspension's barrier acts on under the same locks.
func newTestFlusher(t *testing.T, flush func(string) error) (*homeFlusher, barrierHome) {
	t.Helper()

	lock := homeLock{dir: filepath.Join(t.TempDir(), "barrier"), uid: uint32(os.Getuid())}
	f := &homeFlusher{target: "/home/of/the/owner", lock: lock,
		barrier: guestcheckout.FileJournal{Dir: lock.dir, UID: lock.uid}, flush: flush,
		log: slog.New(slog.DiscardHandler)}

	return f, barrierHome{lock: lock}
}

// A FLUSH UNDER WAY IS WAITED FOR BY A SUSPEND AND BY NOTHING ELSE: the barrier's wait ends
// with its bound while the flush is in the kernel and at once when it is not, no second flush
// joins it, and the home's own lock, which every mount and unmount takes, stays free.
func TestAFlushUnderWayHoldsOnlyItsOwnLock(t *testing.T) {
	t.Parallel()

	started, release := make(chan struct{}), make(chan struct{})

	var flushes atomic.Int32

	f, home := newTestFlusher(t, func(target string) error {
		if target != "/home/of/the/owner" {
			t.Errorf("the flush was of %s", target)
		}

		if flushes.Add(1) == 1 {
			close(started)
			<-release
		}

		return nil
	})

	done := make(chan error, 1)

	go func() {
		_, err := f.once(context.Background())
		done <- err
	}()

	<-started

	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if err := home.Flushed(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a suspend's wait for a flush under way = %v, want its bound", err)
	}

	second, cancelSecond := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancelSecond()

	if _, err := f.once(second); !errors.Is(err, errHomeBusy) {
		t.Errorf("a second flush beside one under way = %v, want refused", err)
	}

	held, cancelHeld := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelHeld()

	if unlock, err := f.lock.take(held); err != nil {
		t.Errorf("the home's lock during a flush = %v, want free", err)
	} else {
		unlock()
	}

	close(release)

	if err := <-done; err != nil {
		t.Errorf("the flush = %v", err)
	}

	after, cancelAfter := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelAfter()

	if err := home.Flushed(after); err != nil || flushes.Load() != 1 {
		t.Errorf("a suspend's wait once the flush returned = %v, after %d flushes", err, flushes.Load())
	}
}

// NO FLUSH BEGINS WHILE A SUSPENSION'S BARRIER HOLDS THE GUEST, in any phase, nor while its
// journal cannot be read; and one begins again once the guest is let go.
func TestNoFlushBeginsWhileTheBarrierHoldsTheGuest(t *testing.T) {
	t.Parallel()

	const attempt = "0123456789abcdef0123456789abcdef"

	flushes := 0
	f, _ := newTestFlusher(t, func(string) error {
		flushes++

		return nil
	})

	for _, tc := range []struct {
		phase guestcheckout.Phase
		want  int
	}{
		{guestcheckout.PhaseFreezing, 0},
		{guestcheckout.PhaseFrozen, 0},
		{guestcheckout.PhaseIdle, 1},
	} {
		j := guestcheckout.Journal{Phase: tc.phase}
		if tc.phase != guestcheckout.PhaseIdle {
			j.Attempt = attempt
		}

		if err := f.barrier.Store(j); err != nil {
			t.Fatalf("store %s: %v", tc.phase, err)
		}

		flushes = 0

		if _, err := f.once(t.Context()); err != nil || flushes != tc.want {
			t.Errorf("a flush while the journal says %s = %v, begun %d times, want %d", tc.phase, err, flushes, tc.want)
		}
	}

	if err := os.WriteFile(filepath.Join(f.lock.dir, "journal"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	flushes = 0

	if _, err := f.once(t.Context()); err == nil || flushes != 0 {
		t.Errorf("a flush whose journal cannot be read = %v, begun %d times", err, flushes)
	}
}

// THE NEXT FLUSH WAITS TEN TIMES AS LONG AS THE LAST TOOK, never less than five seconds and
// never more than five minutes.
func TestAFlushBacksOffByWhatTheLastOneTook(t *testing.T) {
	t.Parallel()

	for took, want := range map[time.Duration]time.Duration{
		0:                      5 * time.Second,
		20 * time.Millisecond:  5 * time.Second,
		500 * time.Millisecond: 5 * time.Second,
		2 * time.Second:        20 * time.Second,
		20 * time.Second:       200 * time.Second,
		6 * time.Minute:        5 * time.Minute,
	} {
		if got := homeFlushWait(took); got != want {
			t.Errorf("after a flush of %s the next waits %s, want %s", took, got, want)
		}
	}

	// AND ONE THAT FAILED SAYS WHAT IT TOOK, so a home whose storage is gone is backed off too.
	f, _ := newTestFlusher(t, func(string) error {
		time.Sleep(20 * time.Millisecond)

		return errors.New("input/output error")
	})

	if took, err := f.once(t.Context()); err == nil || took < 20*time.Millisecond {
		t.Errorf("a flush that failed = %s, %v; want its error and how long it took", took, err)
	}

	// NO HOME IS NO FAILURE, and nothing to back off from.
	f, _ = newTestFlusher(t, func(string) error { return agentguest.ErrNoHome })

	if took, err := f.once(t.Context()); err != nil || took != 0 {
		t.Errorf("a flush with no home = %s, %v", took, err)
	}
}

// THE LOOP FLUSHES AT ONCE, SAYS A FAILURE, and ends with its context.
func TestTheFlusherSaysAFailureAndEndsWhenAsked(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	flushes := 0
	f, _ := newTestFlusher(t, func(string) error {
		flushes++

		return errors.New("input/output error")
	})

	said := &cancellingLog{cancel: cancel}
	f.log = slog.New(slog.NewTextHandler(said, nil))

	f.run(ctx)

	if flushes != 1 {
		t.Errorf("the failure was said after %d flushes, want the first", flushes)
	}

	if !strings.Contains(said.String(), "was not flushed") || !strings.Contains(said.String(), "input/output error") {
		t.Errorf("a flush that failed was said as %q", said.String())
	}
}

// cancellingLog ends its context once something is written.
type cancellingLog struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (l *cancellingLog) Write(p []byte) (int, error) {
	defer l.cancel()

	return l.Buffer.Write(p)
}

// THE FLUSHER IS BUILT ON THE BARRIER'S OWN LOCK, JOURNAL AND CGROUP, and asks the guest's own
// kernel: on any other the two would never see each other.
func TestTheFlusherIsWiredToTheBarrier(t *testing.T) {
	t.Parallel()

	f := newHomeFlusher("/var/lib/billet/home", slog.New(slog.DiscardHandler))
	b := newCheckoutBarrier("/var/lib/billet/home", agentguest.HomeOwner{UID: 1001, GID: 1001}, "agent.service")

	home, ok := b.Home.(barrierHome)
	if !ok {
		t.Fatalf("the barrier's home is a %T", b.Home)
	}

	if f.lock != home.lock || f.barrier != b.Journal || f.target != home.target {
		t.Errorf("the flusher has %+v and %+v at %s, the barrier %+v and %+v at %s", f.lock, f.barrier, f.target,
			home.lock, b.Journal, home.target)
	}

	if reflect.ValueOf(f.flush).Pointer() != reflect.ValueOf(agentguest.FlushHome).Pointer() {
		t.Error("the flusher does not ask the guest's own kernel")
	}
}

// `billet guest home flush` REACHES THE FLUSHER, refusing a target that is no absolute path.
func TestTheHomeFlushCommandIsReached(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out}

	if err := home(t.Context(), env, []string{"flush", "--target", "home"}); err == nil ||
		!strings.Contains(err.Error(), "not an absolute path") {
		t.Errorf("a relative target = %v", err)
	}
}
