package firecracker

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/provider"
)

// A GUEST WHOSE ROOT DISK IS MARKED IS NAMED, WITH THE ROOT-POOL-FULL REASON; ONE
// STILL RUNNING poolStopRepeat LATER IS NAMED AGAIN, SO A NOTICE THE NODE COULD NOT
// ACT ON IS NEVER LOST; AN UNMARKED GUEST IS NEVER NAMED; A GUEST NO LONGER LISTED IS
// FORGOTTEN.
func TestAMarkedGuestIsNamedUntilItIsGone(t *testing.T) {
	t.Parallel()

	var s poolStops
	a, b, c := &Instance{ID: "ia", Name: "billet-a"}, &Instance{ID: "ib", Name: "billet-b"}, &Instance{ID: "ic", Name: "billet-c"}
	lost := []string{"billet-a", "billet-b"}
	now := time.Unix(1_800_000_000, 0)

	var named []string
	for range 4 {
		if n := s.next([]*Instance{a, b, c}, lost, nil, now); n != nil {
			if n.Reason != lease.RootPoolFullReason || n.Action != "root-pool-full" {
				t.Errorf("a notice for %s carried %+v", n.InstanceID, n)
			}

			named = append(named, n.InstanceID)
		}
	}

	if len(named) != 2 || named[0] != "ia" || named[1] != "ib" {
		t.Fatalf("the marked guests were named %v, want each once within the repeat", named)
	}

	if n := s.next([]*Instance{a, b, c}, lost, nil, now.Add(poolStopRepeat)); n == nil || n.InstanceID != "ia" {
		t.Errorf("a marked guest still running after the repeat was not named again: %+v", n)
	}

	if n := s.next([]*Instance{c}, lost, nil, now.Add(2*poolStopRepeat)); n != nil {
		t.Errorf("an unmarked guest was named: %+v", n)
	}

	if n := s.next([]*Instance{a}, lost, nil, now.Add(2*poolStopRepeat)); n == nil || n.InstanceID != "ia" {
		t.Errorf("a guest listed again after it went was not named at once: %+v", n)
	}
}

// A CI JOB WHOSE RULES COULD NOT BE PUT BACK IS NAMED WITH ITS OWN REASON (#1450), AFTER A FULL POOL'S,
// AND AGAIN WHILE IT RUNS; ONE THE EGRESS HOST DOES NOT NAME IS NEVER NAMED.
func TestAGuestOwedAnEndForItsRulesIsNamed(t *testing.T) {
	t.Parallel()

	var s poolStops
	a, b, c := &Instance{ID: "ia", Name: "billet-a"}, &Instance{ID: "ib", Name: "billet-b"}, &Instance{ID: "ic", Name: "billet-c"}
	now := time.Unix(1_800_000_000, 0)

	n := s.next([]*Instance{a, b, c}, []string{"billet-a"}, []string{"billet-b"}, now)
	if n == nil || n.InstanceID != "ia" || n.Reason != lease.RootPoolFullReason {
		t.Fatalf("first = %+v, want the full pool's guest", n)
	}

	n = s.next([]*Instance{a, b, c}, []string{"billet-a"}, []string{"billet-b"}, now)
	if n == nil || n.InstanceID != "ib" || n.Reason != lease.EgressUnrestoredReason || n.Action != "egress-unrestored" {
		t.Fatalf("second = %+v, want the guest whose rules could not be put back, under its own reason", n)
	}

	if n := s.next([]*Instance{a, b, c}, nil, []string{"billet-b"}, now); n != nil {
		t.Fatalf("named again within the repeat: %+v", n)
	}

	if n := s.next([]*Instance{a, b, c}, nil, []string{"billet-b"}, now.Add(poolStopRepeat)); n == nil ||
		n.InstanceID != "ib" {
		t.Fatalf("a guest still running after the repeat was not named again: %+v", n)
	}

	if n := s.next([]*Instance{c}, nil, []string{"billet-b"}, now.Add(3*poolStopRepeat)); n != nil {
		t.Fatalf("a guest nothing owes an end was named: %+v", n)
	}
}

