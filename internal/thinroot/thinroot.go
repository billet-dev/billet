// Package thinroot is a Firecracker node's root disks as thin volumes on a pool it
// owns, over an origin clone of each generation in the site's Ceph store
// (ADR-033). A Disk is a firecracker.RootDisk by its methods, as the Ceph store
// is, so the provider imports neither; internal/app chooses which a node uses.
package thinroot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/kmsg"
	"github.com/billet-dev/billet/internal/psi"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinpool"
)

// Store is what a Disk asks of the site's Ceph store: the generation questions every
// root disk answers, the origin calls, the clone a launch the pool cannot take is made
// as, and the discard and purge of the RBD clones a node made before its root disks
// moved to a pool, or while its pool could not take them.
type Store interface {
	ResolveGeneration(ctx context.Context, image, guestContract string) (string, error)
	CloneRoot(ctx context.Context, image, name string, capacity config.ByteSize) (string, error)
	KernelFor(ctx context.Context, image, generation string) (string, bool, error)
	GenerationGone(err error) bool
	CreateOrigin(ctx context.Context, prefix, generation string) (string, error)
	MapOrigin(ctx context.Context, generation, name string) (*ceph.OriginDevice, error)
	ReleaseOrigin(ctx context.Context, name string) error
	Origins(ctx context.Context, prefix string) ([]string, error)
	DiscardRoot(ctx context.Context, name string) error
	PurgeTrash(ctx context.Context) (int, error)
	RemoveRootGeneration(ctx context.Context, name, generation string) error
	StoreID(ctx context.Context) (string, error)
}

// RootStore is what a jail records of a root disk made as a thin volume: this node's pool,
// which no store's configuration moves (#1285).
const RootStore = "thin"

// lockFile is the lock beside the registry that every process serialises on.
const lockFile = "thin-volumes.lock"

// lockWait bounds the wait for another process's hold of the lock. A launch's
// longest hold is an origin's clone and map, each under its rbd bound.
var lockWait = 5 * time.Minute

// Disk is a node's root disks as thin volumes. Its zero value is not usable; New
// makes one.
type Disk struct {
	log   *slog.Logger
	store Store
	// pool is the node's pool, or nil while it could not be proved and activated; a
	// launch the pool cannot take is made in the store (#707). Read and set under the
	// lock.
	pool   *thinpool.Pool
	dir    string
	prefix string
	// fillLimit is the fraction of the pool's data or metadata past which a launch is
	// made in the store instead.
	fillLimit float64

	// trims is each volume whose chunk this process discards with the lock let go (#1502),
	// closed once the discard returns; registered under the lock, so a launch of the name
	// that takes the lock after finds it and waits without the lock rather than fail on a
	// device held open. Under trimsMu, never the lock's mutex.
	trimsMu sync.Mutex
	trims   map[string]chan struct{}

	// reads is what launches read of each generation through the store, unbound (#2397), which a fallback asks
	// again where its root would be made.
	readsMu sync.Mutex
	reads   map[string]generationRead

	// now is the clock the record of launches made in the store is dated by; nil is the
	// host's. A test steers it to write the host role's fixtures (#1497).
	now func() time.Time

	// directLoops, when set, hands each launch on the pool a direct-I/O loop over its volume
	// rather than the volume itself (#1498, thinpool.AttachDirectLoop), so the guest's
	// buffered writes reach the pool merged into whole blocks, each time it answers true
	// before the loop is made (the host's proof it keeps the loop from its storage tools,
	// #1719); set once, before the first launch (WithDirectLoops). A volume's loops are
	// detached before its discard and removal whatever it is set to, so a setting turned
	// off leaves none behind.
	directLoops func() bool

	// named is the pool as configured, unproved, which a disk without its pool reads
	// only through Active (its table over the configured devices) and Observe, to
	// tell whether the guests already on it lost writes; never to make anything.
	named namedPool

	// reopen proves and activates the pool again, for a disk made without one; the
	// purge asks it at most once every reopenEvery, last at reopened.
	reopen      func(context.Context) (*thinpool.Pool, error)
	reopenEvery time.Duration
	reopenMu    sync.Mutex
	reopened    time.Time

	// autoPurge makes a discard start a purge of the pool's volumes off its caller's
	// path; false starts none, as a test that drives the purge itself wants. One pass
	// runs at a time in this process (passRunning, under passMu), and one asked for
	// while it runs makes it go round again (passAgain). passes counts the purges a
	// discard started that have not returned. purgeBusy, when set, is told each time
	// the purge lock is found held by another process. markOwed is a lost-write mark that
	// failed and has not been made since (markIfLosing). passStarts counts the purge's
	// passes, for a test.
	autoPurge   bool
	purgeBusy   func()
	passStarts  atomic.Int64
	markOwed    atomic.Bool
	passMu      sync.Mutex
	passRunning bool
	passAgain   bool
	passes      sync.WaitGroup

	// ioPressure reads the host's IO `full avg10`, false when it cannot be read; nil
	// paces nothing. pause waits d or until ctx ends, answering whether it waited.
	ioPressure func() (float64, bool)
	pause      func(ctx context.Context, d time.Duration) bool

	// kernelLog reads the kernel's log and bootID names this boot, for the judgement of
	// the pool's events (judgeEvents); a test stands the host in with them.
	kernelLog func() (kmsg.Log, error)
	bootID    func() (string, error)

	// mu serialises this process's calls; the lock file serialises processes, of
	// which a node can have two during a handover.
	mu sync.Mutex
}

// reopenEvery is how often a disk without its pool tries to prove and activate it
// again, and reopenBound how long one try may take.
const (
	reopenEvery = 5 * time.Minute
	reopenBound = 2 * time.Minute
)

// trimBound bounds the checks before a chunk's discard, and trimYield is how long the
// purge leaves the lock free between two chunks. The BLKDISCARD ioctl itself is not
// interrupted by a context, so it runs with the volumes' lock let go: a drive that stalls
// it holds only the purge and a launch of that volume's name (#1502).
const (
	trimBound = 2 * time.Minute
	trimYield = 50 * time.Millisecond
)

// errUnmarked is a pool seen losing writes whose guests could not be marked: nothing
// is freed on it, and the purge's pass ends, since a pool that gets blocks back goes
// back to writing and would no longer say so. errPurgeBusy is the purge lock held by
// another process, to a purge that does not wait for it.
var (
	errUnmarked  = errors.New("thinroot: the root pool's guests could not be marked as having lost writes")
	errPurgeBusy = errors.New("thinroot: another process holds the purge")
)

// removeBound bounds one discarded volume's removal: its device's and its id's;
// paceObserveBound the pool's status read while a chunk waits for quiet IO, past
// which it is a status that cannot be read; and purgeLockPoll how often a purge asks
// again for the lock another process holds.
const (
	removeBound      = 2 * time.Minute
	paceObserveBound = 15 * time.Second
	purgeLockPoll    = time.Second
)

// purgeLockFile is held by the one process purging the pool's volumes, apart from the
// volumes' lock so a launch still takes that between two chunks; a node has two
// processes during a handover, and two purges would trim one volume twice and leave
// a launch fewer moments to take the volumes' lock.
const purgeLockFile = "thin-purge.lock"

// New makes a Disk of pool's volumes over store's origins, recording them under
// dir (node.state_dir), its origins named under prefix (ceph.OriginPrefixFor of the
// deployment and node), making a launch in the store instead past fillLimitPercent of
// the pool.
func New(log *slog.Logger, store Store, pool *thinpool.Pool, dir, prefix string, fillLimitPercent int) (*Disk, error) {
	if pool == nil {
		return nil, errors.New("thinroot: a disk needs a pool, or is made degraded")
	}

	d, err := newDisk(log, store, dir, prefix, fillLimitPercent)
	if err != nil {
		return nil, err
	}

	d.pool = pool

	return d, nil
}

// namedPool is the pool of the configured name read without proof of its drive: its
// table over the configured devices (Active), whether a recorded volume's device is
// its thin id (Holds), and its status.
type namedPool interface {
	Active(ctx context.Context) (bool, error)
	Holds(ctx context.Context, id uint32, name string) (bool, error)
	Observe(ctx context.Context) (thinpool.Status, error)
	Events(ctx context.Context) (thinpool.Events, error)
}

// NewDegraded makes a Disk whose pool could not be proved or activated at the node's
// start: every launch is made in the store, a volume the registry holds is discarded
// as any is and removed once the pool is back, the guests already on named, the pool
// as configured, are judged by its status while its table is over its devices, and the
// purge asks reopen for the pool at most once a reopenEvery. It never initialises a
// pool.
func NewDegraded(log *slog.Logger, store Store, named *thinpool.Pool, dir, prefix string, fillLimitPercent int,
	reopen func(context.Context) (*thinpool.Pool, error),
) (*Disk, error) {
	if reopen == nil || named == nil {
		return nil, errors.New("thinroot: a degraded disk needs its pool as configured and a way to it")
	}

	d, err := newDisk(log, store, dir, prefix, fillLimitPercent)
	if err != nil {
		return nil, err
	}

	d.named, d.reopen, d.reopenEvery, d.reopened = named, reopen, reopenEvery, time.Now()

	return d, nil
}

func newDisk(log *slog.Logger, store Store, dir, prefix string, fillLimitPercent int) (*Disk, error) {
	switch {
	case log == nil || store == nil:
		return nil, errors.New("thinroot: a disk needs a logger and a store")
	case !filepath.IsAbs(dir):
		return nil, fmt.Errorf("thinroot: the state directory %q is not absolute", dir)
	case prefix == "":
		return nil, errors.New("thinroot: a disk needs the prefix its origins are named under")
	case fillLimitPercent < 1 || fillLimitPercent > 99:
		return nil, fmt.Errorf("thinroot: a fill limit of %d%% leaves no room or no pool", fillLimitPercent)
	}

	return &Disk{log: log, store: store, dir: dir, prefix: prefix, fillLimit: float64(fillLimitPercent) / 100,
		autoPurge: true, ioPressure: func() (float64, bool) { return psi.ReadFull(psi.IOPath) },
		pause: pauseFor, kernelLog: readKernelLog, bootID: readBootID}, nil
}

