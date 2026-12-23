package guest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/agentguest"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/guestsecrets"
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
		_, _, err := f.once(context.Background())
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

	if _, _, err := f.once(second); !errors.Is(err, errHomeBusy) {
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

		if _, _, err := f.once(t.Context()); err != nil || flushes != tc.want {
			t.Errorf("a flush while the journal says %s = %v, begun %d times, want %d", tc.phase, err, flushes, tc.want)
		}
	}

	if err := os.WriteFile(filepath.Join(f.lock.dir, "journal"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	flushes = 0

	if _, _, err := f.once(t.Context()); err == nil || flushes != 0 {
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
}

// THE LOOP FLUSHES AT ONCE AND THEN BY WHAT EACH FLUSH TOOK, one that failed too, and says an
// outage once at each end: recovered only by a flush that worked, never by a turn that asked
// for none.
func TestTheFlusherLoopsByWhatEachFlushTook(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		broken := errors.New("input/output error")
		turns := []struct {
			took time.Duration
			err  error
		}{{0, nil}, {2 * time.Second, broken}, {0, broken}, {0, agentguest.ErrNoHome}, {time.Second, nil}, {0, nil}, {0, nil}}

		var (
			out  bytes.Buffer
			at   []time.Duration
			said []int
		)

		began := time.Now()

		f, _ := newTestFlusher(t, func(string) error {
			turn := turns[len(at)]
			at = append(at, time.Since(began))
			said = append(said, strings.Count(out.String(), "\n"))

			if len(at) == len(turns) {
				cancel()
			}

			time.Sleep(turn.took)

			return turn.err
		})
		f.log = slog.New(slog.NewTextHandler(&out, nil))

		f.run(ctx)

		// 0, +5, +2 and 20, +5, +5, +1 and 10, +5.
		if want := []time.Duration{0, 5 * time.Second, 27 * time.Second, 32 * time.Second, 37 * time.Second,
			48 * time.Second, 53 * time.Second}; !slices.Equal(at, want) {
			t.Errorf("the home was flushed at %v, want %v", at, want)
		}

		if want := []int{0, 0, 1, 1, 1, 2, 2}; !slices.Equal(said, want) {
			t.Errorf("the flusher had said %v lines before each turn, want %v:\n%s", said, want, out.String())
		}

		if !strings.Contains(out.String(), "was not flushed") || !strings.Contains(out.String(), broken.Error()) ||
			!strings.Contains(out.String(), "flushed again") {
			t.Errorf("the flusher said %q", out.String())
		}
	})
}

// A HOME BEING MOUNTED IS NOT FLUSHED BEFORE ITS MOUNT IS WHOLE: the receiver holds the
// flush's lock across a fresh mount and lets it go after, whatever became of it.
func TestAFreshMountKeepsTheFlusherOut(t *testing.T) {
	t.Parallel()

	for name, mountErr := range map[string]error{"mounted": nil, "failed": errors.New("unreachable")} {
		f := newReceiverFixture(t)
		_, document := nfsHome(t, "fs-0123456789abcdef0")

		kernel, held := f.k.kernel(), false
		mountNew := kernel.mountNew
		kernel.mountNew = func(home agentauth.GuestHome, target string, owner agentguest.HomeOwner) error {
			held = errors.Is(tryFlushLock(t, f.lock), unix.EWOULDBLOCK)

			if mountErr != nil {
				return mountErr
			}

			return mountNew(home, target, owner)
		}

		handle := mountHome(t.Context(), agentguest.HomeOwner{UID: 1001, GID: 1001}, f.held, f.journal, f.lock, kernel,
			slog.New(slog.DiscardHandler))

		if got := handle(document); (got.Outcome == guestsecrets.Mounted) != (mountErr == nil) {
			t.Errorf("%s: a push = %+v", name, got)
		}

		if !held {
			t.Errorf("%s: a flush could begin while the home was being mounted", name)
		}

		if err := tryFlushLock(t, f.lock); err != nil {
			t.Errorf("%s: the flush's lock after the mount = %v", name, err)
		}
	}
}

// tryFlushLock asks for the flush's lock once, waiting for nothing, and lets it go.
func tryFlushLock(t *testing.T, l homeLock) error {
	t.Helper()

	file, err := os.OpenFile(filepath.Join(l.dir, homeFlushLockFile), os.O_RDWR, 0)
	if err != nil {
		t.Errorf("open the flush's lock: %v", err)

		return err
	}
	defer func() { _ = file.Close() }()

	return unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}

// lateContext is a context whose deadline has passed and which has not been told yet, from
// its after'th asking on.
type lateContext struct {
	context.Context
	asked, after int
}

func (c *lateContext) Deadline() (time.Time, bool) {
	c.asked++
	if c.asked > c.after {
		return time.Now().Add(-time.Second), true
	}

	return time.Now().Add(time.Hour), true
}

// A LOCK THAT COMES FREE AS ITS ASKER'S DEADLINE PASSES IS NOT TAKEN, though the asker's
// context has not been told it ended; nor is one asked for after it passed.
func TestAHomeLockIsNotTakenPastItsAskersDeadline(t *testing.T) {
	t.Parallel()

	lock := homeLock{dir: filepath.Join(t.TempDir(), "barrier"), uid: uint32(os.Getuid())}

	for _, after := range []int{0, 1} {
		if unlock, err := lock.takeNamed(&lateContext{Context: t.Context(), after: after}, homeFlushLockFile); !errors.Is(
			err, errHomeBusy) {
			t.Errorf("a lock whose asker's deadline passed at its asking %d = %v, want refused", after, err)

			if err == nil {
				unlock()
			}
		}
	}

	unlock, err := lock.takeNamed(t.Context(), homeFlushLockFile)
	if err != nil {
		t.Fatal(err)
	}

	unlock()

	// AND LET GO OF by the one refused.
	if err := tryFlushLock(t, lock); err != nil {
		t.Errorf("the lock after it was refused = %v", err)
	}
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