// A PROVIDER WITH NO POOL STILL NAMES THE GUESTS ITS EGRESS HOST OWES AN END (#1450): a node whose root
// disks are Ceph's has no space watcher, and once waited for ever.
func TestNextInterruptionNamesAGuestOwedAnEndWithNoPool(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	listed := []*Instance{{ID: "ia", Name: "billet-a"}, {ID: "ib", Name: "billet-b"}}
	list := func(context.Context) ([]*Instance, error) { return listed, nil }

	var asks int

	p := &Provider{disk: noWatcherDisk{}, listForStops: list, findForStops: finder(list), endingForStops: func() []string {
		asks++
		if asks < 3 {
			return nil
		}

		return []string{"billet-b"}
	}}

	n, err := p.NextInterruption(t.Context())
	if err != nil || n == nil || n.InstanceID != "ib" || n.Reason != lease.EgressUnrestoredReason {
		t.Fatalf("a guest owed an end was answered %+v, %v", n, err)
	}

	if asks < 3 {
		t.Fatalf("asked %d times, want it asked again while nothing was owed", asks)
	}

	// A POOL BESIDE IT ASKS IT TOO, AND ONE THAT CANNOT BE READ KEEPS NOTHING FROM IT.
	for _, disk := range []*markedDisk{{}, {err: errors.New("dmsetup: timed out")}} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)

		n, err := (&Provider{disk: disk, listForStops: list, findForStops: finder(list), endingForStops: func() []string {
			return []string{"billet-a"}
		}}).NextInterruption(ctx)

		cancel()

		if err != nil || n == nil || n.InstanceID != "ia" || n.Reason != lease.EgressUnrestoredReason {
			t.Errorf("a pool answering %v with an end owed answered %+v, %v", disk.err, n, err)
		}
	}
}

// markedDisk is a root disk whose pool has marked some disks. unmarked are the names whose
// marks are gone by the time they are asked again, stillErr what asking again answers, and
// stillAsks the names each ask again was given.
type markedDisk struct {
	RootDisk
	lost      []string
	err       error
	asks      atomic.Int32
	unmarked  []string
	stillErr  error
	stillMu   sync.Mutex
	stillAsks [][]string
}

func (d *markedDisk) LostWrites(context.Context) ([]string, error) {
	d.asks.Add(1)

	return d.lost, d.err
}

func (d *markedDisk) StillLost(_ context.Context, names []string) ([]string, error) {
	d.stillMu.Lock()
	d.stillAsks = append(d.stillAsks, slices.Clone(names))
	d.stillMu.Unlock()

	if d.stillErr != nil {
		return nil, d.stillErr
	}

	var still []string

	for _, name := range names {
		if slices.Contains(d.lost, name) && !slices.Contains(d.unmarked, name) {
			still = append(still, name)
		}
	}

	return still, nil
}

// A GUEST NAMED FOR A FULL POOL IS ONE WHOSE MARK STILL STANDS ONCE THE GUESTS ARE LISTED
// (#1493): LostWrites read the marks by name before the list, and a guest whose mark went since
// (its volume discarded, its name launched again in the store or as a new volume) is not named,
// while the next one is, from one ask of every name; marks that cannot be read again name no
// guest at this poll.
func TestOnlyAGuestStillMarkedOnceListedIsNamed(t *testing.T) {
	t.Parallel()

	listed := []*Instance{{ID: "ia", Name: "billet-a"}, {ID: "ib", Name: "billet-b"}}

	disk := &markedDisk{lost: []string{"billet-a", "billet-b"}, unmarked: []string{"billet-a"}}
	p := &Provider{disk: disk}

	n := p.nextLost(t.Context(), disk, listed, disk.lost)
	if n == nil || n.InstanceID != "ib" || n.Reason != lease.RootPoolFullReason {
		t.Fatalf("named %+v, want only the guest still marked", n)
	}

	if len(disk.stillAsks) != 1 || strings.Join(disk.stillAsks[0], ",") != "billet-a,billet-b" {
		t.Errorf("the marks were asked again as %v, want every name LostWrites answered, at once", disk.stillAsks)
	}

	// THE GUEST NOT NAMED IS NAMED AT THE NEXT POLL ONCE ITS MARK STANDS, not held off for a repeat.
	disk.unmarked = nil
	if n := p.nextLost(t.Context(), disk, listed, disk.lost); n == nil || n.InstanceID != "ia" {
		t.Errorf("a guest whose mark stood at the next poll was named %+v, want ia at once", n)
	}

	unreadable := &markedDisk{lost: []string{"billet-a"}, stillErr: errors.New("the volumes stayed locked")}
	q := &Provider{disk: unreadable, log: slog.New(slog.DiscardHandler)}

	if n := q.nextLost(t.Context(), unreadable, listed, unreadable.lost); n != nil {
		t.Errorf("a guest whose mark could not be read again was named %+v", n)
	}
}