// ErrPoolFull is a launch the pool cannot take because it is past its fill limit, out
// of space, read-only or asking for a check: the guests already running need its room.
var ErrPoolFull = errors.New("thinroot: the root pool is too full for another root disk")

// errUnreadable is a launch whose pool's fill could not be read.
var errUnreadable = errors.New("thinroot: how full the root pool is cannot be told")

// errPoolAbsent is a launch the pool cannot take though it has room: a pool that could not be
// proved or activated, one no longer on the drive it was proved on (#1496), or a generation
// whose origin is in another store and still read (#1503). Its reason is unavailable.
var errPoolAbsent = errors.New("thinroot: the root pool cannot take a root disk now")

// roomForAnother refuses a launch the pool has no room for, or whose room cannot be
// told.
func (d *Disk) roomForAnother(ctx context.Context, reg *thinpool.Registry) error {
	return d.roomFor(ctx, reg, 0)
}

// roomFor refuses a launch the pool has no room for, or whose room cannot be told,
// and a volume of sectors larger than the pool's free data, which written in full
// would fill the pool alone; all from one reading of the pool's status.
//
// A READING THAT SAYS THE POOL'S GUESTS LOST WRITES MARKS THEM, durably, before the
// launch goes elsewhere: the pool may have room again by the next reading. A mark that
// cannot be written fails the launch.
func (d *Disk) roomFor(ctx context.Context, reg *thinpool.Registry, sectors int64) error {
	if d.pool == nil {
		return errPoolAbsent
	}

	status, err := d.pool.Observe(ctx)
	if err != nil {
		return fmt.Errorf("%w, so nothing is launched on it: %w", errUnreadable, err)
	}

	if err := d.markIfLosing(reg, status); err != nil {
		return err
	}

	// ITS EVENTS JUDGED (#1493): an episode the status no longer shows marks the guests
	// that were on the pool through it, and the launch goes to the store as on a full
	// pool, so a volume this launch made already, and marked with the rest, is removed
	// rather than handed a guest that would be stopped for it. Events that cannot be
	// judged are a pool whose state cannot be told.
	marked, err := d.judgeEvents(ctx, d.pool, reg)

	switch {
	case errors.Is(err, errUnmarked):
		return err
	case err != nil:
		return fmt.Errorf("%w, so nothing is launched on it: %w", errUnreadable, err)
	case marked:
		return fmt.Errorf("%w: it ran out of space or failed since it was last read, so its guests are stopped",
			ErrPoolFull)
	}

	// A FAILED POOL REPORTS NO COUNTERS: its fill is unknown, not full.
	if status.Failed {
		return fmt.Errorf("%w: the kernel has failed it, and its fill is unknown", ErrPoolFull)
	}

	if status.OutOfSpace || status.ReadOnly || status.NeedsCheck || status.DataFill() >= d.fillLimit ||
		status.MetadataFill() >= d.fillLimit {
		return fmt.Errorf("%w: data %.0f%%, metadata %.0f%% full against a limit of %.0f%%, out of space %v, "+
			"read-only %v, needs a check %v", ErrPoolFull, 100*status.DataFill(), 100*status.MetadataFill(),
			100*d.fillLimit, status.OutOfSpace, status.ReadOnly, status.NeedsCheck)
	}

	free := (status.DataTotal - status.DataUsed) * thinpool.BlockBytes
	if sectors*512 > free {
		return fmt.Errorf("%w: a root disk of %d bytes is larger than the pool's %d free bytes, so it alone could "+
			"fill the pool", ErrPoolFull, sectors*512, free)
	}

	return nil
}

// LostWrites answers the root disks whose guests may have lost writes to a full
// pool, which the provider stops (ADR-033). While the pool is out of space, its
// metadata read-only or failed, every recorded volume is marked so, durably; a mark
// stays until its volume is discarded, so a pool that frees room as the first guests
// stop, or a node that restarts, still stops the rest.
//
// THE MARK, NOT THE POOL'S PRESENT STATE, IS THE OBLIGATION: a guest's writes that
// failed while the pool was full are lost whether or not it has room now.
func (d *Disk) LostWrites(ctx context.Context) ([]string, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return nil, err
	}

	// AN OWED MARK IS MADE FIRST, whatever the pool says or whether it can be read: the
	// loss it records was seen. One that cannot be made still answers the guests marked
	// before, whose stop is owed already.
	if err := d.payOwed(reg); err != nil {
		lost, marksErr := durableMarks(reg, markedVolumes(reg))

		return lost, errors.Join(err, marksErr)
	}

	// A STATUS THAT CANNOT BE READ MARKS NOTHING NEW, and hides nothing already
	// marked: a mark is an obligation whatever the pool says now.
	status, src, observed, err := d.observe(ctx, reg)
	if err == nil && !observed {
		// NO POOL DEVICE, SO NO VOLUME DEVICE, which needs one: no guest can be
		// writing to a volume of this pool, and only the marks made are answered.
		return durableMarks(reg, markedVolumes(reg))
	}

	if err != nil {
		lost := markedVolumes(reg)
		if len(lost) == 0 {
			return nil, fmt.Errorf("thinroot: whether the root pool ran out of space cannot be told: %w", err)
		}

		d.log.Warn("the root pool's status cannot be read; stopping the guests it already marked", "error", err)

		return durableMarks(reg, lost)
	}

	if err := d.markIfLosing(reg, status); err != nil {
		return nil, err
	}

	// EVENTS THAT CANNOT BE JUDGED HIDE NO MARK, as a status that cannot be read does, and
	// nor does a mark of them that failed: the guests marked before are still owed a stop.
	if _, err := d.judgeEvents(ctx, src, reg); err != nil {
		lost, marksErr := durableMarks(reg, markedVolumes(reg))

		return lost, errors.Join(fmt.Errorf("thinroot: the root pool's events cannot be judged: %w", err), marksErr)
	}

	return durableMarks(reg, markedVolumes(reg))
}

// StillLost answers which of names the registry still marks as having lost writes, and
// not discarded, read under the lock: what the provider asks once it has listed its
// guests, before it names one LostWrites answered (#1493). A name is launched again only
// once its earlier disk was discarded, and the launch records its own volume unmarked, so
// a guest relaunched in the store, or on the pool as a new volume, is never stopped for a
// full pool it was not on.
func (d *Disk) StillLost(ctx context.Context, names []string) ([]string, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return nil, err
	}

	var still []string

	for _, name := range names {
		if v, ok := reg.Lookup(name); ok && v.LostWrites && !v.Discarded {
			still = append(still, name)
		}
	}

	return still, nil
}

// observe reads the status of the disk's pool, or, on a disk without one, of the pool
// of the configured name once it is proved the pool its guests are on: its table over
// the configured devices, or a volume reg records, not discarded, whose device is its
// thin id. observed is false when no such pool device is active, which no thin volume
// can be without. A pool of the name proved by neither is never this node's word,
// whatever it says: could not tell.
func (d *Disk) observe(ctx context.Context, reg *thinpool.Registry) (thinpool.Status, eventSource, bool, error) {
	if d.pool != nil {
		status, err := d.pool.Observe(ctx)

		return status, d.pool, err == nil, err
	}

	active, err := d.named.Active(ctx)

	switch {
	case err == nil && !active:
		return thinpool.Status{}, nil, false, nil
	case err != nil:
		// A DEAD DRIVE'S LINKS ARE GONE, so its pool's devices cannot be read; the pool
		// is still the one under the guests' volumes if a volume's table says so.
		held, holdsErr := d.holdsAVolume(ctx, reg)
		if holdsErr != nil || !held {
			return thinpool.Status{}, nil, false, errors.Join(err, holdsErr)
		}
	}

	status, err := d.named.Observe(ctx)

	return status, d.named, err == nil, err
}

// holdsAVolume says whether the pool of the configured name holds a volume reg
// records and has not discarded, by the volume's own table.
func (d *Disk) holdsAVolume(ctx context.Context, reg *thinpool.Registry) (bool, error) {
	var failures []error

	for _, v := range reg.Volumes() {
		if v.Discarded {
			continue
		}

		held, err := d.named.Holds(ctx, v.ID, v.Name)
		if held {
			return true, nil
		}

		if err != nil {
			failures = append(failures, err)
		}
	}

	return false, errors.Join(failures...)
}

// beforeFreeing reads pool's status and marks every volume as having lost writes if it
// says they did, before anything is freed on it; the caller holds the lock. A status
// that cannot be read is an error, and the caller frees nothing: a pool out of space
// that gets blocks back goes back to writing, and would no longer say that its
// guests' writes failed.
func (d *Disk) beforeFreeing(ctx context.Context, pool *thinpool.Pool, reg *thinpool.Registry) error {
	status, err := pool.Observe(ctx)
	if err != nil {
		return fmt.Errorf("thinroot: the root pool's status cannot be read, so nothing is freed on it: %w", err)
	}

	// AND ITS EVENTS: an episode the status no longer shows is marked before more room
	// comes back. Events that cannot be judged free nothing.
	if err := d.judge(ctx, pool, reg, status); err != nil {
		if errors.Is(err, errUnmarked) {
			return err
		}

		return fmt.Errorf("thinroot: the root pool's events cannot be judged, so nothing is freed on it: %w", err)
	}

	return nil
}

