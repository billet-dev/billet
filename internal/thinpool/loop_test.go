package thinpool

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// loopHost stands in for the kernel's loop devices: a volume's minor by its name, and each
// loop as /sys/block/loop<n>/loop/{backing_file,dio} under sys, made by losetup's attach and
// taken by its detach unless the loop is held open (its detach then deferred, as the
// kernel's autoclear defers it).
type loopHost struct {
	t      *testing.T
	sys    string
	minors map[string]string // dm name -> minor
	held   map[string]bool   // loop name -> held open
	dio    string            // what an attached loop's dio reads, "1" when empty
	// backing, when set, is what an attached loop's backing_file reads instead of the volume.
	backing string
	// attachErr fails an attach, after it attached when attachedAnyway.
	attachErr      error
	attachedAnyway bool
	detachErr      error
	calls          []string
	next           int
	// settling is how many more reads of a loop's status answer it is being torn down, after
	// which it is gone (when gone) or answers again.
	settling map[string]int
	gone     map[string]bool
	// major is the device-mapper major the host's dmsetup answers, "252" when empty.
	major string
	// swap, for a loop, is what its backing_file reads by the time its detach reads it: its
	// number freed and taken by another attach since the listing (#1837).
	swap map[string]string
	// hang, when set, holds every read of hangLoop's status until it is closed, counting them.
	hang      chan struct{}
	hangLoop  string
	hangReads atomic.Int32
}

func newLoopHost(t *testing.T) *loopHost {
	t.Helper()

	return &loopHost{t: t, sys: t.TempDir(), minors: map[string]string{"billet-a": "7", "billet-b": "8"},
		held: map[string]bool{}}
}

func (h *loopHost) attach(backing string) string {
	h.t.Helper()

	loop := fmt.Sprintf("loop%d", h.next)
	h.next++

	dir := filepath.Join(h.sys, loop, "loop")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatal(err)
	}

	dio := h.dio
	if dio == "" {
		dio = "1"
	}

	for attr, v := range map[string]string{"backing_file": backing, "dio": dio} {
		if err := os.WriteFile(filepath.Join(dir, attr), []byte(v+"\n"), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}

	return loop
}

func (h *loopHost) run(_ context.Context, bin string, args ...string) ([]byte, error) {
	h.calls = append(h.calls, bin+" "+strings.Join(args, " "))

	switch {
	case bin == "dmsetup" && args[0] == "info":
		minor, ok := h.minors[args[len(args)-1]]
		if !ok {
			return nil, errors.New("Device does not exist.")
		}

		return []byte(cmp.Or(h.major, "252") + ":" + minor + "\n"), nil
	case bin == "losetup" && args[0] == "--find":
		name := strings.TrimPrefix(args[len(args)-1], "/dev/mapper/")
		backing := "/dev/dm-" + h.minors[name]
		if h.backing != "" {
			backing = h.backing
		}

		if h.attachErr != nil {
			if h.attachedAnyway {
				h.attach(backing)
			}

			return nil, h.attachErr
		}

		return []byte("/dev/" + h.attach(backing) + "\n"), nil
	case bin == "losetup" && args[0] == "-d":
		if h.detachErr != nil {
			return nil, h.detachErr
		}

		loop := strings.TrimPrefix(args[1], "/dev/")
		if !h.held[loop] {
			if err := os.RemoveAll(filepath.Join(h.sys, loop)); err != nil {
				h.t.Fatal(err)
			}
		}

		return nil, nil
	}

	return nil, errors.New("unexpected command " + bin)
}

func (h *loopHost) pool(t *testing.T) *Pool {
	t.Helper()

	p, err := New("billet-roots", "/dev/meta", "/dev/data", h.run)
	if err != nil {
		t.Fatal(err)
	}

	return p.WithSysBlock(h.sys).WithLoopBacking(h.backingOf).WithLoopDetach(h.detachOver)
}