// orderedDisk is a root disk whose pool marked lost, and which writes down, in order
// with the provider's list, when it was read and asked again.
type orderedDisk struct {
	RootDisk
	lost  []string
	mu    *sync.Mutex
	steps *[]string
}

func (d orderedDisk) step(s string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	*d.steps = append(*d.steps, s)
}

func (d orderedDisk) LostWrites(context.Context) ([]string, error) {
	d.step("lost")

	return d.lost, nil
}

func (d orderedDisk) StillLost(_ context.Context, names []string) ([]string, error) {
	d.step("still")

	return names, nil
}

// THE MARKS ARE ASKED AGAIN AFTER THE GUESTS ARE LISTED (#1493), never before: a name launched
// again between the marks' read and the list is caught only by an ask after the list.
func TestNextInterruptionAsksTheMarksAgainAfterTheList(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	var (
		mu    sync.Mutex
		steps []string
	)

	disk := orderedDisk{lost: []string{"billet-b"}, mu: &mu, steps: &steps}
	list := func(context.Context) ([]*Instance, error) {
		disk.step("list")

		return []*Instance{{ID: "ib", Name: "billet-b"}}, nil
	}

	n, err := (&Provider{disk: disk, listForStops: list}).NextInterruption(t.Context())
	if err != nil || n == nil || n.InstanceID != "ib" {
		t.Fatalf("a marked guest was answered %+v, %v", n, err)
	}

	mu.Lock()
	defer mu.Unlock()

	if strings.Join(steps, ",") != "lost,list,still" {
		t.Errorf("the provider read the marks, listed and asked again in the order %v", steps)
	}
}