// markIfLosing marks every volume as having lost writes, durably, while status is out
// of space, read-only or failed; the caller holds the lock.
//
// A MARK THAT FAILED IS OWED until one succeeds, whatever the pool says meanwhile: a
// pool that got blocks back reads healthy, and its guests' lost writes would go
// unmarked. Owed only in this process; a node that restarts reads the pool afresh.
func (d *Disk) markIfLosing(reg *thinpool.Registry, status thinpool.Status) error {
	if !status.OutOfSpace && !status.ReadOnly && !status.Failed {
		return d.payOwed(reg)
	}

	return d.markLost(reg, "out_of_space", status.OutOfSpace, "read_only", status.ReadOnly, "failed", status.Failed)
}

// markLost marks every volume as having lost writes, durably, saying why in attrs; one
// that fails is owed (markIfLosing). The caller holds the lock.
func (d *Disk) markLost(reg *thinpool.Registry, attrs ...any) error {
	marked, err := reg.MarkLostWrites()
	if err != nil {
		d.markOwed.Store(true)

		return errors.Join(errUnmarked, err)
	}

	d.markOwed.Store(false)

	if marked > 0 {
		d.log.Error("the root pool ran out of space or failed, so every guest on it may have lost writes and "+
			"will be stopped", append([]any{"marked", marked}, attrs...)...)
	}

	return nil
}

// judge marks every volume as having lost writes if status, or the pool's events since
// the last judged (judgeEvents), say its guests' writes may have failed; the caller holds
// the lock. An event that cannot be judged is an error, as a status that cannot be read
// is, and the caller frees or launches nothing on it.
func (d *Disk) judge(ctx context.Context, src eventSource, reg *thinpool.Registry, status thinpool.Status) error {
	if err := d.markIfLosing(reg, status); err != nil {
		return err
	}

	_, err := d.judgeEvents(ctx, src, reg)

	return err
}

// payOwed makes a lost-write mark that failed (markOwed), if one is owed, marking every
// recorded volume; one that fails again stays owed, as errUnmarked.
func (d *Disk) payOwed(reg *thinpool.Registry) error {
	if !d.markOwed.Load() {
		return nil
	}

	marked, err := reg.MarkLostWrites()
	if err != nil {
		return errors.Join(errUnmarked, err)
	}

	d.markOwed.Store(false)

	if marked > 0 {
		d.log.Error("a lost-write mark owed from an earlier reading of the root pool was made, so every guest on "+
			"it will be stopped", "marked", marked)
	}

	return nil
}

// durableMarks answers marks once the registry's directory is flushed: marks a crash
// left between the registry's rename and that flush are obligations a power loss
// could otherwise take.
func durableMarks(reg *thinpool.Registry, lost []string) ([]string, error) {
	if len(lost) == 0 {
		return nil, nil
	}

	if err := reg.Sync(); err != nil {
		return nil, err
	}

	return lost, nil
}

// markedVolumes is the volumes the registry marks as having lost writes, by name; a
// discarded one has no guest left to stop.
func markedVolumes(reg *thinpool.Registry) []string {
	var lost []string

	for _, v := range reg.Volumes() {
		if v.LostWrites && !v.Discarded {
			lost = append(lost, v.Name)
		}
	}

	return lost
}

// ResolveGeneration asks the store, and remembers the alias a generation was resolved from (#2397), which a
// fallback to the store asks again where its clone is made.
func (d *Disk) ResolveGeneration(ctx context.Context, image, guestContract string) (string, error) {
	resolved, err := d.store.ResolveGeneration(ctx, image, guestContract)
	if err == nil && resolved != image {
		d.read(resolved, func(r *generationRead) { r.alias, r.contract = image, guestContract })
	}

	return resolved, err
}

// generationRead is what a launch read of a generation through the store, unbound, before its root's disk was
// chosen (#2397): the alias it was resolved from, and the kernel it is paired with.
type generationRead struct {
	alias, contract string
	kernel          string
	kernelFound     bool
	kernelRead      bool
}

// read updates what was read of generation, an image@generation reference.
func (d *Disk) read(generation string, update func(*generationRead)) {
	d.readsMu.Lock()
	defer d.readsMu.Unlock()

	if d.reads == nil {
		d.reads = map[string]generationRead{}
	}

	r := d.reads[generation]
	update(&r)
	d.reads[generation] = r
}

// readOf is what was read of generation, and whether anything was.
func (d *Disk) readOf(generation string) (generationRead, bool) {
	d.readsMu.Lock()
	defer d.readsMu.Unlock()

	r, ok := d.reads[generation]

	return r, ok
}

// sameWhereBound refuses a clone of generation in the store pinned binds to unless what the launch read of it
// unbound is what that store answers (#2397): its alias resolving to it, its kernel the one it is paired with.
// So a fallback never makes a root of a generation another cluster chose, or paired with another kernel.
func (d *Disk) sameWhereBound(pinned context.Context, generation, store string) error {
	read, ok := d.readOf(generation)
	if !ok {
		return nil
	}

	if read.alias != "" {
		again, err := d.store.ResolveGeneration(pinned, read.alias, read.contract)

		switch {
		case err != nil:
			return fmt.Errorf("thinroot: whether %s resolves to %s in %s could not be told: %w", read.alias,
				generation, store, err)
		case again != generation:
			return fmt.Errorf("thinroot: %s resolved to %s for this launch, and to %s in %s, where its root would "+
				"be made", read.alias, generation, again, store)
		}
	}

	if read.kernelRead {
		image, gen, _ := strings.Cut(generation, "@")

		kernel, found, err := d.store.KernelFor(pinned, image, gen)

		switch {
		case err != nil:
			return fmt.Errorf("thinroot: which kernel %s is paired with in %s could not be told: %w", generation,
				store, err)
		case kernel != read.kernel || found != read.kernelFound:
			return fmt.Errorf("thinroot: %s was read paired with the kernel %q for this launch, and is paired with "+
				"%q in %s, where its root would be made", generation, read.kernel, kernel, store)
		}
	}

	return nil
}

// KernelFor asks the store.
func (d *Disk) KernelFor(ctx context.Context, image, generation string) (string, bool, error) {
	kernel, found, err := d.store.KernelFor(ctx, image, generation)
	if err == nil {
		d.read(image+"@"+generation, func(r *generationRead) {
			r.kernel, r.kernelFound, r.kernelRead = kernel, found, true
		})
	}

	return kernel, found, err
}

// GenerationGone asks the store, whose errors CloneRoot wraps.
func (d *Disk) GenerationGone(err error) bool { return d.store.GenerationGone(err) }

// RemoveRootGeneration removes a capture's generation from a builder's root disk clone
// in the store (#1267). A thin volume is never captured, but a clone made before the node
// moved to a root pool may have been, and its teardown removes what its capture recorded
// before the clone is discarded, as DiscardRoot discards such a clone.
func (d *Disk) RemoveRootGeneration(ctx context.Context, name, generation string) error {
	return d.store.RemoveRootGeneration(ctx, name, generation)
}

// PurgeTrash purges the store's trash, where released origins and the RBD clones of a
// node's earlier root disks, or of launches its pool could not take, go; then removes
// every discarded volume from the pool, its blocks discarded first; and, on a disk
// without its pool, asks for the pool again at most once a reopenEvery. It runs off
// the node's command path, as the store's purge does (#223).
//
// THE POOL'S VOLUMES BEFORE THE STORE'S TRASH: the store deletes an image at a time,
// for minutes each, and a pool waiting behind it for the blocks of a guest that has
// gone could run its running guests out of space.
func (d *Disk) PurgeTrash(ctx context.Context) (int, error) {
	reopenErr := d.reopenIfDue(ctx)

	removed, removeErr := d.purgeVolumes(ctx, true)

	purged, err := d.store.PurgeTrash(ctx)

	return purged + removed, errors.Join(reopenErr, removeErr, err)
}

// WaitPurges waits for every purge a discard started to return: what a caller that
// must see the pool settled, such as a test about to take its pool down, waits on.
func (d *Disk) WaitPurges() { d.passes.Wait() }

// kickPurge starts a purge of the pool's volumes off the caller's path, so a guest's
// blocks come back to the pool once it is torn down rather than at the node's next
// sweep. It returns at once when a pass already runs, which goes round again for it;
// nothing waits for more discards once the pass is done.
//
// DETACHED FROM ITS CALLER'S CANCELLATION, as the node's own purge is: the discard is
// answered long before the purge ends. A pass that outlives its process's node is
// held to the same locks as the next process's (the purge's and the volumes').
func (d *Disk) kickPurge(ctx context.Context) {
	if !d.autoPurge {
		return
	}

	d.passes.Add(1)

	go func() {
		defer d.passes.Done()

		if _, err := d.purgeVolumes(context.WithoutCancel(ctx), false); err != nil {
			d.log.Warn("could not remove the discarded root disks from the pool; the next purge retries",
				"error", err)
		}
	}()
}

// reopenIfDue proves and activates the pool of a disk without one, at most once a
// reopenEvery, with no lock held while it does: a launch meanwhile goes to the store.
// A try that fails is answered, so the purge says the pool is still missing.
func (d *Disk) reopenIfDue(ctx context.Context) error {
	if d.reopen == nil {
		return nil
	}

	d.reopenMu.Lock()
	if time.Since(d.reopened) < d.reopenEvery {
		d.reopenMu.Unlock()

		return nil
	}

	d.reopened = time.Now()
	d.reopenMu.Unlock()

	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}

	held := d.pool != nil
	unlock()

	if held {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, reopenBound)
	defer cancel()

	pool, err := d.reopen(ctx)
	if err != nil {
		d.log.Warn("the root pool still cannot be proved and activated; root disks stay in the site's store",
			"error", err)

		return fmt.Errorf("thinroot: the root pool still cannot be proved and activated: %w", err)
	}

	unlock, err = d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	d.pool = pool

	d.log.Info("the root pool is proved and active again; root disks go back to it")

	return nil
}

