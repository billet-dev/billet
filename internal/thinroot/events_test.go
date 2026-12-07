package thinroot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/kmsg"
	"github.com/junioryono/billet/internal/thinpool"
)

// The lines dm-thin logs as it raises each event, as kernel 7.0 words them (#1493).
const (
	outOfSpace = "switching pool to out-of-data-space (error IO) mode"
	backToRW   = "switching pool to write mode"
	lowWater   = "reached low water mark for data device: sending event."
	roomy      = "0 2097152 thin-pool 1 10/4096 10000/16384000 - rw discard_passdown error_if_no_space - 1024"
)

// launch makes each name a volume on a pool with room.
func (h *harness) launch(names ...string) {
	h.t.Helper()

	for _, name := range names {
		if _, err := h.disk.CloneRootRecording(h.t.Context(), generation, name, 0, h.recorder(name)); err != nil {
			h.t.Fatal(err)
		}
	}
}

// marked is the names the registry marks as having lost writes, read without judging the
// pool again.
func (h *harness) marked() []string {
	h.t.Helper()

	var names []string

	for _, v := range h.registry().Volumes() {
		if v.LostWrites {
			names = append(names, v.Name)
		}
	}

	return names
}

// events is the record of the pool's events, which must be there.
func (h *harness) events() Events {
	h.t.Helper()

	e, ok, err := ReadEvents(h.dir)
	if err != nil || !ok {
		h.t.Fatalf("the record of the pool's events = %+v, %v, %v", e, ok, err)
	}

	return e
}

// A POOL THAT RAN OUT OF SPACE AND GOT ROOM BACK BETWEEN TWO READINGS MARKS ITS GUESTS
// (#1493): its status reads write mode again, and only its events and the kernel's log say
// it left it; a guest whose writes failed in between would otherwise run on and could
// report success.
func TestAnEpisodeTheStatusNoLongerShowsMarksThePoolsGuests(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA, nameB)

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Fatalf("a pool with room marked %v, %v", lost, err)
	}

	h.host.raise(outOfSpace, backToRW)

	lost, err := h.disk.LostWrites(t.Context())
	if err != nil || strings.Join(lost, ",") != nameA+","+nameB {
		t.Fatalf("after an episode the status no longer shows, the marks are %v, %v; want both guests", lost, err)
	}

	if e := h.events(); e.Count != 2 || e.Unclassified != 0 || e.Boot != "boot-1" || e.Device != "252:0" {
		t.Errorf("the record after the episode = %+v", e)
	}

	// A MODE BILLET HAS NOT SEEN is the kernel's word that the pool left write mode.
	h = newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.raise("switching pool to read-only mode", backToRW)

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 {
		t.Errorf("a switch to read-only and back marked %v, %v", lost, err)
	}
}

// THE LOW-WATER EVENT IS NOT A LOSS: the pool still has room, and no write failed.
func TestALowWaterEventMarksNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.raise(lowWater)

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Errorf("a low-water event marked %v, %v", lost, err)
	}

	if e := h.events(); e.Count != 1 || e.Unclassified != 0 {
		t.Errorf("the record after a low-water event = %+v", e)
	}
}