// THE PROVIDER NAMES A MARKED GUEST IT LISTS; IT WAITS WHILE NOTHING IS MARKED; A
// DISK WITH NO POOL NEVER ANSWERS; A DISK OR A LISTING THAT FAILS IS AN ERROR.
func TestNextInterruptionNamesTheMarkedGuests(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	listed := []*Instance{{ID: "ia", Name: "billet-a"}, {ID: "ib", Name: "billet-b"}}
	list := func(context.Context) ([]*Instance, error) { return listed, nil }

	marked := &Provider{disk: &markedDisk{lost: []string{"billet-b"}}, listForStops: list}
	if n, err := marked.NextInterruption(t.Context()); err != nil || n == nil || n.InstanceID != "ib" {
		t.Errorf("a marked guest was answered %+v, %v", n, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()

	clean := &markedDisk{}
	if n, err := (&Provider{disk: clean, listForStops: list}).NextInterruption(ctx); n != nil ||
		!errors.Is(err, context.DeadlineExceeded) || clean.asks.Load() < 2 {
		t.Errorf("a pool with nothing marked answered %+v, %v after %d asks", n, err, clean.asks.Load())
	}

	ctx, cancel = context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	if n, err := (&Provider{disk: noWatcherDisk{}}).NextInterruption(ctx); n != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a disk with no pool answered %+v, %v", n, err)
	}

	if n, err := (&Provider{disk: &markedDisk{err: errors.New("dmsetup: timed out")}, listForStops: list}).
		NextInterruption(t.Context()); n != nil || err == nil {
		t.Errorf("a pool that cannot be read answered %+v, %v", n, err)
	}

	failing := func(context.Context) ([]*Instance, error) { return nil, errors.New("jails unreadable") }
	if n, err := (&Provider{disk: &markedDisk{lost: []string{"billet-a"}}, listForStops: failing}).
		NextInterruption(t.Context()); n != nil || err == nil || !strings.Contains(err.Error(), "jails unreadable") {
		t.Errorf("a listing that failed answered %+v, %v", n, err)
	}
}

// waitingDisk is a root disk whose pool's read waits, as a read waiting on its lock does, until the
// test lets it go; entered is closed once a read has begun.
type waitingDisk struct {
	RootDisk
	entered, release chan struct{}
	once             *sync.Once
}

func (waitingDisk) StillLost(context.Context, []string) ([]string, error) { return nil, nil }

func (d waitingDisk) LostWrites(context.Context) ([]string, error) {
	d.once.Do(func() { close(d.entered) })
	<-d.release

	return nil, errors.New("the pool's lock was let go")
}

// AN END OWED WHILE A POOL'S READ WAITS IS NAMED AT THE NEXT POLL (#1450): one waiting minutes on its
// lock would otherwise let the job finish first.
func TestAnOwedEndIsNotHeldBehindAPoolsRead(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	list := func(context.Context) ([]*Instance, error) { return []*Instance{{ID: "ia", Name: "billet-a"}}, nil }

	disk := waitingDisk{entered: make(chan struct{}), release: make(chan struct{}), once: &sync.Once{}}
	t.Cleanup(func() { close(disk.release) })

	type answer struct {
		n   *provider.InterruptionNotice
		err error
	}

	got := make(chan answer, 1)

	go func() {
		// OWED ONLY ONCE THE POOL'S READ HAS BEGUN.
		n, err := (&Provider{disk: disk, listForStops: list, findForStops: finder(list), endingForStops: func() []string {
			select {
			case <-disk.entered:
				return []string{"billet-a"}
			default:
				return nil
			}
		}}).NextInterruption(t.Context())
		got <- answer{n, err}
	}()

	// A FAILURE GUARD, never the condition: the read never returns until the test ends.
	select {
	case a := <-got:
		if a.err != nil || a.n == nil || a.n.InstanceID != "ia" {
			t.Fatalf("an owed end behind a waiting pool was answered %+v, %v", a.n, a.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("an owed end waited behind a pool's read")
	}
}

// AN END OWED WHILE A LIST WAITS IS NAMED AT THE NEXT POLL (#1489): once a pool's read names a marked disk,
// List takes the host's lifecycle lock, and an end owed while it waits would otherwise wait behind it.
func TestAnOwedEndIsNotHeldBehindAList(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	entered, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })

	var once sync.Once

	instances := []*Instance{{ID: "ia", Name: "billet-a"}, {ID: "ib", Name: "billet-b"}}
	waiting := func(context.Context) ([]*Instance, error) { //nolint:unparam // a List, whose signature this stands in for
		once.Do(func() { close(entered) })
		<-release

		return instances, nil
	}
	found := func(context.Context) ([]*Instance, error) { return instances, nil } //nolint:unparam // a List

	type answer struct {
		n   *provider.InterruptionNotice
		err error
	}

	got := make(chan answer, 1)

	go func() {
		// OWED ONLY ONCE THE LIST HAS BEGUN, of another guest than the marked one.
		n, err := (&Provider{disk: &markedDisk{lost: []string{"billet-b"}}, listForStops: waiting,
			findForStops: finder(found), endingForStops: func() []string {
				select {
				case <-entered:
					return []string{"billet-a"}
				default:
					return nil
				}
			}}).NextInterruption(t.Context())
		got <- answer{n, err}
	}()

	// A FAILURE GUARD, never the condition: the list never returns until the test ends.
	select {
	case a := <-got:
		if a.err != nil || a.n == nil || a.n.InstanceID != "ia" {
			t.Fatalf("an owed end behind a waiting list was answered %+v, %v", a.n, a.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("an owed end waited behind a list")
	}
}

// ONE LIST AT A TIME (#1489): a List still waiting when a call returns is taken up by the next, never begun
// again beside it, where it would queue ahead of the stop its notice asks for.
func TestAListStillWaitingIsTakenUpByTheNextCall(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	release := make(chan struct{})

	var begun atomic.Int32

	instances := []*Instance{{ID: "ib", Name: "billet-b"}}
	waiting := func(context.Context) ([]*Instance, error) {
		begun.Add(1)
		<-release

		return instances, nil
	}

	// OWED ONCE THE FIRST LIST HAS BEGUN, AND ONLY UNTIL THE FIRST CALL HAS ANSWERED: so the first call
	// returns with its List waiting, and the next finds nothing owed.
	var owed atomic.Bool

	owed.Store(true)

	p := &Provider{disk: &markedDisk{lost: []string{"billet-b"}}, listForStops: waiting,
		findForStops: finder(func(context.Context) ([]*Instance, error) {
			return []*Instance{{ID: "ia", Name: "billet-a"}}, nil
		}),
		endingForStops: func() []string {
			if owed.Load() && begun.Load() > 0 {
				return []string{"billet-a"}
			}

			return nil
		}}

	// THE FIRST CALL NAMES THE OWED END, its List still waiting.
	if n, err := p.NextInterruption(t.Context()); err != nil || n == nil || n.InstanceID != "ia" {
		t.Fatalf("the first call answered %+v, %v", n, err)
	}

	// THE NEXT TAKES THAT LIST UP once it answers, and begins none beside it.
	owed.Store(false)

	got := make(chan *provider.InterruptionNotice, 1)

	go func() {
		n, _ := p.NextInterruption(t.Context()) //nolint:errcheck // the notice is what this asserts

		got <- n
	}()

	// A SECOND LIST, BEGUN BESIDE THE FIRST, is seen within the bound: the second call reaches its List as soon
	// as its pool read answers, at once.
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if n := begun.Load(); n > 1 {
			t.Fatalf("%d Lists were begun, want the one taken up", n)
		}
	}

	close(release)

	select {
	case n := <-got:
		if n == nil || n.InstanceID != "ib" {
			t.Fatalf("the next call answered %+v, want the marked guest", n)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the next call never took the List up")
	}
}

// finder is Find over what list answers, as the provider's own Find answers one name.
func finder(list func(context.Context) ([]*Instance, error)) func(context.Context, string) (*Instance, bool, error) {
	return func(ctx context.Context, name string) (*Instance, bool, error) {
		instances, err := list(ctx)
		if err != nil {
			return nil, false, err
		}

		for _, inst := range instances {
			if inst.Name == name {
				return inst, true, nil
			}
		}

		return nil, false, nil
	}
}

// AN OWED END IS FOUND BY ITS OWN NAME, AND ONE THAT CANNOT BE FOUND KEEPS NO OTHER BACK (#1450): the
// provider's List takes every jail, and one that cannot be read would hold every stop.
func TestAnOwedEndIsFoundByItsName(t *testing.T) {
	t.Parallel()

	find := func(_ context.Context, name string) (*Instance, bool, error) {
		if name == "billet-a" {
			return nil, false, errors.New("its jail cannot be read")
		}

		return &Instance{ID: "i" + strings.TrimPrefix(name, "billet-"), Name: name}, true, nil
	}

	p := &Provider{disk: noWatcherDisk{}, findForStops: find, endingForStops: func() []string {
		return []string{"billet-a", "billet-b"}
	}, listForStops: func(context.Context) ([]*Instance, error) {
		return nil, errors.New("a jail nothing owes an end cannot be read")
	}}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	n, err := p.NextInterruption(ctx)
	if err != nil || n == nil || n.InstanceID != "ib" {
		t.Fatalf("answered %+v, %v, want the owed end that could be found", n, err)
	}
}

// ONE POOL READ AT A TIME, ACROSS CALLS (#1450): a read a call left waiting on its lock is the next
// call's, never begun again beside it.
func TestAPoolReadIsNeverBegunBesideOneInFlight(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	var reads atomic.Int32

	release := make(chan struct{})
	disk := countingDisk{reads: &reads, release: release}

	// OWED AT EVERY CALL'S SECOND POLL ONLY, so each call reaches the pool's read before it answers.
	var polls atomic.Int32

	p := &Provider{disk: disk, findForStops: func(_ context.Context, name string) (*Instance, bool, error) {
		return &Instance{ID: "i-" + name, Name: name}, true, nil
	}, endingForStops: func() []string {
		if polls.Add(1)%2 == 1 {
			return nil
		}

		return []string{"billet-a"}
	}}

	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)

		n, err := p.NextInterruption(ctx)

		cancel()

		if err != nil || n == nil {
			t.Fatalf("answered %+v, %v", n, err)
		}

		p.poolStops = poolStops{}
	}

	close(release)

	if got := reads.Load(); got != 1 {
		t.Fatalf("the pool was read %d times while one read was in flight", got)
	}
}

// countingDisk is a root disk whose pool's reads are counted and wait until released.
type countingDisk struct {
	RootDisk
	reads   *atomic.Int32
	release chan struct{}
}

func (countingDisk) StillLost(context.Context, []string) ([]string, error) { return nil, nil }

func (d countingDisk) LostWrites(context.Context) ([]string, error) {
	d.reads.Add(1)
	<-d.release

	return nil, nil
}

// noWatcherDisk is a root disk without a pool.
type noWatcherDisk struct{ RootDisk }