// purgeVolumes removes every discarded volume from the pool: its blocks discarded, then
// the volume and its id, then its record, then its origin once no volume reads it.
// Nothing while the disk has no pool, whose volumes wait for it. A volume whose
// removal fails stays recorded, for the next purge. Every chunk and every removal
// judges the pool's guests first (beforeFreeing).
//
// ONE PASS AT A TIME: a purge asked for while this process's pass runs returns at once
// and makes that pass go round again, and a pass another process holds the purge lock
// for leaves the volumes to it.
//
// A SWEEP'S PASS ENDS: one that finds more asked for when it is done (handOff) hands
// that round to a purge of its own rather than going round itself, so a stream of
// discards never keeps the sweep from the store's trash.
func (d *Disk) purgeVolumes(ctx context.Context, handOff bool) (int, error) {
	d.passMu.Lock()
	if d.passRunning {
		d.passAgain = true
		d.passMu.Unlock()

		return 0, nil
	}

	d.passRunning = true
	d.passMu.Unlock()

	var (
		removed  int
		failures []error
	)

	for {
		// A SWEEP DOES NOT WAIT FOR ANOTHER PROCESS'S PURGE: it hands the volumes to a
		// purge of its own, which does, and goes on to the store's trash.
		n, err := d.purgePass(ctx, !handOff)
		removed += n

		busy := errors.Is(err, errPurgeBusy)
		if err != nil && !busy {
			failures = append(failures, err)
		}

		// A POOL WHOSE GUESTS COULD NOT BE MARKED ENDS THE PURGE, with no round after it:
		// the next purge marks them first (markOwed).
		unmarked := errors.Is(err, errUnmarked)

		d.passMu.Lock()
		again := (d.passAgain || busy) && ctx.Err() == nil && !unmarked
		d.passAgain = false

		if again && !handOff {
			d.passMu.Unlock()

			continue
		}

		d.passRunning = false
		d.passMu.Unlock()

		if again {
			d.kickPurge(ctx)
		}

		return removed, errors.Join(failures...)
	}
}

// purgePass is one pass of purgeVolumes, under the purge lock, which it waits for: a
// pass another process holds it for may have read the registry before this process's
// discard, so leaving the volumes to it could leave this one's until the next sweep.
//
// A POOL WHOSE GUESTS COULD NOT BE MARKED ENDS THE PASS, before anything more of it
// is freed.
func (d *Disk) purgePass(ctx context.Context, wait bool) (int, error) {
	d.passStarts.Add(1)

	release, err := d.purgeLock(ctx, wait)
	if err != nil {
		return 0, err
	}
	defer release()

	pool, discarded, err := d.discardedOnPool(ctx)
	if err != nil || pool == nil || len(discarded) == 0 {
		return 0, err
	}

	var (
		removed  int
		failures []error
		budget   = trimYieldMax
	)

	for _, v := range discarded {
		if err := d.trim(ctx, pool, v, &budget); err != nil {
			return removed, errors.Join(append(failures, err)...)
		}

		if !yield(ctx) {
			return removed, errors.Join(append(failures, ctx.Err())...)
		}

		done, err := d.removeDiscarded(ctx, pool, v)
		if errors.Is(err, errUnmarked) {
			return removed, errors.Join(append(failures, err)...)
		}

		if err != nil {
			failures = append(failures, err)

			continue
		}

		if done {
			removed++
		}

		if !yield(ctx) {
			return removed, errors.Join(append(failures, ctx.Err())...)
		}
	}

	return removed, errors.Join(failures...)
}

// discardedOnPool answers the disk's pool and its discarded volumes; nothing on a disk
// without its pool.
func (d *Disk) discardedOnPool(ctx context.Context) (*thinpool.Pool, []thinpool.Volume, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return nil, nil, err
	}

	var discarded []thinpool.Volume

	for _, v := range reg.Volumes() {
		if v.Discarded {
			discarded = append(discarded, v)
		}
	}

	if d.pool == nil || len(discarded) == 0 {
		return nil, nil, nil
	}

	return d.pool, discarded, nil
}

// trim discards a discarded volume's blocks, DiscardChunk at a time, each proved under
// the lock and discarded with it let go (#1502), and only while the registry still names
// that volume discarded on that pool: a launch of its name, which removes the record and
// makes a new volume under the same name, waits for one chunk at most and is never
// trimmed. A trim that fails is said
// and stops no removal: it costs the drive's wear, never a guest's data. Only a pool
// whose guests could not be marked is answered, as errUnmarked.
func (d *Disk) trim(ctx context.Context, pool *thinpool.Pool, v thinpool.Volume, budget *time.Duration) error {
	for offset := int64(0); ; {
		// STILL A VOLUME TO TRIM BEFORE ANY OF THE PASS'S YIELD IS SPENT ON IT, at every
		// poll: one another process purged, a launch replaced or a reboot unmapped costs
		// no wait. A pool the judgement saw lose writes stops the pass.
		eligible, err := d.paceChunk(ctx, pool, v, budget)
		if errors.Is(err, errUnmarked) {
			return err
		}

		if err != nil || !eligible {
			if err != nil {
				d.log.Warn("could not judge whether a removed root disk's blocks may be discarded",
					"volume", v.Name, "error", err)
			}

			return nil
		}

		next, done, err := d.trimChunk(ctx, pool, v, offset)
		if errors.Is(err, errUnmarked) {
			return err
		}

		if err != nil {
			d.log.Warn("could not discard a removed root disk's blocks; the pool frees them without telling its drive",
				"volume", v.Name, "error", err)

			return nil
		}

		if done {
			return nil
		}

		offset = next

		if !yield(ctx) {
			return nil
		}
	}
}

// The trim yields to the jobs on its host as the store's purge does (#394): before each
// chunk, with no lock held, it reads how starved the host is for IO and, while that is
// past trimPressureLimit, waits trimQuietPoll at a time, for at most trimQuietMax, then
// trims anyway; a whole pass yields for at most trimYieldMax, so a host that is always
// busy still gets its blocks back. `full avg10` counts every guest's IO on the host,
// those on the pool's drive among them. A pressure that cannot be read paces nothing.
const (
	trimPressureLimit = 10.0
	trimQuietPoll     = 15 * time.Second
	trimQuietMax      = 2 * time.Minute
	trimYieldMax      = 10 * time.Minute
)

// paceChunk answers whether v's next chunk is still to trim, once the host is quiet
// enough for it: while the host is starved for IO it waits trimQuietPoll at a time, up
// to trimQuietMax and while budget lasts, spending it, judging v and the pool again
// before each wait.
//
// NEVER WHILE THE POOL IS SHORT OF ROOM: a pool read past its fill limit or out of
// space has guests that may run out of blocks to write, and the chunk is what gives
// them some back. A pool that cannot be read paces as ever; the chunk judges it again
// before its blocks go.
func (d *Disk) paceChunk(ctx context.Context, pool *thinpool.Pool, v thinpool.Volume, budget *time.Duration) (bool, error) {
	for waited := time.Duration(0); ; waited += trimQuietPoll {
		eligible, status, read, err := d.judgeChunk(ctx, pool, v)
		if err != nil || !eligible {
			return eligible, err
		}

		if d.ioPressure == nil || d.pause == nil || waited >= trimQuietMax || *budget < trimQuietPoll {
			return true, nil
		}

		if full, known := d.ioPressure(); !known || full < trimPressureLimit {
			return true, nil
		}

		if read && (status.OutOfSpace || status.DataFill() >= d.fillLimit || status.MetadataFill() >= d.fillLimit) {
			return true, nil
		}

		*budget -= trimQuietPoll

		if !d.pause(ctx, trimQuietPoll) {
			return true, nil
		}
	}
}

// judgeChunk answers, under the lock, whether the registry still names v discarded on
// pool and its device is still the pool's volume of v's id; and the pool's status, if
// it could be read within paceObserveBound, having marked its guests first if it
// says they lost writes. A mark that fails is an error, and nothing is freed.
func (d *Disk) judgeChunk(
	ctx context.Context, pool *thinpool.Pool, v thinpool.Volume,
) (bool, thinpool.Status, bool, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return false, thinpool.Status{}, false, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return false, thinpool.Status{}, false, err
	}

	if now, ok := reg.Lookup(v.Name); !ok || !now.Discarded || now.ID != v.ID || d.pool != pool {
		return false, thinpool.Status{}, false, nil
	}

	held, err := func() (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, trimBound)
		defer cancel()

		return pool.Holds(ctx, v.ID, v.Name)
	}()
	if err != nil || !held {
		return false, thinpool.Status{}, false, err
	}

	observeCtx, cancel := context.WithTimeout(ctx, paceObserveBound)
	defer cancel()

	status, err := pool.Observe(observeCtx)
	if err != nil {
		return true, thinpool.Status{}, false, nil
	}

	if err := d.markIfLosing(reg, status); err != nil {
		return false, thinpool.Status{}, false, err
	}

	return true, status, true, nil
}