// AN ADVANCE THE KERNEL'S LOG CANNOT ACCOUNT FOR MARKS NOTHING AND IS COUNTED (ADR-033:
// could-not-tell stops nothing): events with no lines, a log that lost a record or began
// past the record's with a line missing, and lines of another pool's device. A log that
// wrapped past the record but holds a line for every event accounts for them; a losing
// line still marks whatever else the read missed.
func TestAnEventTheLogCannotAccountForMarksNothingAndIsCounted(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name                 string
		raise                func(h *fakeHost)
		marked, unclassified bool
	}{
		{"no lines", func(h *fakeHost) { h.events += 2 }, false, true},
		{"a record lost and a line missing", func(h *fakeHost) {
			h.raise(lowWater)
			h.events++
			h.klogLost = true
		}, false, true},
		{"the log began later and a line missing", func(h *fakeHost) {
			h.klogFirst = 100
			h.raise(lowWater)
			h.events++
		}, false, true},
		{"the log wrapped and every line there", func(h *fakeHost) {
			h.klogFirst = 100
			h.raise(lowWater, lowWater)
		}, false, false},
		// THE SWITCH AWAY FROM WRITE LOST WITH THE LOG'S WRAP, the switch back still there:
		// an episode, whatever else the read holds.
		{"a switch back to write once the log wrapped", func(h *fakeHost) {
			h.klogFirst = 100
			h.events++
			h.raise(backToRW)
		}, true, false},
		// THE POOL OUT OF WRITE MODE WHEN THE RECORD WAS TAKEN, which that reading marked:
		// its switch back with the log whole is no new episode.
		{"a switch back to write with the log whole", func(h *fakeHost) {
			h.raise(backToRW)
		}, false, false},
		{"another pool's lines", func(h *fakeHost) {
			h.events += 2
			h.klog = append(h.klog, kmsg.Record{Seq: 50, Message: "device-mapper: thin: 252:7: " + outOfSpace},
				kmsg.Record{Seq: 51, Message: "device-mapper: thin: 252:7: " + backToRW})
		}, false, true},
		{"a losing line in a log that lost a record", func(h *fakeHost) {
			h.raise(outOfSpace, backToRW)
			h.events++
			h.klogLost = true
		}, true, false},
		{"lines logged a moment after their events", func(h *fakeHost) {
			h.events += 2
			h.klogLate = []kmsg.Record{{Seq: 2, Message: "device-mapper: thin: 252:0: " + outOfSpace},
				{Seq: 3, Message: "device-mapper: thin: 252:0: " + backToRW}}
		}, true, false},
	} {
		h := newHarness(t)
		h.host.status = roomy
		h.launch(nameA)

		if _, err := h.disk.LostWrites(t.Context()); err != nil {
			t.Fatal(err)
		}

		// NO PURGE OR READ RUNS BESIDE THE TEST, so the host's fields are set unlocked; raise
		// takes the host's lock itself.
		c.raise(h.host)

		lost, err := h.disk.LostWrites(t.Context())
		if err != nil || (len(lost) == 1) != c.marked {
			t.Errorf("%s: marked %v, %v; want marked %v", c.name, lost, err, c.marked)

			continue
		}

		want := 0
		if c.unclassified {
			want = 1
		}

		if h.events().Unclassified != want {
			t.Errorf("%s: %d advances counted unaccounted for, want %d", c.name, h.events().Unclassified, want)
		}

		// COUNTED ONCE: a reading with the count where it was adds nothing.
		if _, err := h.disk.LostWrites(t.Context()); err != nil {
			t.Fatal(err)
		}

		if h.events().Unclassified != want {
			t.Errorf("%s: a reading with nothing new counted it again: %+v", c.name, h.events())
		}
	}
}

// A KERNEL LOG THAT CANNOT BE READ IS NEVER RECORDED PAST: the advance is could-not-tell,
// an error that marks nothing new and counts nothing, and the next reading that reads the
// log judges it whole, so a read that failed for a moment neither leaves an episode unjudged
// nor leaves its lines for a later advance to judge against other guests. No record is
// started from a log that cannot be read either.
func TestAKernelLogThatCannotBeReadIsNeverRecordedPast(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy

	h.host.klogErr = errors.New("EPERM")
	h.launch(nameA)

	if f, ok, err := ReadFallback(h.dir); err != nil || !ok || f.Reason != FallbackUnreadable {
		t.Fatalf("a launch whose pool's events could not be judged left the fallback record %+v, %v, %v", f, ok, err)
	}

	if _, ok, err := ReadEvents(h.dir); err != nil || ok {
		t.Fatalf("a record was started from a log that could not be read: %v, %v", ok, err)
	}

	h.host.klogErr = nil
	h.launch(nameB)

	h.host.raise(outOfSpace, backToRW)
	h.host.klogErr = errors.New("EPERM")

	if lost, err := h.disk.LostWrites(t.Context()); !errors.Is(err, errLogUnread) || len(lost) != 0 {
		t.Errorf("with the log unreadable the episode answered %v, %v; want could not tell and no mark", lost, err)
	}

	if e := h.events(); e.Count != 0 || e.Unclassified != 0 {
		t.Errorf("an advance judged with the log unreadable was recorded: %+v", e)
	}

	// A LOG READ WHOLE ONCE AND NOT AGAIN, as the second read after the settle: could not
	// tell, recorded past no more than a first read that failed.
	h.host.klogErr = nil
	h.host.klog = nil
	h.host.klogLate = []kmsg.Record{{Seq: 2, Message: "device-mapper: thin: 252:0: " + outOfSpace},
		{Seq: 3, Message: "device-mapper: thin: 252:0: " + backToRW}}
	h.host.klogLateErr = errors.New("EPERM")

	if lost, err := h.disk.LostWrites(t.Context()); !errors.Is(err, errLogUnread) || len(lost) != 0 {
		t.Errorf("with the settle's read failing the episode answered %v, %v; want could not tell", lost, err)
	}

	if e := h.events(); e.Count != 0 || e.Unclassified != 0 {
		t.Errorf("an advance whose settle could not read the log was recorded: %+v", e)
	}

	h.host.klogErr = nil

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 || lost[0] != nameB {
		t.Errorf("once the log could be read the episode marked %v, %v; want %s", lost, err, nameB)
	}
}

