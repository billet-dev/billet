package guestmicrovm

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/kmsg"
)

const cpuIceLake = "Intel(R) Xeon(R) Processor"

// captured is the kernel's log as a MicroVM's look read it at /ready, from a real one
// (2026-12-08, woei282-c2-all, boot 5bed6beb): the lineage's records, its inherited reseed
// at 11.855788 s among them, up to the look's last record.
func captured() []kmsg.Record {
	return []kmsg.Record{
		{Seq: 0, Micros: 0, Message: "Linux version 6.1.189-236.400.amzn2023.x86_64.microvm"},
		{Seq: 73, Micros: 9074, Message: "random: crng init done"},
		{Seq: 247, Micros: 131118, Message: "vmclock AMZNC10C:00: vmclock0: registered miscdev"},
		{Seq: 379, Micros: 11855788, Message: kmsg.ForkReseed},
		{Seq: 401, Micros: 22960000, Message: "the look's last record"},
	}
}

// restored is what a restore of that capture adds before /run, as one did (2026-12-08):
// Lambda's drop_caches, then the kernel's one reseed.
func restored() []kmsg.Record {
	return []kmsg.Record{
		{Seq: 402, Micros: 23154961, Message: "sysctl (459): drop_caches: 3"},
		{Seq: 403, Micros: 23498527, Message: kmsg.ForkReseed},
	}
}

// kernel is a guest's kernel as a proof reads it, each read a function so a test can move
// it between reads.
type kernel struct {
	gen     atomic.Uint32
	records func() []kmsg.Record
	lost    bool
	unread  bool
	first   uint64
	cpu     string
	genErr  error
	logErr  error
}

func (k *kernel) source() Source {
	return Source{
		Generation: func() (uint32, error) { return k.gen.Load(), k.genErr },
		Log: func() (kmsg.Log, error) {
			if k.logErr != nil {
				return kmsg.Log{}, k.logErr
			}

			rs := k.records()

			return kmsg.Log{Records: rs, First: k.first, Last: rs[len(rs)-1].Seq, Read: !k.unread, Lost: k.lost}, nil
		},
		CPU: func() (string, error) { return k.cpu, nil },
	}
}

// atLook is a kernel as at the look: generation 1, the captured log.
func atLook() *kernel {
	k := &kernel{records: captured, cpu: cpuIceLake}
	k.gen.Store(1)

	return k
}

func takeLook(t *testing.T) Look {
	t.Helper()

	look, err := TakeLook(atLook().source())
	if err != nil {
		t.Fatalf("TakeLook: %v", err)
	}

	if look.Generation != 1 || look.Seq != 401 || look.Snapshot == "" {
		t.Fatalf("the look is %+v", look)
	}

	return look
}

// restoredKernel is the capture restored: generation 2 and its records.
func restoredKernel() *kernel {
	k := &kernel{records: func() []kmsg.Record { return append(captured(), restored()...) }, cpu: cpuIceLake}
	k.gen.Store(2)

	return k
}

const (
	short = 50 * time.Millisecond
	tick  = 5 * time.Millisecond
)

// A RESTORE'S ONE FORK IS PROVED: the counter one past the look, one reseed of the kernel's
// since it, and the log up to it the look's snapshot.
func TestARestoresOneForkIsProved(t *testing.T) {
	t.Parallel()

	look := takeLook(t)

	p, err := Prove(t.Context(), restoredKernel().source(), look, short, tick)
	if err != nil {
		t.Fatalf("Prove: %v", err)
	}

	if p.Generation != 2 || p.Fork != restored()[1] || p.Snapshot != look.Snapshot {
		t.Errorf("proved %+v", p)
	}
}