// pauseFor waits d or until ctx ends, and answers whether it waited the whole time.
func pauseFor(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// yield leaves the volumes' lock free for trimYield, answering false once ctx ends: the
// purge takes it again for every chunk and removal, and another process polls the lock
// file every 20 ms, so a lock taken again at once would keep it waiting for the whole
// backlog.
func yield(ctx context.Context) bool {
	timer := time.NewTimer(trimYield)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// purgeLock takes the purge lock, polling every purgeLockPoll while another process
// holds it, until ctx ends; or, unless wait, answers errPurgeBusy at once. The file is
// made only where nothing is, and opened only as a regular file, never through a
// link, a FIFO or a device.
func (d *Disk) purgeLock(ctx context.Context, wait bool) (func(), error) {
	path := filepath.Join(d.dir, purgeLockFile)

	made, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	switch {
	case err == nil:
		if err := made.Close(); err != nil {
			return nil, fmt.Errorf("thinroot: make the purge lock: %w", err)
		}
	case !errors.Is(err, fs.ErrExist):
		return nil, fmt.Errorf("thinroot: make the purge lock: %w", err)
	}

	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil, fmt.Errorf("thinroot: open the purge lock: %w", err)
	}

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				if err := f.Close(); err != nil {
					d.log.Warn("could not close the purge lock", "error", err)
				}
			}, nil
		}

		if !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.Join(fmt.Errorf("thinroot: lock the purge: %w", err), f.Close())
		}

		if errors.Is(err, syscall.EWOULDBLOCK) {
			if d.purgeBusy != nil {
				d.purgeBusy()
			}

			if !wait {
				return nil, errors.Join(errPurgeBusy, f.Close())
			}

			if !pauseFor(ctx, purgeLockPoll) {
				return nil, errors.Join(fmt.Errorf("thinroot: gave up waiting for the purge lock: %w",
					context.Cause(ctx)), f.Close())
			}
		}
	}
}

// trimChunk is one chunk of trim: proved and its device opened under the lock, then
// discarded through that device with the lock let go.
func (d *Disk) trimChunk(
	ctx context.Context, pool *thinpool.Pool, v thinpool.Volume, offset int64,
) (int64, bool, error) {
	trim, next, done, err := d.prepareTrim(ctx, pool, v, offset)
	if err != nil || trim == nil {
		return next, done, err
	}

	defer d.trimDone(v.Name)

	// THE DISCARD WITHOUT THE VOLUMES' LOCK (#1502): the ioctl takes no context, so a drive
	// that stalls it would hold every launch that needs the lock, those falling back to the
	// store among them, until the kernel answered. The device was proved and opened under
	// the lock, and held open it cannot be removed meanwhile (measured on kernel 7.0 with
	// dmsetup 1.02.185 on 2026-12-07: a thin volume held by one write-only descriptor read
	// open count 1, `dmsetup remove --retry` failed and left it, and once the descriptor
	// closed it was removed). A launch of the same name in this process found the trim
	// registered (prepareTrim) and waits for trimDone without the lock; one in another
	// process (a handover's) finds the volume open and is refused, as a busy volume always
	// was. Nothing else of the registry's touches a discarded volume but this purge.
	if err := trim.Discard(ctx); err != nil {
		return offset, false, err
	}

	return next, done, nil
}

// prepareTrim proves the next chunk of v's blocks and opens its device, under the volumes'
// lock, for trimChunk to discard once the lock is let go: no chunk for a volume no longer
// the discarded one recorded, or on a pool the disk no longer has.
func (d *Disk) prepareTrim(
	ctx context.Context, pool *thinpool.Pool, v thinpool.Volume, offset int64,
) (*thinpool.Trim, int64, bool, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return nil, offset, false, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return nil, offset, false, err
	}

	if now, ok := reg.Lookup(v.Name); !ok || !now.Discarded || now.ID != v.ID || d.pool != pool {
		return nil, offset, true, nil
	}

	ctx, cancel := context.WithTimeout(ctx, trimBound)
	defer cancel()

	// ITS LOOPS LET GO FIRST, one a crash left included: a loop still attached holds the
	// device open, which PrepareDiscard refuses.
	d.detachLoops(ctx, pool, v.Name)

	// THE POOL JUDGED LAST, once the device is proved closed, right before its blocks
	// go: an observation before the wait for the count could miss a pool that filled
	// during it.
	trim, next, done, err := pool.PrepareDiscard(ctx, v.ID, v.Name, offset,
		func() error { return d.beforeFreeing(ctx, pool, reg) })
	if err != nil || trim == nil {
		return trim, next, done, err
	}

	// REGISTERED UNDER THE LOCK, before it is let go, so a launch of the name that takes
	// it next finds the discard (cloneOnPool).
	d.trimsMu.Lock()
	if d.trims == nil {
		d.trims = map[string]chan struct{}{}
	}
	d.trims[v.Name] = make(chan struct{})
	d.trimsMu.Unlock()

	return trim, next, done, nil
}

// trimOf is the discard of name's chunk this process has in flight, nil for none.
func (d *Disk) trimOf(name string) chan struct{} {
	d.trimsMu.Lock()
	defer d.trimsMu.Unlock()

	return d.trims[name]
}

// trimDone ends name's discard, its device let go, waking a launch that waits for it.
func (d *Disk) trimDone(name string) {
	d.trimsMu.Lock()
	defer d.trimsMu.Unlock()

	if ch, ok := d.trims[name]; ok {
		close(ch)
		delete(d.trims, name)
	}
}

// removeDiscarded removes one discarded volume and its record, and its origin if no
// volume reads it any more, under the lock, answering whether this call removed it.
func (d *Disk) removeDiscarded(ctx context.Context, pool *thinpool.Pool, v thinpool.Volume) (bool, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return false, err
	}

	// STILL THE VOLUME DISCARDED, AND STILL THE POOL IT WAS: another process may have
	// purged it meanwhile, or this one lost its pool.
	if now, ok := reg.Lookup(v.Name); !ok || !now.Discarded || now.ID != v.ID || d.pool != pool {
		return false, nil
	}

	ctx, cancel := context.WithTimeout(ctx, removeBound)
	defer cancel()

	// ITS LOOPS WERE LET GO BY ITS TRIM (prepareTrim); one left anyway holds the volume open,
	// which the removal's `dmsetup remove` is refused for, until the next pass.

	// THE POOL JUDGED RIGHT BEFORE THE ID, which holds the volume's blocks, goes.
	judge := func() error { return d.beforeFreeing(ctx, pool, reg) }
	if err := pool.RemoveVolumeJudged(ctx, v.ID, v.Name, judge); err != nil {
		return false, err
	}

	if err := reg.Forget(v.Name); err != nil {
		return false, err
	}

	if err := d.releaseIfUnread(ctx, reg, v.Origin); err != nil {
		d.log.Warn("could not release an origin no volume reads; the node's next reclaim will", "origin",
			v.Origin, "error", err)
	}

	return true, nil
}

// CloneRoot makes the thin volume name over generation's origin, of capacity or the
// origin's size if larger, and answers its device. A launch the pool cannot take is
// refused here: only CloneRootRecording, whose caller records where it is made first,
// makes one in the store.
func (d *Disk) CloneRoot(ctx context.Context, generation, name string, capacity config.ByteSize) (string, error) {
	return d.CloneRootRecording(ctx, generation, name, capacity, nil)
}

// CloneRootRecording is CloneRoot, except that where the pool cannot take the launch
// (absent, past its fill limit, out of space, failed, its fill unreadable, or too
// small for the volume) it makes it as an RBD clone in the store and counts it
// (#707): a node keeps its capacity while its pool cannot, and its OSDs take that
// launch's writes as they did before the pool. record is told the store's id before
// the clone is asked, and the clone is made only once it has recorded it, so the
// launch's jail names where it is whatever happens next; a nil record makes nothing
// in the store.
//
// RECORDED BEFORE IT IS MADE (the registry's Reserve, or the jail through record), so
// a node that restarts finds it and a teardown discards it where it is; an origin is
// recorded only after it is made, and one a crash left unrecorded is released by
// Reclaim. The origin's device is held open until the volume holds it, so its number
// cannot go to another image in between.
func (d *Disk) CloneRootRecording(
	ctx context.Context, generation, name string, capacity config.ByteSize, record func(store string) error,
) (string, error) {
	if capacity < 0 {
		return "", fmt.Errorf("thinroot: root disk %s cannot have a negative capacity, got %s", name, capacity)
	}

	device, reason, err := d.cloneOnPool(ctx, generation, name, capacity)
	if reason == "" {
		return device, err
	}

	if record == nil {
		return "", err
	}

	d.log.Warn("the root pool cannot take a root disk, so it is made in the site's store", "name", name,
		"reason", reason, "error", err)

	return d.cloneInStore(ctx, generation, name, capacity, reason, record)
}

// The reasons a launch is made in the store, as its record names them.
const (
	FallbackUnavailable = "unavailable"
	FallbackFull        = "full"
	FallbackUnreadable  = "unreadable"
)

// reasonFor is the reason a launch the pool refused with err is made in the store, or
// none for an error that is the launch's failure: a mark of lost writes that could
// not be written, an origin that could not be made.
func reasonFor(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errPoolAbsent):
		return FallbackUnavailable
	case errors.Is(err, ErrPoolFull):
		return FallbackFull
	case errors.Is(err, errUnreadable):
		return FallbackUnreadable
	default:
		return ""
	}
}