// A LAUNCH DURING AN EPISODE IS NOT HANDED A MARKED VOLUME: an episode that happens while its
// volume is made marks every volume, its own among them, and the launch goes to the store as
// on a full pool, its volume and mark removed, rather than start a guest that would be
// stopped for an episode it was never on.
func TestALaunchDuringAnEpisodeIsNotHandedAMarkedVolume(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	// THE EPISODE DURING THE VOLUME'S MAKING: its device's creation is the moment.
	var raised bool

	h.host.onStatus = func() {
		if _, made := h.host.devices[nameB]; made && !raised {
			raised = true
			h.host.raiseLocked(outOfSpace, backToRW)
		}
	}

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
		t.Fatal(err)
	}

	if !raised {
		t.Fatal("the episode was never raised during the launch")
	}

	if _, ok := h.registry().Lookup(nameB); ok {
		t.Error("a launch during an episode kept its marked volume")
	}

	if !slices.Contains(h.store.cloned, nameB+"@"+generation) {
		t.Errorf("a launch during an episode was not made in the store: %v", h.store.cloned)
	}

	if f, ok, err := ReadFallback(h.dir); err != nil || !ok || f.Reason != FallbackFull {
		t.Errorf("the fallback record is %+v, %v, %v; want full", f, ok, err)
	}

	if got := h.marked(); !slices.Equal(got, []string{nameA}) {
		t.Errorf("the marks are %v, want the guest on the pool through the episode", got)
	}
}

// A LAUNCH WHOSE POOL'S EVENTS CANNOT BE JUDGED ONCE ITS VOLUME IS MADE GOES TO THE STORE:
// its own volume, which nothing has written to, is removed with the pool's status judged and
// not its events, so the launch is not failed by the very judgement that sent it elsewhere.
func TestALaunchWhoseEventsCannotBeJudgedAfterItsVolumeGoesToTheStore(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	var raised bool

	h.host.onStatus = func() {
		if _, made := h.host.devices[nameB]; made && !raised {
			raised = true
			h.host.raiseLocked(outOfSpace, backToRW)
			h.host.klogErr = errors.New("EPERM")
		}
	}

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
		t.Fatalf("a launch whose pool's events could not be judged once its volume was made failed: %v", err)
	}

	if _, ok := h.registry().Lookup(nameB); ok || !slices.Contains(h.store.cloned, nameB+"@"+generation) {
		t.Errorf("the launch was not made in the store, its volume removed: %v", h.store.cloned)
	}

	if f, ok, err := ReadFallback(h.dir); err != nil || !ok || f.Reason != FallbackUnreadable {
		t.Errorf("the fallback record is %+v, %v, %v; want unreadable", f, ok, err)
	}
}

// THE COUNT IS READ AGAIN AFTER THE SETTLE'S LOG: an event counted during the pause has its
// line in the log read after it, which is judged with the advance that counts it, never
// recorded past.
func TestACountThatMovesDuringTheSettleIsJudgedLater(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.events += 2
	h.host.klogLate = []kmsg.Record{{Seq: 2, Message: "device-mapper: thin: 252:0: " + outOfSpace},
		{Seq: 3, Message: "device-mapper: thin: 252:0: " + backToRW}}

	// THE THIRD READ OF THE COUNT, the settle's, finds one more.
	reads := 0
	h.host.onEvents = func() {
		reads++
		if reads == 3 {
			h.host.events++
		}
	}

	if _, err := h.disk.LostWrites(t.Context()); !errors.Is(err, errEventsMoving) {
		t.Fatalf("a count that moved during the settle answered %v", err)
	}

	if e := h.events(); e.Count != 0 {
		t.Errorf("a count that moved during the settle was recorded: %+v", e)
	}

	h.host.mu.Lock()
	h.host.onEvents = nil
	h.host.mu.Unlock()

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 {
		t.Errorf("the advance judged at the next reading marked %v, %v", lost, err)
	}
}