// detachOver is the kernel's LOOP_CLR_FD on the descriptor a status was read from: it lets go
// of loop only while it is backed by dev, deferred while the loop is held open.
func (h *loopHost) detachOver(loop, dev string) (bool, error) {
	h.calls = append(h.calls, "detach "+loop)

	if h.detachErr != nil {
		return false, h.detachErr
	}

	if to, ok := h.swap[loop]; ok {
		if err := os.WriteFile(filepath.Join(h.sys, loop, "loop", "backing_file"), []byte(to+"\n"), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}

	backing, bound, err := h.backingOf(loop)
	if err != nil || !bound || backing != dev {
		return false, err
	}

	if !h.held[loop] {
		if err := os.RemoveAll(filepath.Join(h.sys, loop)); err != nil {
			h.t.Fatal(err)
		}
	}

	return true, nil
}

// backingOf is a loop's backing device number as the kernel's status answers it: the
// device-mapper device a backing_file names, in either form the kernel prints (`/dev/dm-<n>`,
// or `/dm-<n>` once the attaching namespace ended), any other backing a device of its own,
// and an empty backing_file nothing.
func (h *loopHost) backingOf(loop string) (string, bool, error) {
	if h.hang != nil && loop == h.hangLoop {
		h.hangReads.Add(1)
		<-h.hang
	}

	if n := h.settling[loop]; n > 0 {
		h.settling[loop] = n - 1
		if n == 1 && h.gone[loop] {
			if err := os.RemoveAll(filepath.Join(h.sys, loop)); err != nil {
				h.t.Fatal(err)
			}
		}

		return "", false, fmt.Errorf("%w: open %s: no such device or address", errLoopSettling, loop)
	}

	b, err := os.ReadFile(filepath.Join(h.sys, loop, "loop", "backing_file"))
	if err != nil {
		return "", false, err
	}

	backing := strings.TrimSpace(string(b))
	if backing == "" {
		return "", false, nil
	}

	if base := filepath.Base(backing); strings.HasPrefix(base, "dm-") {
		return "252:" + strings.TrimPrefix(base, "dm-"), true, nil
	}

	return "8:1", true, nil
}

func (h *loopHost) loops() []string {
	h.t.Helper()

	entries, err := os.ReadDir(h.sys)
	if err != nil {
		h.t.Fatal(err)
	}

	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

// A DIRECT-I/O LOOP IS HANDED OUT ONLY ONCE IT IS PROVED (#1498): over the volume's own device,
// with direct I/O; one that is not, or whose attach failed after it attached, is detached
// again and none is answered; and a volume that does not exist gets none.
func TestADirectLoopIsHandedOutOnlyOnceItIsProved(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	loop, err := h.pool(t).AttachDirectLoop(t.Context(), "billet-a")
	if err != nil || loop != "/dev/loop0" {
		t.Fatalf("AttachDirectLoop = %q, %v; want /dev/loop0", loop, err)
	}
	if !slices.Contains(h.calls, "losetup --find --show --direct-io=on /dev/mapper/billet-a") {
		t.Fatalf("the attach asked %v, want a direct-I/O loop over the volume", h.calls)
	}

	for name, spoil := range map[string]func(*loopHost){
		"over another device":       func(h *loopHost) { h.backing = "/dev/dm-9" },
		"without direct I/O":        func(h *loopHost) { h.dio = "0" },
		"attached, then refused":    func(h *loopHost) { h.attachErr, h.attachedAnyway = errors.New("ioctl failed"), true },
		"refused, nothing attached": func(h *loopHost) { h.attachErr = errors.New("no free loop") },
	} {
		h := newLoopHost(t)
		spoil(h)

		loop, err := h.pool(t).AttachDirectLoop(t.Context(), "billet-a")
		if err == nil || loop != "" {
			t.Errorf("%s: AttachDirectLoop = %q, %v; want no loop and an error", name, loop, err)
		}
		if left := h.loops(); len(left) != 0 {
			t.Errorf("%s: left %v attached, want none", name, left)
		}
	}

	h = newLoopHost(t)
	if loop, err := h.pool(t).AttachDirectLoop(t.Context(), "billet-gone"); err == nil || loop != "" {
		t.Fatalf("a volume that does not exist got %q, %v; want no loop and an error", loop, err)
	}

	// NEITHER THE POOL'S OWN DEVICE NOR A NAME BILLET DOES NOT MAKE, for either.
	for _, name := range []string{"billet-roots", "Billet A", ""} {
		h := newLoopHost(t)
		h.minors[name] = "3"

		if loop, err := h.pool(t).AttachDirectLoop(t.Context(), name); err == nil || loop != "" || len(h.calls) != 0 {
			t.Errorf("a loop over %q: %q, %v, ran %v; want none asked", name, loop, err, h.calls)
		}

		if err := h.pool(t).DetachLoops(t.Context(), name); err == nil || len(h.calls) != 0 {
			t.Errorf("the loops over %q: %v, ran %v; want none asked", name, err, h.calls)
		}
	}
}

// A VOLUME'S LOOPS ARE DETACHED, AND ONLY ITS OWN, AND NONE IS SAID GONE WHILE IT IS HELD
// (#1498): every loop over the volume is detached and the next listing proves it; another
// volume's loop is left; a loop still held open is ErrLoopHeld; a volume that does not exist
// has none; and a listing that cannot be read is an error, never none.
func TestAVolumesLoopsAreDetachedAndProvedGone(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	mine1, mine2, theirs := h.attach("/dev/dm-7"), h.attach("/dev/dm-7"),
		h.attach("/dev/dm-8")

	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); err != nil {
		t.Fatalf("DetachLoops: %v", err)
	}
	if left := h.loops(); !slices.Equal(left, []string{theirs}) {
		t.Fatalf("after the detach %v are attached, want only %s; detached %s and %s", left, theirs, mine1, mine2)
	}

	held := h.attach("/dev/dm-7")
	h.held[held] = true

	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); !errors.Is(err, ErrLoopHeld) {
		t.Fatalf("a loop held open answered %v, want ErrLoopHeld", err)
	}
	if !slices.Contains(h.calls, "detach "+held) {
		t.Fatalf("the held loop was not asked to detach: %v", h.calls)
	}

	if err := h.pool(t).DetachLoops(t.Context(), "billet-gone"); err != nil {
		t.Fatalf("a volume that does not exist answered %v, want none", err)
	}

	h = newLoopHost(t)
	h.attach("/dev/dm-7")
	if err := h.pool(t).WithSysBlock(filepath.Join(h.sys, "absent")).DetachLoops(t.Context(), "billet-a"); err == nil {
		t.Fatal("a listing that could not be read answered none")
	}

	// A LOOP WHOSE BACKING CANNOT BE READ IS NOT ONE THAT IS NOT OVER IT.
	h = newLoopHost(t)
	if err := os.MkdirAll(filepath.Join(h.sys, "loop9", "loop", "backing_file"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); err == nil {
		t.Fatal("a loop whose backing could not be read was read as none over the volume")
	}

	h = newLoopHost(t)
	h.attach("/dev/dm-7")
	h.detachErr = errors.New("losetup: permission denied")
	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); err == nil || !errors.Is(err, ErrLoopHeld) {
		t.Fatalf("a detach that failed answered %v, want its error and the loop still held", err)
	}
}