// cloneInStore makes name as an RBD clone in the store, the store's id recorded for it
// first, and records the launch made there once the clone is; an origin the pool's
// attempt left unread is released.
func (d *Disk) cloneInStore(
	ctx context.Context, generation, name string, capacity config.ByteSize, reason string,
	record func(store string) error,
) (string, error) {
	// ASKED WITH NO LOCK HELD, RIGHT BEFORE THE RECORD: a store slow to answer holds up
	// no volume's clone or discard. BOUND WHERE THE STORE BINDS (#2369): the store recorded
	// is the one the clone is made in, whatever its configuration does meanwhile.
	pinned, store, err := pinnedStore(ctx, d.store)
	if err == nil && store == "" {
		err = errors.New("the store named none")
	}

	if err != nil {
		return "", fmt.Errorf("thinroot: the store %s would be made in cannot be named, so it is not made: %w", name,
			err)
	}

	// WHAT THE LAUNCH READ UNBOUND, ASKED AGAIN WHERE THE ROOT WOULD BE MADE (#2397), before it is recorded: a
	// fallback is rare, and a launch the pool takes asks nothing more.
	if err := d.sameWhereBound(pinned, generation, store); err != nil {
		return "", err
	}

	if err := record(store); err != nil {
		return "", fmt.Errorf("thinroot: record that %s is made in %s, before it is: %w", name, store, err)
	}

	device, err := d.store.CloneRoot(pinned, generation, name, capacity)
	if err != nil {
		return "", err
	}

	// THE COUNT IS PART OF THE LAUNCH: a clone the node cannot count is one billet
	// check and the metrics would show as none, so it fails the launch, whose unwind
	// discards it where the jail recorded it.
	unlock, err := d.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()

	if err := d.recordFallback(reason); err != nil {
		return "", fmt.Errorf("thinroot: count a root disk made in the store instead of the pool: %w", err)
	}

	if reg, err := thinpool.OpenRegistry(d.dir); err == nil {
		for _, o := range reg.Origins() {
			if err := d.releaseIfUnread(ctx, reg, o.Name); err != nil {
				d.log.Warn("could not release an origin no volume reads; the node's next reclaim will", "origin",
					o.Name, "error", err)
			}
		}
	}

	return device, nil
}

// cloneOnPool makes the volume on the pool, or answers why the pool cannot take it,
// with nothing of the launch's left on the pool; an error with no reason is a launch
// that failed.
func (d *Disk) cloneOnPool(
	ctx context.Context, generation, name string, capacity config.ByteSize,
) (string, string, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return "", "", err
	}

	// A CHUNK OF THIS NAME'S EARLIER VOLUME BEING DISCARDED, with the lock let go (#1502):
	// its device is held open, so its removal below would be refused; the launch waits for
	// the discard without the lock, then takes it again and goes on.
	for trimming := d.trimOf(name); trimming != nil; trimming = d.trimOf(name) {
		unlock()

		select {
		case <-trimming:
		case <-ctx.Done():
			return "", "", fmt.Errorf("thinroot: waited for the discard of %s's earlier volume: %w", name,
				context.Cause(ctx))
		}

		if unlock, err = d.lock(ctx); err != nil {
			return "", "", err
		}
	}

	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return "", "", err
	}

	// A RECORD OF THIS NAME IS A LAUNCH A CRASH CUT SHORT, or one discarded, which no
	// guest uses: the provider claims a lease's jail before it asks for the disk and
	// refuses a jail that exists. Its volume, if any, is removed and made again, on
	// any pool that can still remove one (one out of data space can); and while the
	// pool cannot remove it, the launch is refused rather than made in the store: the
	// record would stay live beside it, and the pool's marks of lost writes would name
	// the launch's guest though its disk is in the store.
	stale, hadStale := reg.Lookup(name)
	if !hadStale {
		// THE ABSENCE MADE DURABLE FIRST: a process that died between a Forget's
		// rename and its directory's flush left a removal a power loss could undo,
		// and a clone made in the store beside a record of its name would be taken
		// for the volume by a teardown that finds the record.
		if err := reg.Sync(); err != nil {
			return "", "", err
		}
	}

	if hadStale {
		if d.pool == nil {
			return "", "", fmt.Errorf("thinroot: %s's record from an earlier launch waits on the pool, which cannot "+
				"be used now: %w", name, errPoolAbsent)
		}

		if err := d.removeVolume(ctx, reg, stale); err != nil {
			return "", "", fmt.Errorf("thinroot: %s's record from an earlier launch cannot be removed, so it is not "+
				"launched again: %w", name, err)
		}
	}

	// THE POOL STILL ON THE ATTACHMENT IT WAS PROVED ON, before its status is read or anything
	// recorded (#1496): a reading of whatever device now carries its name could mark every
	// volume as having lost writes. One that moved, or that cannot be told, takes no launch,
	// which is made in the store, and is said: only the node's next start proves it again.
	if err := d.pool.Bound(); err != nil {
		if errors.Is(err, thinpool.ErrMoved) {
			d.log.Error("the root pool is no longer on the drive it was proved on; root disks are made in the "+
				"site's store until the node is restarted and proves it again", "error", err)
		}

		err = fmt.Errorf("%w: %w", errPoolAbsent, err)

		return "", reasonFor(err), err
	}

	if err := d.roomForAnother(ctx, reg); err != nil {
		return "", reasonFor(err), err
	}

	origin, held, err := d.mapOrigin(ctx, reg, generation)
	if err != nil {
		return "", reasonFor(err), err
	}
	defer func() {
		if err := held.Close(); err != nil {
			d.log.Warn("could not let an origin's device go", "origin", origin, "error", err)
		}
	}()

	size := max(int64(capacity), held.Size)
	sectors := (size-1)/512 + 1

	// ASKED AGAIN AFTER THE ORIGIN, which can take an rbd clone and a map: the
	// guests already running go on writing meanwhile. And the volume must fit in the
	// room left, so no job's own disk can fill the pool alone (ADR-029's amendment).
	if err := d.roomFor(ctx, reg, sectors); err != nil {
		return "", reasonFor(err), err
	}

	volume, err := reg.Reserve(name, origin)
	if err != nil {
		return "", "", err
	}

	err = d.pool.CreateVolume(ctx, volume.ID, name, held.Path, sectors)

	// AND ONCE MORE AFTER THE VOLUME: a pool that filled while it was made gives no
	// root disk, since the guest's first writes would fail.
	var room error
	if err == nil {
		room = d.roomFor(ctx, reg, sectors)
	}

	// THE EPISODE OF LAUNCHES IN THE STORE ENDS WITH THIS ONE, or the launch fails: a
	// record left would say the pool takes nothing.
	if err == nil && room == nil {
		err = d.endFallback()
	}

	if err != nil || room != nil {
		// THE RECORD GOES ONLY WITH THE VOLUME: a failure can leave the thin id in
		// the pool (CreateVolume joins its deletion's failure), and a record that
		// went first would leave it to nobody. The removal is idempotent; one that
		// fails keeps the record for the jail's teardown.
		cleanupCtx := context.WithoutCancel(ctx)
		if removeErr := d.removeFresh(cleanupCtx, reg, volume); removeErr != nil {
			return "", "", errors.Join(err, room, removeErr)
		}

		if err != nil {
			return "", "", err
		}

		return "", reasonFor(room), room
	}

	// THE ORIGIN THE REMOVED RECORD READ, which no volume may read now.
	if hadStale && stale.Origin != origin {
		if err := d.releaseIfUnread(ctx, reg, stale.Origin); err != nil {
			d.log.Warn("could not release an origin no volume reads", "origin", stale.Origin, "error", err)
		}
	}

	return d.deviceOf(ctx, name), "", nil
}

// WithDirectLoops makes every later launch on the pool for which proved answers true a
// direct-I/O loop over its volume (#1498); proved is asked before each loop is made, and a
// launch it answers false for is handed its volume. Called once, before the disk's first
// launch.
func (d *Disk) WithDirectLoops(proved func() bool) *Disk {
	d.directLoops = proved

	return d
}

// deviceOf is the device a launch of the volume name is handed: a direct-I/O loop over it
// where the disk makes them, or the volume. A loop that cannot be made costs only the merge,
// so the launch takes the volume and it is said; one left attached unproved holds the volume
// open, which its discard detaches.
func (d *Disk) deviceOf(ctx context.Context, name string) string {
	device := "/dev/mapper/" + name
	if d.directLoops == nil || !d.directLoops() {
		return device
	}

	loop, err := d.pool.AttachDirectLoop(ctx, name)
	if err != nil {
		d.log.Warn("could not attach a direct-I/O loop over a root disk, so its guest writes the volume itself",
			"volume", name, "error", err)

		return device
	}

	return loop
}

// detachLoops detaches the loops over the volume name before anything of it goes (#1498): a
// loop still attached holds the volume open, so its discard and removal are refused, which
// is the proof the loop is gone; this lets the last close's detach happen at once.
func (d *Disk) detachLoops(ctx context.Context, pool *thinpool.Pool, name string) {
	if pool == nil {
		return
	}

	if err := pool.DetachLoops(ctx, name); err != nil {
		d.log.Warn("a loop over a removed root disk could not be let go yet; its blocks stay until it is",
			"volume", name, "error", err)
	}
}

// originFor is the recorded origin of generation, made and recorded if there is none. A
// recorded one is used without asking the store where it is (#1503): its name is drawn at
// random, so only the store that made it maps it, and a map that fails asks then
// (mapOrigin).
func (d *Disk) originFor(ctx context.Context, reg *thinpool.Registry, generation string) (string, error) {
	if origin, ok := reg.OriginFor(generation); ok {
		return origin, nil
	}

	return d.makeOrigin(ctx, reg, generation)
}