// THE FAILURE CASES #1583 NAMES, each fed to the proof as the kernel state that case leaves,
// and each refused with the refusal it is.
func TestEveryFailureCaseIsRefused(t *testing.T) {
	t.Parallel()

	look := takeLook(t)

	for _, tc := range []struct {
		name string
		set  func(k *kernel)
		want error
	}{
		{name: "the log unread", set: func(k *kernel) { k.unread = true }, want: ErrCouldNotTell},
		{name: "a log that ends before the look", set: func(k *kernel) {
			k.records = func() []kmsg.Record { return captured()[:3] }
		}, want: ErrCouldNotTell},
		{name: "a fork between the look and the capture, leaving one reseed too many", set: func(k *kernel) {
			k.records = func() []kmsg.Record {
				return append(captured(), kmsg.Record{Seq: 402, Micros: 22990000, Message: kmsg.ForkReseed},
					kmsg.Record{Seq: 403, Micros: 23498527, Message: kmsg.ForkReseed})
			}
		}, want: ErrNotOneFork},
		{name: "the counter two past the look", set: func(k *kernel) { k.gen.Store(3) }, want: ErrNotOneFork},
		{name: "the counter read as zero", set: func(k *kernel) { k.gen.Store(0) }, want: ErrCouldNotTell},
		{name: "only the lineage's inherited reseed", set: func(k *kernel) { k.records = captured }, want: ErrNoFork},
		{name: "a fork signal seen with no reseed logged", set: func(k *kernel) {
			k.records = func() []kmsg.Record { return append(captured(), restored()[0]) }
		}, want: ErrNoFork},
		{name: "a reseed with the counter as at the look", set: func(k *kernel) { k.gen.Store(1) }, want: ErrNoFork},
		{name: "the counter unreadable", set: func(k *kernel) { k.genErr = errors.New("EPERM") }, want: ErrCouldNotTell},
		{name: "the log unreadable", set: func(k *kernel) { k.logErr = errors.New("EPERM") }, want: ErrCouldNotTell},
		{name: "a record overrun since the look", set: func(k *kernel) { k.lost = true }, want: ErrCouldNotTell},
		{name: "records evicted from the log's start", set: func(k *kernel) { k.first = 74 }, want: ErrCouldNotTell},
		{name: "the CPU's model unread", set: func(k *kernel) { k.cpu = "" }, want: ErrCouldNotTell},
		{name: "a snapshot of the other CPU generation", set: func(k *kernel) { k.cpu = "Intel(R) Xeon(R) @ 2.90GHz" },
			want: ErrOtherSnapshot},
		{name: "a snapshot whose inherited reseed was logged apart", set: func(k *kernel) {
			k.records = func() []kmsg.Record {
				rs := append(captured(), restored()...)
				rs[3].Micros = 11863987

				return rs
			}
		}, want: ErrOtherSnapshot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			k := restoredKernel()
			tc.set(k)

			// WHAT NO MOMENT CHANGES IS ANSWERED AT ONCE: only no fork yet is waited for, and a
			// refusal that waited is one that took past a second of a three-second bound.
			wait := 3 * time.Second
			if errors.Is(tc.want, ErrNoFork) {
				wait = short
			}

			began := time.Now()

			p, err := Prove(t.Context(), k.source(), look, wait, tick)
			if !errors.Is(err, tc.want) || p != (Proof{}) {
				t.Errorf("Prove = %+v, %v; want %v", p, err, tc.want)
			}

			if !errors.Is(tc.want, ErrNoFork) && time.Since(began) > time.Second {
				t.Errorf("Prove waited %s for a refusal no moment changes", time.Since(began))
			}

			for _, other := range []error{ErrCouldNotTell, ErrNoFork, ErrNotOneFork, ErrOtherSnapshot} {
				if !errors.Is(tc.want, other) && errors.Is(err, other) {
					t.Errorf("Prove = %v, which is also %v", err, other)
				}
			}
		})
	}
}

// THE LOOK'S OWN RECORD IS NOT SINCE IT: a capture whose last record is the lineage's reseed
// counts only the restore's.
func TestTheLooksOwnRecordIsNotCounted(t *testing.T) {
	t.Parallel()

	atReseed := func() []kmsg.Record { return captured()[:4] }

	k := atLook()
	k.records = atReseed

	look, err := TakeLook(k.source())
	if err != nil || look.Seq != 379 {
		t.Fatalf("a look whose last record is a reseed: %+v, %v", look, err)
	}

	r := restoredKernel()
	r.records = func() []kmsg.Record { return append(atReseed(), restored()...) }

	if p, err := Prove(t.Context(), r.source(), look, short, tick); err != nil || p.Fork != restored()[1] {
		t.Errorf("a restore of a capture ending at a reseed: %+v, %v", p, err)
	}
}

// A RECORD A PROCESS WRITES IS NEVER THE KERNEL'S: a reseed's words logged to /dev/kmsg by a
// process, root's included, carry a facility of their own, so no read of the log counts it.
func TestAReseedAProcessLogsIsNeverCounted(t *testing.T) {
	t.Parallel()

	if _, ok := kmsg.Parse([]byte("14,404,23600000,-;" + kmsg.ForkReseed)); ok {
		t.Error("a record of the user facility with a reseed's words parsed as the kernel's")
	}

	r, ok := kmsg.Parse([]byte("5,403,23498527,-;" + kmsg.ForkReseed))
	if !ok || r != restored()[1] {
		t.Errorf("the kernel's own reseed parsed as %+v, %t", r, ok)
	}
}

// WHAT THE KERNEL HAS NOT DELIVERED YET IS WAITED FOR, within the bound: the counter moving
// or the reseed logged after the first read is a fork proved.
func TestAProofWaitsForWhatTheKernelHasNotDelivered(t *testing.T) {
	t.Parallel()

	look := takeLook(t)

	var reads atomic.Int32

	k := restoredKernel()
	k.gen.Store(1)
	k.records = func() []kmsg.Record {
		// THE COUNTER MOVES AND THE RESEED IS LOGGED on the third read.
		if reads.Add(1) < 3 {
			return append(captured(), restored()[0])
		}

		k.gen.Store(2)

		return append(captured(), restored()...)
	}

	if _, err := Prove(t.Context(), k.source(), look, time.Second, tick); err != nil {
		t.Errorf("a fork the kernel delivered on the third read: %v", err)
	}

	if reads.Load() < 3 {
		t.Errorf("the proof read the log %d times", reads.Load())
	}
}

