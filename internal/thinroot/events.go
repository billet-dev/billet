package thinroot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/kmsg"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/thinpool"
)

// eventsFile is the record, under the state directory, of the root pool's events this
// node has judged (#1493).
const eventsFile = "thin-pool-events.json"

// Events is the record of the root pool's device-mapper events a node has judged: the
// boot and the pool device they were counted on, the count judged, and the kernel log's
// last record read when it was; and how many advances of the count the kernel's log
// could not account for, kept across the pool's devices and boots, with when the last
// was judged. `billet check` and the node's metrics read it.
type Events struct {
	Boot             string    `json:"boot"`
	Device           string    `json:"device"`
	Count            uint64    `json:"count"`
	Seq              uint64    `json:"seq"`
	Unclassified     int       `json:"unclassified"`
	UnclassifiedLast time.Time `json:"unclassified_last,omitzero"`
}

// eventSource is a pool whose device-mapper events can be read.
type eventSource interface {
	Events(ctx context.Context) (thinpool.Events, error)
}

// eventTries is how often a judgement reads the count again when it moved while the
// kernel's log was read; logSettle how long it waits before reading a log that does not
// yet account for the count once more; kernelLogBound bounds one read of the log.
const (
	eventTries     = 3
	kernelLogBound = 2 * time.Second
)

var logSettle = 100 * time.Millisecond

// errEventsMoving is a count that moved on every read of the kernel's log, judged at
// the next reading rather than now.
var errEventsMoving = errors.New("thinroot: the root pool's events kept moving while they were read")

// judgeEvents judges the root pool's events since the record's, and marks every volume
// as having lost writes when the kernel's log says the pool switched to any mode but
// write in between, whatever its mode reads now (#1493): dm-thin leaves out-of-data-space
// mode once it has a free block, so a pool that ran out of space and got room back
// between two readings of its status says nothing of it there. The caller holds the
// lock.
//
// THE COUNT IS THE TRIGGER, THE LOG THE CLASSIFIER: every mode change raises one event
// and is logged against the pool's device number (thinpool.Events), so an advance the
// log accounts for in full is judged exactly. AN ADVANCE THE LOG CANNOT ACCOUNT FOR
// MARKS NOTHING (ADR-033: could-not-tell stops nothing): it is said loudly and counted in
// the record, which `billet check` and the metrics show.
//
// A NEW BOOT, ANOTHER POOL DEVICE, A COUNT THAT WENT BACK OR NO RECORD starts the record
// again from now, judging nothing before it: a pool device is removed only once no
// volume holds it open, so no guest wrote to the one counted before.
//
// A LOG THAT CANNOT BE READ IS NEVER RECORDED PAST: the judgement is an error, could not
// tell, and the next reading reads it again, so a read that failed for a moment neither
// leaves an episode unjudged nor leaves its lines to be judged later against guests that
// were not there. It answers whether it marked the pool's volumes.
func (d *Disk) judgeEvents(ctx context.Context, src eventSource, reg *thinpool.Registry) (bool, error) {
	boot, err := d.bootID()
	if err != nil {
		return false, fmt.Errorf("thinroot: this boot cannot be named, so the root pool's events are not judged: %w",
			err)
	}

	rec, recorded, err := ReadEvents(d.dir)
	if err != nil {
		return false, err
	}

	for try := 0; ; try++ {
		before, err := src.Events(ctx)
		if err != nil {
			return false, err
		}

		if recorded && rec.Boot == boot && rec.Device == before.Device && rec.Count == before.Count {
			return false, nil
		}

		log, logErr := d.kernelLog()

		after, err := src.Events(ctx)
		if err != nil {
			return false, err
		}

		// THE COUNT READ ON BOTH SIDES OF THE LOG, so no line is taken for an event the
		// count does not hold yet, and judged again at the next reading if it moved.
		if after != before {
			if try+1 < eventTries {
				continue
			}

			return false, errEventsMoving
		}

		if logErr != nil || !log.Read {
			return false, fmt.Errorf("%w: %w", errLogUnread, errors.Join(logErr, errors.New("it held no record")))
		}

		if !recorded || rec.Boot != boot || rec.Device != after.Device || after.Count < rec.Count {
			return false, d.startEvents(rec, boot, after, log)
		}

		return d.judgeAdvance(ctx, src, reg, rec, after, log)
	}
}

// errLogUnread is a kernel log that could not be read whole, so the pool's events since
// the record are judged at a later reading.
var errLogUnread = errors.New("thinroot: the kernel's log could not be read, so the root pool's events are not judged")

// startEvents writes a record judging nothing before now, keeping the count of advances
// never accounted for.
func (d *Disk) startEvents(rec Events, boot string, now thinpool.Events, log kmsg.Log) error {
	next := Events{Boot: boot, Device: now.Device, Count: now.Count, Seq: log.Last,
		Unclassified: rec.Unclassified, UnclassifiedLast: rec.UnclassifiedLast}

	return writeEvents(d.dir, next)
}