// mapOrigin maps generation's origin for a volume to read, made if there is none. A recorded
// origin that will not map is asked where it is (#1503): one of another store, or one that
// cannot be told, no volume reads is kept and another made in this node's store; one a
// volume reads stays, and the launch is made in the store (errPoolAbsent), since the
// registry holds one origin a generation.
func (d *Disk) mapOrigin(ctx context.Context, reg *thinpool.Registry, generation string) (string,
	*ceph.OriginDevice, error,
) {
	origin, err := d.originFor(ctx, reg, generation)
	if err != nil {
		return "", nil, err
	}

	held, mapErr := d.store.MapOrigin(ctx, generation, origin)
	if mapErr == nil {
		return origin, held, nil
	}

	records, err := readOriginStores(d.dir)
	if err != nil {
		return "", nil, errors.Join(mapErr, err)
	}

	elsewhere, store, err := d.originElsewhere(ctx, reg, records, origin)
	if err != nil || !elsewhere {
		return "", nil, errors.Join(mapErr, err)
	}

	if readByAVolume(reg, origin) {
		return "", nil, fmt.Errorf("%w: generation %s's origin %s is in %s, not this node's store, and a volume "+
			"still reads it", errPoolAbsent, generation, origin, displayStore(store))
	}

	generationOfOrigin, _ := generationOf(reg, origin)
	if err := d.keepOrigin(reg, records, origin, store, generationOfOrigin); err != nil {
		return "", nil, err
	}

	origin, err = d.makeOrigin(ctx, reg, generation)
	if err != nil {
		return "", nil, err
	}

	held, err = d.store.MapOrigin(ctx, generation, origin)
	if err != nil {
		return "", nil, err
	}

	return origin, held, nil
}

// displayStore names a store for a message, or says it could not be told.
func displayStore(store string) string {
	if store == "" {
		return "a store that cannot be told"
	}

	return store
}

// RootStoreID names where this disk makes a root disk: a thin volume in this node's pool.
// A launch the pool cannot take is made in the store instead, which CloneRootRecording
// has the launch's jail record before the clone.
func (d *Disk) RootStoreID(context.Context) (string, error) {
	return RootStore, nil
}

// RootStoreHolds answers nil when a teardown of the root disk name, recorded as made in
// recorded, acts where it was made: a thin volume's, here, whether or not its volume is
// still in the pool; and anything recorded as made in a store, only when the store is
// that one (an RBD clone from before the node's root disks moved to a pool, or made
// while its pool could not take it), even when the pool also holds a volume of the
// name, whose launch made a clone in the store first.
func (d *Disk) RootStoreHolds(ctx context.Context, name, recorded string) error {
	if recorded == RootStore {
		return nil
	}

	// ASKED WITH NO LOCK HELD: a store slow to answer holds up no volume's clone or discard.
	now, err := d.store.StoreID(ctx)
	if err != nil {
		return err
	}

	if now != recorded {
		return fmt.Errorf("thinroot: %s was made in %s, and this node's store is %s", name, recorded, now)
	}

	return nil
}

// HoldsVolume answers whether the registry names a volume name, read without the disk's
// mutex or its lock, and its directory flushed when it does not, so a forget a crash left
// unflushed is not undone by a power loss after a caller acted on the answer: what a node
// routing a root disk's discard by its record asks before it discards in the store without
// the pool (#707), never waiting on a purge that holds the lock across a stalled discard.
// A name is recorded only by its own launch, which the provider's lock on the lease keeps
// from any teardown of the name in its process; a teardown in another process (a handover)
// that races one finds the volume held or not, and either answer discards safely, the
// store's discard being idempotent. A registry that cannot be read is could-not-tell.
func (d *Disk) HoldsVolume(name string) (bool, error) {
	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return false, err
	}

	if _, ok := reg.Lookup(name); ok {
		return true, nil
	}

	return false, reg.Sync()
}

// DiscardRoot discards the root disk name, its jail's record of where it was made
// unknown: a thin volume the registry holds is marked, and anything else goes to the
// store's discard, which is idempotent, as an RBD clone from before the node's root
// disks moved to a pool. Idempotent, as the provider requires.
func (d *Disk) DiscardRoot(ctx context.Context, name string) error {
	return d.discardRoot(ctx, name, "")
}

// DiscardRootRecorded discards the root disk name where its jail recorded it was made:
// a thin volume the registry holds is marked discarded, durably, for the purge to
// discard its blocks and remove it, as a store's discard moves a clone to its trash
// (#223), and as a volume whose pool cannot be used waits for it; and a disk recorded
// as made in a store is discarded there too, by name, once the store is proved to be
// that one, since a launch whose first try made a clone in the store and whose next
// made a volume on the pool holds both. A thin record whose volume the registry no
// longer holds is done. Idempotent, as the provider requires.
func (d *Disk) DiscardRootRecorded(ctx context.Context, name, recorded string) error {
	if recorded == "" {
		return errors.New("thinroot: a discard by its record needs the record")
	}

	return d.discardRoot(ctx, name, recorded)
}

// discardRoot is DiscardRoot and DiscardRootRecorded; recorded is empty when unknown.
func (d *Disk) discardRoot(ctx context.Context, name, recorded string) error {
	// ONLY IN THE STORE RECORDED, proved here as RootStoreHolds proves it, so a caller
	// that did not ask first discards nothing in a store configured since. Asked with
	// no lock held.
	if recorded != "" && recorded != RootStore {
		if err := d.RootStoreHolds(ctx, name, recorded); err != nil {
			return err
		}
	}

	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return err
	}

	// THE MARK IS THE THIN VOLUME'S DISCARD: the provider asks only once the guest is
	// proved gone. Asked again of a volume already marked, the mark is flushed again,
	// since a process that died between its rename and its directory's flush left a
	// mark a power loss could take after the jail was gone.
	volume, ok := reg.Lookup(name)
	if ok {
		if err := reg.MarkDiscarded(volume.Name); err != nil {
			return err
		}

		// ITS LOOPS ARE THE PURGE'S TO LET GO (#1498), before it trims or removes the volume:
		// the mark touches nothing on the pool.
		d.kickPurge(ctx)
	}

	switch {
	case recorded == RootStore:
		// THE ABSENCE MADE DURABLE: a process that died between a Forget's rename and
		// its directory's flush left a removal a power loss could undo, and the
		// provider removes the jail on this answer.
		if !ok {
			return reg.Sync()
		}

		return nil
	case recorded == "" && ok:
		return nil
	}

	if !ok {
		if err := reg.Sync(); err != nil {
			return err
		}
	}

	return d.store.DiscardRoot(ctx, name)
}

// removeVolume removes a recorded volume from the pool, its guests judged first, and
// then its record.
func (d *Disk) removeVolume(ctx context.Context, reg *thinpool.Registry, volume thinpool.Volume) error {
	pool := d.pool
	d.detachLoops(ctx, pool, volume.Name)

	if err := pool.RemoveVolumeJudged(ctx, volume.ID, volume.Name, func() error {
		return d.beforeFreeing(ctx, pool, reg)
	}); err != nil {
		return err
	}

	return reg.Forget(volume.Name)
}

// removeFresh removes a volume this launch made and handed no guest, its pool's status
// judged first and its events not (#1493): nothing has written to it, so its removal
// gives the pool no room back that could end an episode unseen, and a launch whose
// pool's events cannot be judged goes to the store rather than fail on its own volume.
func (d *Disk) removeFresh(ctx context.Context, reg *thinpool.Registry, volume thinpool.Volume) error {
	// NO LOOP TO LET GO: a launch's loop is attached only once its volume is made and room
	// for it judged, after the last of this function's callers.
	pool := d.pool
	if err := pool.RemoveVolumeJudged(ctx, volume.ID, volume.Name, func() error {
		status, err := pool.Observe(ctx)
		if err != nil {
			return fmt.Errorf("thinroot: the root pool's status cannot be read, so nothing is freed on it: %w", err)
		}

		return d.markIfLosing(reg, status)
	}); err != nil {
		return err
	}

	return reg.Forget(volume.Name)
}

// Reclaimed is what one Reclaim released, and what it kept.
type Reclaimed struct {
	// Unread is the recorded origins no volume read, released.
	Unread []string
	// Owed is the origins owed a release (kept, or recorded and never named by the registry),
	// released in this node's store.
	Owed []string
	// Unrecorded is the origins under the node's prefix nothing recorded, released.
	Unrecorded []string
	// Kept is the origins owed a release in another store, or in one that cannot be told,
	// which this node does not release (#1503).
	Kept []OriginRecord
}

// Reclaim releases every origin of this node no volume reads, each only in the store it was
// made in (#1503): the recorded ones no volume names, the ones owed a release whose store is
// this node's, and the ones under its prefix nothing records, which a crash between an
// origin's clone and its record leaves. An origin of another store, or of one that cannot be
// told, is kept and answered as kept. A listing, a store's id or a record that cannot be read
// releases nothing it would have judged by it.
//
// VOLUMES ARE THE PROVIDER'S: each has the jail its launch claimed first, and a
// jail's teardown discards its disk, so Reclaim leaves every recorded volume alone.
func (d *Disk) Reclaim(ctx context.Context) (Reclaimed, error) {
	// ONE CLUSTER FOR EVERY RELEASE (#2369): where each origin is, and its release, answered by the store this
	// node's configuration named when the reclaim began.
	ctx, pinErr := boundStore(ctx, d.store)
	if pinErr != nil {
		return Reclaimed{}, fmt.Errorf("thinroot: bind the reclaim to this node's store, so nothing was released: %w",
			pinErr)
	}

	unlock, err := d.lock(ctx)
	if err != nil {
		return Reclaimed{}, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return Reclaimed{}, err
	}

	var (
		done     Reclaimed
		failures []error
	)

	recorded := map[string]bool{}

	for _, o := range reg.Origins() {
		recorded[o.Name] = true

		if readByAVolume(reg, o.Name) {
			continue
		}

		released, err := d.releaseUnread(ctx, reg, o.Name)
		if err != nil {
			failures = append(failures, err)

			continue
		}

		if released {
			done.Unread = append(done.Unread, o.Name)
		}
	}

	records, err := readOriginStores(d.dir)
	if err != nil {
		return done, errors.Join(append(failures, err)...)
	}

	now, err := d.store.StoreID(ctx)
	if err != nil {
		return done, errors.Join(append(failures, err)...)
	}

	listed, err := d.store.Origins(ctx, d.prefix)
	if err != nil {
		return done, errors.Join(append(failures, err)...)
	}

	// THE NAMES RECORDED BEFORE ANY IS RELEASED: one released below is no unrecorded one.
	owed := map[string]bool{}
	for name := range records {
		owed[name] = true
	}

	released, kept, err := d.releaseKept(ctx, reg, records, now, listed)
	done.Owed, done.Kept = released, kept

	if err != nil {
		failures = append(failures, err)
	}

	for _, name := range listed {
		if recorded[name] || owed[name] {
			continue
		}

		if err := d.store.ReleaseOrigin(ctx, name); err != nil {
			failures = append(failures, err)

			continue
		}

		done.Unrecorded = append(done.Unrecorded, name)
	}

	return done, errors.Join(failures...)
}