// A DEGRADED DISK JUDGES THE EVENTS OF THE POOL OF ITS NAME, once a volume's table proves it
// the guests' pool, as it judges its status.
func TestADegradedDiskJudgesTheEventsOfThePoolOfItsName(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	disk := h.degraded(t, func(context.Context) (*thinpool.Pool, error) { return nil, errors.New("gone") })

	h.host.mu.Lock()
	h.host.devices["billet-roots"] = "0 2097152 thin-pool /dev/nvme9n1p1 /dev/nvme9n1p2 128 0 1 error_if_no_space"
	h.host.mu.Unlock()

	if lost, err := disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Fatalf("a healthy pool answered %v, %v", lost, err)
	}

	h.host.raise(outOfSpace, backToRW)

	if lost, err := disk.LostWrites(t.Context()); err != nil || !slices.Equal(lost, []string{nameA}) {
		t.Errorf("an episode on the pool of its name marked %v, %v; want %s", lost, err, nameA)
	}
}

// A NEW BOOT, A COUNT THAT WENT BACK (another pool device) OR NO RECORD STARTS THE RECORD
// AGAIN, judging nothing from before it and keeping the count of what was never
// accounted for.
func TestANewBootOrPoolDeviceStartsTheRecordAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy

	// NO RECORD YET: the events before it are not judged, by the launch that reads the
	// pool first or by any reading after it.
	h.host.raise(outOfSpace, backToRW)
	h.launch(nameA)

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Fatalf("the first reading judged the events before it: %v, %v", lost, err)
	}

	h.host.events += 3

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	unclassified := h.events().Unclassified

	h.host.raise(outOfSpace, backToRW)
	h.disk.bootID = func() (string, error) { return "boot-2", nil }

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 {
		t.Errorf("a new boot judged the events of the last: %v, %v", lost, err)
	}

	if e := h.events(); e.Boot != "boot-2" || e.Count != h.host.events || e.Unclassified != unclassified {
		t.Errorf("the record after a new boot = %+v, want it started again at %d keeping %d", e, h.host.events,
			unclassified)
	}

	h.host.mu.Lock()
	h.host.events = 1
	h.host.mu.Unlock()

	// A NEW POOL DEVICE, never an advance of the old one's count, which it would wrap.
	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 || h.events().Count != 1 ||
		h.events().Unclassified != unclassified {
		t.Errorf("a count that went back marked %v, %v, and the record is %+v; want it started again", lost, err,
			h.events())
	}
}

// A LAUNCH JUDGES THE POOL'S EVENTS BEFORE ITS VOLUME JOINS: the guests on the pool through
// an episode are marked, never one launched after it.
func TestALaunchJudgesThePoolsEventsBeforeItsVolumeJoins(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.raise(outOfSpace, backToRW)
	h.launch(nameB)

	if got := h.marked(); !slices.Equal(got, []string{nameA}) {
		t.Errorf("after an episode and a launch the marks are %v, want only %s", got, nameA)
	}

	// THE LAUNCH THAT FOUND THE EPISODE WENT TO THE STORE, as on a full pool.
	if _, ok := h.registry().Lookup(nameB); ok || !slices.Contains(h.store.cloned, nameB+"@"+generation) {
		t.Errorf("a launch that found an episode was not made in the store: %v", h.store.cloned)
	}
}

// A LINE LOGGED BEFORE ITS EVENT IS COUNTED IS LEFT FOR THE ADVANCE THAT COUNTS IT: an
// advance with more of the pool's lines than events is accounted for, and the record goes
// on from the line that accounts for its last event, so the next advance finds its own.
func TestALineLoggedBeforeItsEventIsLeftForItsAdvance(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.raise(lowWater)
	h.host.klog = append(h.host.klog, kmsg.Record{Seq: 3, Message: "device-mapper: thin: 252:0: " + lowWater})

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 || h.events().Unclassified != 0 ||
		h.events().Seq != 2 {
		t.Fatalf("an advance with a line to spare marked %v, %v and recorded %+v; want it accounted for up to "+
			"its own line", lost, err, h.events())
	}

	h.host.events++

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 0 || h.events().Unclassified != 0 {
		t.Errorf("the advance that counts the spare line marked %v, %v and recorded %+v; want it accounted for", lost,
			err, h.events())
	}
}