// A LOOP IS FOUND BY ITS BACKING DEVICE, WHATEVER PATH THE KERNEL PRINTS FOR IT (#1719): one a
// node process attached reads `/dm-<n>` once that process's mount namespace ended at its
// restart, and is still the volume's, detached by its purge and proved over it; a loop over
// another device of the same minor's path form is not.
func TestALoopIsFoundByItsBackingDeviceWhateverItsPathReads(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	orphan := h.attach("/dm-7")
	other := h.attach("/dm-8")

	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); err != nil {
		t.Fatalf("detaching a volume's loop whose backing reads /dm-7: %v", err)
	}

	if got := h.loops(); slices.Contains(got, orphan) || !slices.Contains(got, other) {
		t.Fatalf("the loops left are %v, want %s detached and %s, another volume's, kept", got, orphan, other)
	}

	if _, err := h.pool(t).provedLoop("/dev/"+other, "252:8"); err != nil {
		t.Errorf("a loop whose backing reads /dm-8 is not proved over device 252:8: %v", err)
	}

	if _, err := h.pool(t).provedLoop("/dev/"+other, "252:7"); err == nil {
		t.Error("a loop over 252:8 was proved over 252:7")
	}
}

// A LOOP BEING TORN DOWN IS WAITED OUT, NEVER DETACHED, AND PAST THE WAIT IS COULD-NOT-TELL
// (#1719): its open answers ENXIO while its last close or deletion runs, which says nothing of
// what it was over; one that goes within the wait lets the detach answer nil, and one that
// does not leaves it an error, never none.
func TestALoopBeingTornDownIsWaitedOutNeverReadAsNone(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	h.settling, h.gone = map[string]int{}, map[string]bool{}
	settling := h.attach("/dev/dm-8")
	h.settling[settling], h.gone[settling] = 3, true

	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); err != nil {
		t.Fatalf("a loop that finished its teardown within the wait answered %v", err)
	}

	for _, c := range h.calls {
		if strings.Contains(c, "detach "+settling) {
			t.Fatalf("a loop being torn down was detached: %v", h.calls)
		}
	}

	h = newLoopHost(t)
	h.settling = map[string]int{}
	stuck := h.attach("/dev/dm-8")
	h.settling[stuck] = 1 << 20

	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); !errors.Is(err, errLoopSettling) {
		t.Fatalf("a loop still being torn down past the wait answered %v, want could-not-tell", err)
	}
}

// A LOOP OVER ANOTHER MAJOR OF THE SAME MINOR IS NOT THE VOLUME'S: the device number is compared
// whole.
func TestALoopOverAnotherMajorIsNotTheVolumes(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	h.major = "253"
	other := h.attach("/dev/dm-7")

	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(h.loops(), other) {
		t.Fatalf("a loop over 252:7 was detached for a volume dmsetup numbers 253:7: %v", h.calls)
	}
}