// A RESEED THE KERNEL LOGS AFTER THE COUNTER MOVED IS WAITED FOR: a fork signal seen before
// the reseed is no proof yet, and the reseed logged within the bound is.
func TestAProofWaitsForAReseedAfterTheCounterMoved(t *testing.T) {
	t.Parallel()

	look := takeLook(t)

	var reads atomic.Int32

	k := restoredKernel()
	k.records = func() []kmsg.Record {
		if reads.Add(1) < 3 {
			return append(captured(), restored()[0])
		}

		return append(captured(), restored()...)
	}

	if p, err := Prove(t.Context(), k.source(), look, time.Second, tick); err != nil || p.Fork != restored()[1] {
		t.Errorf("a reseed logged on the third read after the counter moved = %+v, %v", p, err)
	}

	if reads.Load() < 3 {
		t.Errorf("the proof read the log %d times", reads.Load())
	}
}

// A REFUSAL NO MOMENT CHANGES IS ANSWERED AT ONCE, never waited out; and an ended context
// ends a wait as could-not-tell.
func TestARefusalIsNotWaitedOut(t *testing.T) {
	t.Parallel()

	look := takeLook(t)

	k := restoredKernel()
	k.gen.Store(3)

	began := time.Now()
	if _, err := Prove(t.Context(), k.source(), look, time.Hour, tick); !errors.Is(err, ErrNotOneFork) ||
		time.Since(began) > 10*time.Second {
		t.Errorf("a counter two past the look answered %v after %s", err, time.Since(began))
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	waiting := restoredKernel()
	waiting.gen.Store(1)

	if _, err := Prove(ctx, waiting.source(), look, time.Hour, tick); !errors.Is(err, ErrCouldNotTell) ||
		!errors.Is(err, context.Canceled) {
		t.Errorf("a wait under an ended context answered %v", err)
	}
}

// A LOOK IS TAKEN ONLY WHOLE: a log not read from its first record, overrun, or a CPU or a
// counter unread is no look, so no snapshot is taken from it.
func TestALookIsTakenOnlyWhole(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(k *kernel){
		"evicted":    func(k *kernel) { k.first = 74 },
		"overrun":    func(k *kernel) { k.lost = true },
		"no CPU":     func(k *kernel) { k.cpu = "" },
		"no counter": func(k *kernel) { k.genErr = errors.New("ENOENT") },
		"no log":     func(k *kernel) { k.logErr = errors.New("EPERM") },
		"unread":     func(k *kernel) { k.unread = true },
	} {
		k := atLook()
		set(k)

		if look, err := TakeLook(k.source()); !errors.Is(err, ErrCouldNotTell) || look != (Look{}) {
			t.Errorf("%s: %+v, %v", name, look, err)
		}
	}

	// THE SNAPSHOT IS NAMED BY EVERY RECORD UP TO THE LOOK AND THE CPU, and by nothing after.
	a, b := atLook(), atLook()
	b.records = func() []kmsg.Record { return append(captured(), restored()...) }

	la, _ := TakeLook(a.source()) //nolint:errcheck // the snapshot is the assertion
	if got := snapshot(b.records(), la.Seq, cpuIceLake); got != la.Snapshot {
		t.Error("records after the look changed the snapshot's name")
	}

	rs := captured()
	rs[1].Message = "random: crng init done "

	if snapshot(rs, la.Seq, cpuIceLake) == la.Snapshot {
		t.Error("a record's message up to the look changed and the snapshot's name did not")
	}

	renumbered := captured()
	renumbered[1].Seq = 74

	if snapshot(renumbered, la.Seq, cpuIceLake) == la.Snapshot || !slices.Equal(captured()[2:], renumbered[2:]) {
		t.Error("a record's number up to the look changed and the snapshot's name did not")
	}

	if snapshot(captured(), la.Seq+1, cpuIceLake) == la.Snapshot {
		t.Error("the look's last record changed and the snapshot's name did not")
	}
}

// A COUNTER AT ZERO IS NONE READ, which is what holds its wrap: a look at its last value
// never takes the zero it wraps to for the one past it, and a look at zero is none.
func TestACounterAtZeroIsNoneRead(t *testing.T) {
	t.Parallel()

	look := takeLook(t)
	look.Generation = math.MaxUint32

	k := restoredKernel()
	k.gen.Store(0)

	if p, err := Prove(t.Context(), k.source(), look, short, tick); !errors.Is(err, ErrCouldNotTell) || p != (Proof{}) {
		t.Errorf("a counter at zero after a look at its last value = %+v, %v", p, err)
	}

	zero := atLook()
	zero.gen.Store(0)

	if l, err := TakeLook(zero.source()); !errors.Is(err, ErrCouldNotTell) || l != (Look{}) {
		t.Errorf("a look at a counter of zero = %+v, %v", l, err)
	}
}