// recordLimit bounds what this package reads of its records: a record larger is
// refused, never cut.
const recordLimit = 4 << 20

// fallbackFile is the record, under the state directory, of the launches made in the
// store because the pool could not take them, since the last one it did.
const fallbackFile = "root-pool-fallback.json"

// Waiting reads, under the volumes' lock (shared, so it waits for a writer and stops
// none), how many volumes the registry under dir holds for the purge, discarded, and
// how many it holds not discarded; a lock it cannot take within lockWait or a
// registry it cannot read is an error, never none.
func Waiting(ctx context.Context, dir string) (int, int, error) {
	volumes, err := Recorded(ctx, dir)
	if err != nil {
		return 0, 0, err
	}

	var discarded, live int

	for _, v := range volumes {
		if v.Discarded {
			discarded++
		} else {
			live++
		}
	}

	return discarded, live, nil
}

// Recorded reads, as Waiting does, every volume the registry under dir holds.
func Recorded(ctx context.Context, dir string) ([]thinpool.Volume, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("thinroot: the state directory %q is not absolute", dir)
	}

	// A STATE DIRECTORY THAT CANNOT BE READ IS COULD NOT TELL, never a node holding
	// nothing: every record under it would read as absent too.
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("thinroot: the state directory %s cannot be read: %w", dir, err)
	}

	if !info.IsDir() {
		return nil, fmt.Errorf("thinroot: the state directory %s is not a directory", dir)
	}

	var volumes []thinpool.Volume

	err = readShared(ctx, dir, func() error {
		var err error
		volumes, err = recordedVolumes(dir)

		return err
	})

	return volumes, err
}

// readShared runs read under the volumes' lock under dir, shared, so it waits for a writer
// and stops none; a lock it cannot take within lockWait is an error, never none.
//
// NO FILE MADE: a node that never ran with a pool has no lock and no registry, a proved
// none; a registry with no lock beside it is read without one.
func readShared(ctx context.Context, dir string, read func() error) error {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		readErr := read()

		// A WRITER THAT STARTED DURING THE READ made the lock first: the read may mix
		// its files, so it is taken again under the lock.
		if _, statErr := os.Lstat(filepath.Join(dir, lockFile)); errors.Is(statErr, fs.ErrNotExist) {
			return readErr
		}

		f, err = os.OpenFile(filepath.Join(dir, lockFile), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	}

	if err != nil {
		return fmt.Errorf("thinroot: open the volume lock: %w", err)
	}
	defer func() { _ = f.Close() }()

	deadline := time.Now().Add(lockWait)

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			break
		}

		if !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("thinroot: lock the volumes: %w", err)
		}

		if ctx.Err() != nil || time.Now().After(deadline) {
			return errors.New("thinroot: the volumes stayed locked by another process")
		}

		time.Sleep(20 * time.Millisecond)
	}

	return read()
}

// recordedVolumes reads the volumes the registry under dir holds.
func recordedVolumes(dir string) ([]thinpool.Volume, error) {
	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		return nil, err
	}

	return reg.Volumes(), nil
}

// fallbackPath is the record of launches made in the store under the state directory dir.
func fallbackPath(dir string) string { return filepath.Join(dir, fallbackFile) }

// Fallback is the record of root disks made in the store because the pool could not
// take them: the reason the last one gave, when the first and the last were made,
// and how many there were, since the last launch the pool took. `billet check`, the
// node's metrics and the host role's alert read it (#707).
type Fallback struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
	Last   time.Time `json:"last"`
	Count  int       `json:"count"`
}

// ReadFallback reads the record under dir: none, the record, or an error for one that
// is there and cannot be read, which is could not tell, never none.
func ReadFallback(dir string) (Fallback, bool, error) {
	data, err := regularfile.ReadFile(fallbackPath(dir), recordLimit, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return Fallback{}, false, nil
	}

	if err != nil {
		return Fallback{}, false, fmt.Errorf("thinroot: read the record of root disks made in the store: %w", err)
	}

	var f Fallback
	if err := json.Unmarshal(data, &f); err != nil || f.Count < 1 || f.Since.IsZero() || f.Last.Before(f.Since) ||
		(f.Reason != FallbackUnavailable && f.Reason != FallbackFull && f.Reason != FallbackUnreadable) {
		return Fallback{}, false, fmt.Errorf("thinroot: the record of root disks made in the store is not one")
	}

	return f, true, nil
}

// recordFallback adds one launch made in the store to the record, durably; the caller
// holds the lock. A record that cannot be read is left as it is, never started again,
// so the count and its start are never shown as fewer than they were.
func (d *Disk) recordFallback(reason string) error {
	now := time.Now().UTC()
	if d.now != nil {
		now = d.now().UTC()
	}

	f, ok, err := ReadFallback(d.dir)
	if err != nil {
		return err
	}

	if !ok {
		f = Fallback{Since: now}
	}

	// A CLOCK STEPPED BACK never makes the record one ReadFallback refuses.
	f.Reason, f.Last = reason, now
	if f.Last.Before(f.Since) {
		f.Last = f.Since
	}
	f.Count++

	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}

	_, err = (durablefile.Installer{}).Install(d.dir, fallbackFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	})

	return err
}

// endFallback removes the record once a launch is on the pool again; the caller holds
// the lock.
func (d *Disk) endFallback() error {
	err := os.Remove(fallbackPath(d.dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	// GONE, so the launch stands: a flush that fails could bring the record back on a
	// power loss, which says launches went to the store that did, never that none did.
	if err := (durablefile.Installer{}).SyncDirectory(d.dir); err != nil {
		d.log.Warn("could not flush the end of the record of root disks made in the store", "error", err)
	}

	return nil
}

// lock takes this process's mutex and then the lock file, waiting at most lockWait
// for another process, and answers the release.
func (d *Disk) lock(ctx context.Context) (func(), error) {
	d.mu.Lock()

	f, err := os.OpenFile(filepath.Join(d.dir, lockFile), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		d.mu.Unlock()

		return nil, fmt.Errorf("thinroot: open the volume lock: %w", err)
	}

	deadline := time.Now().Add(lockWait)

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}

		if !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EWOULDBLOCK) {
			d.mu.Unlock()

			return nil, errors.Join(fmt.Errorf("thinroot: lock the volumes: %w", err), f.Close())
		}

		if ctx.Err() != nil {
			d.mu.Unlock()

			return nil, errors.Join(fmt.Errorf("thinroot: gave up waiting for the volume lock: %w", context.Cause(ctx)),
				f.Close())
		}

		if time.Now().After(deadline) {
			d.mu.Unlock()

			return nil, errors.Join(fmt.Errorf("thinroot: the volumes stayed locked by another process past %s",
				lockWait), f.Close())
		}

		time.Sleep(20 * time.Millisecond)
	}

	return func() {
		if err := f.Close(); err != nil {
			d.log.Warn("could not close the volume lock", "error", err)
		}

		d.mu.Unlock()
	}, nil
}

// storePinner is a store whose operations can be bound to one cluster (#2369), as the Ceph client's are.
type storePinner interface {
	PinStore(ctx context.Context, expected string) (context.Context, string, error)
}

// pinnedStore answers ctx bound to one cluster for an operation that releases origins in store (#2369), and the
// store it is bound to, so that where the operation reads its store's id, lists its origins and releases them are
// all answered by that cluster however the host's configuration moves; a store that binds nothing answers its id
// as it did.
func pinnedStore(ctx context.Context, store Store) (context.Context, string, error) {
	if pinner, ok := store.(storePinner); ok {
		return pinner.PinStore(ctx, "")
	}

	id, err := store.StoreID(ctx)

	return ctx, id, err
}

// boundStore is ctx bound to one cluster for an operation that releases origins in store (#2369), asking nothing
// of a store that binds nothing.
func boundStore(ctx context.Context, store Store) (context.Context, error) {
	pinner, ok := store.(storePinner)
	if !ok {
		return ctx, nil
	}

	pinned, _, err := pinner.PinStore(ctx, "")

	return pinned, err
}

// PinRootStore answers ctx bound to the store recorded (#2369), as RootStoreHolds proves it holds name: a volume
// on the pool is this node's alone and binds nothing, and a clone recorded in a store is bound to that store's
// cluster once proved it.
func (d *Disk) PinRootStore(ctx context.Context, name, recorded string) (context.Context, error) {
	if recorded == RootStore {
		return ctx, nil
	}

	if pinner, ok := d.store.(storePinner); ok {
		pinned, _, err := pinner.PinStore(ctx, recorded)
		if err != nil {
			return ctx, fmt.Errorf("thinroot: %s was made in %s: %w", name, recorded, err)
		}

		return pinned, nil
	}

	now, err := d.store.StoreID(ctx)
	if err != nil {
		return ctx, err
	}

	if now != recorded {
		return ctx, fmt.Errorf("thinroot: %s was made in %s, and this node's store is %s", name, recorded, now)
	}

	return ctx, nil
}