// A LOOP IS LET GO OF ONLY WHILE IT IS STILL THE VOLUME'S, ON THE DESCRIPTOR THAT READ IT (#1837):
// a loop listed over the volume whose number was freed and taken by another attach before its
// detach is now another volume's, and is left attached.
func TestADetachLetsGoOfOnlyTheLoopItRead(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	reused := h.attach("/dev/dm-7")
	h.swap = map[string]string{reused: "/dev/dm-8"}

	if err := h.pool(t).DetachLoops(t.Context(), "billet-a"); err != nil {
		t.Fatalf("DetachLoops: %v", err)
	}

	if got := h.loops(); !slices.Contains(got, reused) {
		t.Errorf("the loops left are %v, want %s, another volume's by its detach, kept", got, reused)
	}

	if !slices.Contains(h.calls, "detach "+reused) {
		t.Errorf("the listed loop was not asked through its own descriptor: %v", h.calls)
	}

	for _, c := range h.calls {
		if strings.HasPrefix(c, "losetup -d") {
			t.Errorf("a loop was detached by its name: %v", h.calls)
		}
	}
}

// A LOOP WHOSE STATUS DOES NOT ANSWER WITHIN ITS BOUND IS COULD-NOT-TELL (#1837): its read stats
// its backing, which over a hung network file never answers; a listing past the bound answers
// errLoopUnread, never none, and asked again while that read still waits, answers it at once
// with no second read beside it; once the read returns, the loop is read again.
func TestALoopReadThatHangsIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	hung := h.attach("/dev/dm-8")
	h.hang, h.hangLoop = make(chan struct{}), hung

	pool := h.pool(t).WithLoopReadBound(50 * time.Millisecond)

	// WITHIN A DEADLINE OF ITS OWN, so a listing that waits out the read fails here, not at the
	// suite's timeout.
	answered := make(chan error, 1)
	go func() { answered <- pool.DetachLoops(t.Context(), "billet-a") }()

	select {
	case err := <-answered:
		if !errors.Is(err, errLoopUnread) {
			t.Fatalf("a listing whose loop's read hangs answered %v, want errLoopUnread", err)
		}
	case <-time.After(5 * time.Second):
		close(h.hang)
		t.Fatal("a listing whose loop's read hangs waited for it past its bound")
	}

	if err := pool.DetachLoops(t.Context(), "billet-a"); !errors.Is(err, errLoopUnread) {
		t.Fatalf("a listing asked again while the read waits answered %v, want errLoopUnread", err)
	}

	if n := h.hangReads.Load(); n != 1 {
		t.Errorf("the hung loop was read %d times, want once: no second read beside the first", n)
	}

	close(h.hang)

	deadline := time.Now().Add(5 * time.Second)

	for {
		err := pool.DetachLoops(t.Context(), "billet-a")
		if err == nil {
			break
		}

		if !errors.Is(err, errLoopUnread) || time.Now().After(deadline) {
			t.Fatalf("once its read returned, the listing answered %v", err)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// A LOOP AN ATTACH ANSWERED AND COULD NOT PROVE IS LET GO OF ONLY ON ITS OWN DESCRIPTOR, AND ONLY
// WHILE IT IS OVER THE DEVICE ITS READ NAMED (#1837): its number taken by another attach since
// the read leaves that loop attached, and a read that could not tell lets go of nothing by its
// name.
func TestAnUnprovedLoopIsLetGoOfOnlyAsItWasRead(t *testing.T) {
	t.Parallel()

	h := newLoopHost(t)
	h.backing = "/dev/dm-9"
	h.swap = map[string]string{"loop0": "/dev/dm-5"}

	if loop, err := h.pool(t).AttachDirectLoop(t.Context(), "billet-a"); err == nil || loop != "" {
		t.Fatalf("AttachDirectLoop = %q, %v; want no loop and an error", loop, err)
	}

	if got := h.loops(); !slices.Contains(got, "loop0") {
		t.Errorf("the loops left are %v, want loop0, another's since the read, kept", got)
	}

	if !slices.Contains(h.calls, "detach loop0") {
		t.Errorf("the unproved loop was not asked through its own descriptor: %v", h.calls)
	}

	h = newLoopHost(t)
	h.settling = map[string]int{"loop0": 1 << 20}

	if loop, err := h.pool(t).AttachDirectLoop(t.Context(), "billet-a"); err == nil || loop != "" {
		t.Fatalf("AttachDirectLoop over a loop that could not be read = %q, %v; want an error", loop, err)
	}

	for _, c := range h.calls {
		if strings.HasPrefix(c, "losetup -d") || c == "detach loop0" {
			t.Errorf("a loop whose read could not tell was let go of: %v", h.calls)
		}
	}
}