// judgeAdvance judges the advance of the count from rec's to now's by the kernel's log,
// read once more after logSettle when it does not account for every event yet (the
// kernel can count an event a moment before it logs it), and records it, answering
// whether it marked; a mark that cannot be made records nothing, so the next reading
// judges the same advance again.
//
// ACCOUNTED FOR is a line of the pool's for every event, after the record's sequence
// number: as many as the events once the log has wrapped past that number, and at least
// as many while it holds everything after it, since a low-water line can be logged a
// moment before its event is counted. Such a line is left for the advance that counts
// it: the record goes on from the line that accounts for this advance's last event.
//
// A SWITCH BACK TO WRITE IS AN EPISODE'S END once the log has wrapped past the record: a
// pool logs it only when it leaves another mode (measured on kernel 7.0 on 2026-12-07: no
// creation, suspend, resume or reload of a pool in write mode logs it or raises an
// event), and the line of the switch away from write may be the one the log no longer
// holds. While the log holds everything after the record, that line is there or the
// pool was already out of write mode when the record was taken, which that reading's
// status marked.
func (d *Disk) judgeAdvance(
	ctx context.Context, src eventSource, reg *thinpool.Registry, rec Events, now thinpool.Events, log kmsg.Log,
) (bool, error) {
	delta := now.Count - rec.Count
	seen := changesIn(log, rec.Seq, now.Device)

	accounted := func() bool {
		return seen.total == delta || (log.Holds(rec.Seq) && seen.total > delta)
	}

	losing := func() bool { return seen.losing || (seen.write && !log.Holds(rec.Seq)) }

	if !losing() && !accounted() {
		if !pauseFor(ctx, logSettle) {
			return false, ctx.Err()
		}

		again, err := d.kernelLog()
		if err != nil || !again.Read {
			return false, fmt.Errorf("%w: %w", errLogUnread, errors.Join(err, errors.New("it held no record")))
		}

		// THE COUNT AGAIN, AFTER THE LOG IT IS JUDGED BY: an event counted during the
		// pause has its line in the log read now, which would otherwise be recorded past
		// with its event left out of the count.
		still, err := src.Events(ctx)
		if err != nil {
			return false, err
		}

		if still != now {
			return false, errEventsMoving
		}

		log = again
		seen = changesIn(log, rec.Seq, now.Device)
	}

	next := rec
	next.Count = now.Count
	next.Seq = max(rec.Seq, log.Last)

	if seen.total > delta {
		next.Seq = seen.seqs[delta-1]
	}

	switch {
	case losing():
		if err := d.markLost(reg, "events", delta); err != nil {
			return false, err
		}
	case !accounted():
		next.Unclassified++
		next.UnclassifiedLast = time.Now().UTC()

		d.log.Error("the root pool raised device-mapper events the kernel's log cannot account for, so billet "+
			"cannot tell whether its guests lost writes; they are not stopped for it", "device", now.Device,
			"events", delta, "accounted", seen.total, "log_whole", log.Holds(rec.Seq))
	}

	marked := losing()

	if err := writeEvents(d.dir, next); err != nil {
		return marked, err
	}

	return marked, nil
}

// seenChanges is what the kernel's log says a pool did after a sequence number: how many
// lines raised an event, at which sequence numbers, whether any says it switched to a
// mode but write, and whether any says it switched back to write.
type seenChanges struct {
	total  uint64
	seqs   []uint64
	losing bool
	write  bool
}

// changesIn reads the kernel's records after seq that say the pool numbered device raised
// an event.
func changesIn(log kmsg.Log, seq uint64, device string) seenChanges {
	var seen seenChanges

	for _, r := range log.Records {
		if r.Seq <= seq {
			continue
		}

		switch thinpool.ChangeOf(r.Message, device) {
		case thinpool.ChangeLosing:
			seen.losing = true
		case thinpool.ChangeWrite:
			seen.write = true
		case thinpool.ChangeLowWater:
		case thinpool.ChangeNone:
			continue
		}

		seen.total++
		seen.seqs = append(seen.seqs, r.Seq)
	}

	return seen
}

// ReadEvents reads the record under dir: none, the record, or an error for one that is
// there and cannot be read, which is could not tell, never none.
func ReadEvents(dir string) (Events, bool, error) {
	data, err := regularfile.ReadFile(filepath.Join(dir, eventsFile), recordLimit, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return Events{}, false, nil
	}

	if err != nil {
		return Events{}, false, fmt.Errorf("thinroot: read the record of the root pool's events: %w", err)
	}

	var e Events
	if err := json.Unmarshal(data, &e); err != nil || e.Boot == "" || e.Unclassified < 0 ||
		!validDevice(e.Device) {
		return Events{}, false, errors.New("thinroot: the record of the root pool's events is not one")
	}

	return e, true, nil
}

// validDevice is a device number as dmsetup prints one, major:minor.
func validDevice(device string) bool {
	major, minor, ok := strings.Cut(device, ":")

	return ok && major != "" && minor != "" && strings.Trim(major+minor, "0123456789") == ""
}

// writeEvents installs the record durably.
func writeEvents(dir string, e Events) error {
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return err
	}

	if _, err := (durablefile.Installer{}).Install(dir, eventsFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("thinroot: write the record of the root pool's events: %w", err)
	}

	return nil
}

// readBootID names this boot, as the kernel does: the kernel log's sequence numbers start
// again at every boot.
func readBootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}

	id := strings.TrimSpace(string(data))
	if id == "" {
		return "", errors.New("the kernel named no boot")
	}

	return id, nil
}

// readKernelLog reads the kernel's log within kernelLogBound.
func readKernelLog() (kmsg.Log, error) { return kmsg.Read(kernelLogBound) }