// A PURGE JUDGES THE POOL'S EVENTS BEFORE IT FREES ROOM: an episode is marked before blocks
// come back, which would otherwise end the next one before anything read it.
func TestAPurgeJudgesThePoolsEventsBeforeItFreesRoom(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA, nameB)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	h.host.raise(outOfSpace, backToRW)

	var unmarkedAtFree []string

	h.host.onTrim = func(string) {
		if v, ok := h.registry().Lookup(nameB); !ok || !v.LostWrites {
			unmarkedAtFree = append(unmarkedAtFree, "trim")
		}
	}
	h.host.onDelete = func(uint32) {
		if v, ok := h.registry().Lookup(nameB); !ok || !v.LostWrites {
			unmarkedAtFree = append(unmarkedAtFree, "delete")
		}
	}

	if _, err := h.disk.purgeVolumes(t.Context(), false); err != nil {
		t.Fatal(err)
	}

	if len(unmarkedAtFree) != 0 || !slices.Contains(h.marked(), nameB) {
		t.Errorf("the purge freed room before the episode was marked (%v); marks %v", unmarkedAtFree, h.marked())
	}
}

// EVENTS THAT CANNOT BE JUDGED HIDE NO MARK AND MAKE NONE: the marks made are answered with
// the error; a launch goes to the store, as on a pool whose state cannot be read; a purge
// frees nothing.
func TestEventsThatCannotBeJudgedHideNoMark(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	h.host.status = "0 2097152 thin-pool 1 10/4096 16384000/16384000 - out_of_data_space discard_passdown error_if_no_space - 1024"
	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 {
		t.Fatalf("a full pool marked %v, %v", lost, err)
	}

	h.host.status = roomy
	h.host.eventsErr = errors.New("dmsetup: timed out")

	if lost, err := h.disk.LostWrites(t.Context()); err == nil || !slices.Equal(lost, []string{nameA}) {
		t.Errorf("with the events unreadable the marks answered %v, %v; want %s and an error", lost, err, nameA)
	}

	if _, err := h.disk.CloneRootRecording(t.Context(), generation, nameB, 0, h.recorder(nameB)); err != nil {
		t.Fatal(err)
	}

	if f, ok, err := ReadFallback(h.dir); err != nil || !ok || f.Reason != FallbackUnreadable {
		t.Errorf("a launch on a pool whose events cannot be read left the fallback record %+v, %v, %v", f, ok, err)
	}

	// A RECORD THAT CANNOT BE READ is could not tell too, and is never written over.
	h.host.eventsErr = nil
	if err := os.WriteFile(filepath.Join(h.dir, eventsFile), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := h.disk.LostWrites(t.Context()); err == nil {
		t.Error("a record of events that is not one was judged past")
	}

	if _, _, err := ReadEvents(h.dir); err == nil {
		t.Error("a record of events that is not one was written over")
	}
}

// A COUNT THAT MOVES WHILE THE KERNEL'S LOG IS READ IS JUDGED AT A LATER READING, never
// against lines that may not account for it yet.
func TestACountThatMovesWhileTheLogIsReadIsJudgedLater(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.raise(outOfSpace, backToRW)
	h.host.onEvents = func() { h.host.events++ }

	if _, err := h.disk.LostWrites(t.Context()); !errors.Is(err, errEventsMoving) {
		t.Errorf("a count that moved on every read answered %v", err)
	}

	if e := h.events(); e.Count != 0 {
		t.Errorf("a count that kept moving was recorded: %+v", e)
	}

	h.host.mu.Lock()
	h.host.onEvents = nil
	h.host.events = 2
	h.host.mu.Unlock()

	if lost, err := h.disk.LostWrites(t.Context()); err != nil || len(lost) != 1 {
		t.Errorf("once the count was still the episode marked %v, %v", lost, err)
	}
}

// STILL LOST IS THE MARK OF THE NAME AS RECORDED NOW: a discarded volume's is not, and nor
// is a new volume's of the same name, launched once the old was discarded.
func TestStillLostIsTheMarkOfTheNameAsRecordedNow(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.host.status = roomy
	h.launch(nameA)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	h.host.raise(outOfSpace, backToRW)

	if _, err := h.disk.LostWrites(t.Context()); err != nil {
		t.Fatal(err)
	}

	names := []string{nameA, "billet-unknown"}

	if still, err := h.disk.StillLost(t.Context(), names); err != nil || !slices.Equal(still, []string{nameA}) {
		t.Fatalf("a marked volume and an unrecorded name are still lost as %v, %v; want only %s", still, err, nameA)
	}

	if err := h.disk.DiscardRoot(t.Context(), nameA); err != nil {
		t.Fatal(err)
	}

	if still, err := h.disk.StillLost(t.Context(), names); err != nil || len(still) != 0 {
		t.Errorf("a discarded volume is still lost: %v, %v", still, err)
	}

	h.launch(nameA)

	if still, err := h.disk.StillLost(context.WithoutCancel(t.Context()), names); err != nil || len(still) != 0 {
		t.Errorf("a new volume of a marked name is still lost: %v, %v", still, err)
	}
}
