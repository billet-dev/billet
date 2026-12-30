package firecracker

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/provider"
)

const (
	lifecycleDirName     = ".billet-instances"
	lifecycleExecDirName = ".billet-instance-executables"
)

var _ provider.StartHoldingLister = (*Provider)(nil)

// ListHoldsStarts says that List and a launch exclude each other (lockLifecycle, lockLease).
func (*Provider) ListHoldsStarts() {}

// lockLifecycle takes the host-wide lifecycle lock EXCLUSIVELY, for a pass that
// judges every lease at once: List reconciles lifecycle records that have no jail,
// and a launch between its reservation and its jail looks exactly like that, so
// no per-lease operation may run during the pass but one that makes, removes and
// records nothing: a restore whose fork is proving itself, its jail there, which
// gives its share up for the wait (leaseLock.withoutHost, #1051). It also excludes
// every deployment and every older billet sharing the host, which take it
// exclusively for each launch and teardown.
//
// THE WHOLE GATE IS HELD ACROSS ANOTHER PROCESS'S HOLD FOR A BURST AT MOST (#1051): the
// flock is tried under the gate for up to a burst (gateBurstFor), which keeps this
// process's new launches out for that long, and one another process still holds then
// gives the gate back, admitting whatever queued during the burst, and queues again
// behind it. A billet whose lease lock takes the host share before its stripe can hold
// that share while it waits on the stripe of a restore here, and that restore, taking its
// own share back, waits on this gate: held across the whole wait, nothing moved.
func (p *Provider) lockLifecycle(ctx context.Context) (func(), error) {
	path := filepath.Join(p.cfg.ChrootBase, ".billet-lifecycle.lock")
	said := false

	for {
		if err := p.gate().Acquire(ctx, lifecycleGateSize); err != nil {
			return nil, fmt.Errorf("firecracker: wait for the lifecycle lock: %w", err)
		}

		lock, err := p.tryFlockFor(ctx, path, &said)
		if err == nil {
			return func() {
				_ = lock.Close()
				p.gate().Release(lifecycleGateSize)
			}, nil
		}

		// EVERYTHING QUEUED IS SERVED BY THE RELEASE ITSELF, so the next Acquire queues behind
		// it at once: no pause, which would only let in what had not queued.
		p.gate().Release(lifecycleGateSize)

		if !errors.Is(err, errLockHeld) {
			return nil, err
		}
	}
}

// tryFlockFor tries the host's flock exclusively every lifecycleLockPoll for up to a
// burst, answering errLockHeld if another holder kept it that long, and saying to
// lifecycleWaits, once a List, that it found it held.
func (p *Provider) tryFlockFor(ctx context.Context, path string, said *bool) (*os.File, error) {
	burst := time.NewTimer(p.gateBurstFor())
	defer burst.Stop()

	poll := time.NewTicker(lifecycleLockPoll)
	defer poll.Stop()

	for {
		lock, err := tryFlockUnder(p.cfg.ChrootBase, path, unix.LOCK_EX)
		if err == nil {
			// NOT TAKEN FOR A CALLER THAT GAVE UP, as flockUnderNoting does.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, errors.Join(fmt.Errorf("firecracker: wait for the lock %s: %w", path, ctxErr),
					lock.Close())
			}

			return lock, nil
		}

		if !errors.Is(err, errLockHeld) {
			return nil, err
		}

		if !*said && p.lifecycleWaits != nil {
			p.lifecycleWaits(path, unix.LOCK_EX)
		}

		*said = true

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("firecracker: wait for the lock %s: %w", path, ctx.Err())
		case <-burst.C:
			return nil, errLockHeld
		case <-poll.C:
		}
	}
}

// lifecycleGateBurst is how long a List holds the whole gate while another process
// holds the host's flock before it gives the gate back: long enough that this process's
// launches do not slip in between its 20 ms tries. At each burst's end every launch that
// queued meanwhile is admitted, and List waits for those before its next burst; a
// restore here waiting on the gate to take its share back waits a burst for each List
// queued ahead of it.
const lifecycleGateBurst = time.Second

// gateBurstFor is the burst this provider's List holds the gate for: gateBurst where a
// test set one, lifecycleGateBurst otherwise.
func (p *Provider) gateBurstFor() time.Duration {
	if p.gateBurst > 0 {
		return p.gateBurst
	}

	return lifecycleGateBurst
}

// errLockHeld is a flock another holder has.
var errLockHeld = errors.New("the lock is held")

// tryFlockUnder takes one flock on path, a file under base, in the mode how, without
// waiting: errLockHeld when another holds it.
func tryFlockUnder(base, path string, how int) (*os.File, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("firecracker: create the lock directory %s: %w", base, err)
	}

	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("firecracker: open the lock %s: %w", path, err)
	}

	err = unix.Flock(int(lock.Fd()), how|unix.LOCK_NB)
	if err == nil {
		return lock, nil
	}

	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return nil, errors.Join(errLockHeld, lock.Close())
	}

	return nil, errors.Join(fmt.Errorf("firecracker: take the lock %s: %w", path, err), lock.Close())
}

// lifecycleGateSize is the whole of the in-process gate, which List takes and
// each launch or teardown takes one unit of. Larger than any number of guests a
// host could start at once.
const lifecycleGateSize = 1 << 20

// gate is the in-process lifecycle gate, made on first use so a Provider built
// without New still has one.
func (p *Provider) gate() *semaphore.Weighted {
	p.lifecycleOnce.Do(func() { p.lifecycleGate = semaphore.NewWeighted(lifecycleGateSize) })

	return p.lifecycleGate
}

// lockLease serializes the launch and teardown of one lease name while leases
// with other names proceed at once: the lease's stripe exclusively, then the
// host-wide lock SHARED, always in that order.
//
// THE STRIPE FIRST (#1051), so an operation waiting for a lease holds none of the
// host-wide gate: a restore gives its share up while its fork proves itself
// (leaseLock.withoutHost) and takes it back with its stripe held, behind any List
// queued meanwhile, and that List then waits only for holders that already hold
// their stripes. With the host share first, one waiting on the restore's stripe
// held a unit of the gate the List waited for, and the restore waited behind the
// List. So NOTHING WAITS ON A LEASE'S STRIPE WHILE IT HOLDS A UNIT OF THE GATE (a
// second lease's lock taken inside one already held would stop the same way), and
// nothing holding the whole gate takes one. A checkout's stripe (lockCheckout), taken
// inside a lease's lock, is another set of locks, which no holder of one waits on the
// gate under.
//
// CONCURRENT ACROSS LEASES because a node that launched one microVM at a time
// started one runner every 30 to 65 seconds whatever its free capacity (measured
// 2026-10-03, with 230 jobs queued). What a launch allocates on the host was
// already safe to race: a uid or tap is claimed by an atomic link, a claim is
// taken only after its jail exists, and a release compares before it deletes.
//
// STRIPED, NOT A FILE PER LEASE: removing a lock file another process may be
// about to open hands two holders two inodes, and keeping one per lease grows
// without bound. Two leases sharing a stripe merely wait for each other.
func (p *Provider) lockLease(ctx context.Context, id string) (func(), error) {
	held, err := p.holdLease(ctx, id)
	if err != nil {
		return nil, err
	}

	return held.release, nil
}

// leaseLock is one lease's lock, held: its stripe, and the host-wide share it was
// taken under, which only withoutHost gives up for a while.
type leaseLock struct {
	p      *Provider
	stripe *os.File
	// host is the host-wide flock held shared, with a unit of the in-process gate; nil
	// while given up, and after a share that could not be taken back.
	host *os.File
}

// holdLease is lockLease, answering the lock itself for a caller that gives its
// host-wide share up while it waits on a guest.
func (p *Provider) holdLease(ctx context.Context, id string) (*leaseLock, error) {
	if err := os.MkdirAll(p.cfg.ChrootBase, 0o700); err != nil {
		return nil, fmt.Errorf("firecracker: create the lock directory %s: %w", p.cfg.ChrootBase, err)
	}

	stripes := filepath.Join(p.cfg.ChrootBase, ".billet-lifecycle-leases")
	if err := os.MkdirAll(stripes, 0o700); err != nil {
		return nil, fmt.Errorf("firecracker: create the lease lock directory: %w", err)
	}

	stripe, err := p.flockLifecycle(ctx, stripePath(stripes, id), unix.LOCK_EX)
	if err != nil {
		return nil, err
	}

	held := &leaseLock{p: p, stripe: stripe}

	if err := held.takeHost(ctx); err != nil {
		return nil, errors.Join(err, stripe.Close())
	}

	return held, nil
}

// takeHost takes the host-wide share: a unit of the in-process gate, then the flock.
func (l *leaseLock) takeHost(ctx context.Context) error {
	if err := l.p.gate().Acquire(ctx, 1); err != nil {
		return fmt.Errorf("firecracker: wait for the lifecycle lock: %w", err)
	}

	host, err := l.p.flockLifecycle(ctx, filepath.Join(l.p.cfg.ChrootBase, ".billet-lifecycle.lock"),
		unix.LOCK_SH)
	if err != nil {
		l.p.gate().Release(1)

		return err
	}

	l.host = host

	return nil
}

// giveHost gives the host-wide share up, if it is held.
func (l *leaseLock) giveHost() {
	if l.host == nil {
		return
	}

	_ = l.host.Close()
	l.host = nil
	l.p.gate().Release(1)
}

// release lets the whole lock go: the host-wide share, then the stripe.
func (l *leaseLock) release() {
	l.giveHost()
	_ = l.stripe.Close()
}

// withoutHost runs wait with the lease's stripe held and its host-wide share given up
// (#1051), so a List is not held behind a guest that does not answer, and takes the
// share back before it returns, whatever wait answered.
//
// ONLY A WAIT THAT MAKES, REMOVES AND RECORDS NOTHING: List takes the whole gate to
// exclude the moments between a lease's reservation and its jail, and between its
// jail's removal and its record's, and a lease inside wait is in neither. Its jail is
// there, so List reports it as runState reads it, and reconciles nothing of it.
//
// TAKEN BACK ON A BOUND OF ITS OWN, never the caller's: what follows (a release, or an
// unwind that removes the jail before its record) needs the share, and a caller that
// gave up must not make the unwind run without it. A share that could not be taken
// back is errHostShareLost, and its caller unwinds nothing; a later Destroy does.
// A nil lock is one the caller does not hold, and wait runs as it is.
func (l *leaseLock) withoutHost(ctx context.Context, wait func() error) error {
	if l == nil {
		return wait()
	}

	l.giveHost()

	err := wait()

	retake, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostShareRetake)
	defer cancel()

	asked := time.Now()
	takeErr := l.takeHost(retake)

	// SAID WHEN IT WAS SLOW, since a restore that waited here waited behind a List and the
	// lifecycle operations in flight that List waited for.
	if waited := time.Since(asked); waited > hostShareSlow {
		l.p.log.Warn("waited to take a lease's host-wide lifecycle share back after its wait on a guest",
			"waited", waited.Round(time.Millisecond), "error", takeErr)
	}

	if takeErr != nil {
		return errors.Join(err, fmt.Errorf("%w: %w", errHostShareLost, takeErr))
	}

	return err
}

// hostShareRetake bounds the wait to take a lease's host-wide share back. A List holds
// the whole gate while it reads the host's jails, asks each one's VMM whether it runs
// and cleans up what interrupted launches left, and it is queued behind every lifecycle
// operation in flight (a cold launch's clone, a Destroy's stop), and the retake behind
// it, so the bound is the longest of those, not a List's.
const hostShareRetake = 10 * time.Minute

// hostShareSlow is how long a retake waits before it is said.
const hostShareSlow = 5 * time.Second

// errHostShareLost is a lease whose host-wide share, given up while it waited on its
// guest, could not be taken back: nothing of it may be removed without the share, so
// it is left for a later Destroy.
var errHostShareLost = errors.New("the host-wide lifecycle share given up during a wait could not be taken back")

// leaseLockStripes is how many lease locks a host keeps, and how many checkout locks.
const leaseLockStripes = 256

// stripePath is the lock file key is kept in, one of leaseLockStripes under stripes.
func stripePath(stripes, key string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(key))

	return filepath.Join(stripes, strconv.Itoa(int(hash.Sum32()%leaseLockStripes))+".lock")
}

// flockLifecycle waits for one flock on path, in the mode how names, saying to
// lifecycleWaits, when a test set it, that it found the lock held.
func (p *Provider) flockLifecycle(ctx context.Context, path string, how int) (*os.File, error) {
	var waiting func()
	if p.lifecycleWaits != nil {
		waiting = func() { p.lifecycleWaits(path, how) }
	}

	return flockUnderNoting(ctx, p.cfg.ChrootBase, path, how, waiting)
}

// flockUnder waits for one flock on path, a file under base, in the mode how.
func flockUnder(ctx context.Context, base, path string, how int) (*os.File, error) {
	return flockUnderNoting(ctx, base, path, how, nil)
}

// flockUnderNoting is flockUnder, calling waiting, when given, once it first finds the
// lock held.
func flockUnderNoting(ctx context.Context, base, path string, how int, waiting func()) (*os.File, error) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("firecracker: create the lock directory %s: %w", base, err)
	}

	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("firecracker: open the lock %s: %w", path, err)
	}

	ticker := time.NewTicker(lifecycleLockPoll)
	defer ticker.Stop()

	for {
		err := unix.Flock(int(lock.Fd()), how|unix.LOCK_NB)
		if err == nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, errors.Join(
					fmt.Errorf("firecracker: wait for the lock %s: %w", path, ctxErr),
					lock.Close(),
				)
			}

			return lock, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return nil, errors.Join(fmt.Errorf("firecracker: take the lock %s: %w", path, err),
				lock.Close())
		}

		if waiting != nil {
			waiting()
			waiting = nil
		}

		select {
		case <-ctx.Done():
			return nil, errors.Join(fmt.Errorf("firecracker: wait for the lock %s: %w", path, ctx.Err()),
				lock.Close())
		case <-ticker.C:
		}
	}
}

const lifecycleLockPoll = 20 * time.Millisecond

func (p *Provider) lifecycleDir() string {
	return filepath.Join(p.cfg.ChrootBase, lifecycleDirName)
}

func (p *Provider) lifecycleFile(id string) string {
	return filepath.Join(p.lifecycleDir(), id)
}

func (p *Provider) lifecycleExecDir() string {
	return filepath.Join(p.cfg.ChrootBase, lifecycleExecDirName)
}

func (p *Provider) lifecycleExecFile(id string) string {
	return filepath.Join(p.lifecycleExecDir(), id)
}

// reserveLifecycle publishes deployment authority before a launch creates anything
// named after the lease. The caller holds lockLease through the whole launch: its
// stripe throughout, and its host-wide share but while a restore's fork proves itself.
func (p *Provider) reserveLifecycle(ctx context.Context, id string) error {
	if existing, found, err := p.findJail(id); err != nil {
		return err
	} else if found {
		return fmt.Errorf("firecracker: %w: %s already exists, and the jailer cannot reuse it",
			ErrJailExists, existing.dir())
	}

	if err := p.writeLifecycleOwner(id); err != nil {
		if errors.Is(err, os.ErrExist) {
			owner, readErr := lifecycleOwnerOf(p.lifecycleFile(id))
			if readErr != nil {
				return fmt.Errorf("firecracker: a lifecycle reservation for %s exists but its "+
					"deployment owner cannot be read: %w", id, readErr)
			}

			if owner != p.owner {
				return fmt.Errorf("firecracker: %w: %s is reserved by deployment %s",
					ErrJailExists, id, bounded(owner))
			}

			// The lock and the jail check above prove this is not an in-flight or
			// completed launch. Finish any cleanup a prior process left between the
			// durable reservation and the durable jail, then reserve afresh.
			if err := p.cleanupLifecycleOnly(ctx, id); err != nil {
				return fmt.Errorf("firecracker: reconcile the prior launch of %s: %w", id, err)
			}

			return p.writeLifecycleOwner(id)
		}

		return err
	}

	return nil
}

// authorizeLifecycle proves this deployment owns every destructive action for id.
// A pre-reservation jail is upgraded in place only after its exact owner marker
// supplies the missing authority.
func (p *Provider) authorizeLifecycle(id string, j jail, found bool) (bool, error) {
	record, err := lifecycleRecordOf(p.lifecycleFile(id))
	if err == nil {
		if record.owner != p.owner {
			return false, fmt.Errorf("firecracker: %s is reserved by deployment %s, not this one",
				id, bounded(record.owner))
		}

		execName := record.execName
		var execErr error
		if execName != "" {
			if found && execName != j.execName {
				return false, fmt.Errorf("firecracker: lifecycle authority for %s records executable %s, "+
					"but its jail is under %s", id, bounded(execName), bounded(j.execName))
			}

			execErr = p.ensureLifecycleExec(id, execName)
		} else {
			execName, execErr = lifecycleExecOf(p.lifecycleExecFile(id))
			if errors.Is(execErr, os.ErrNotExist) && found {
				execErr = p.writeLifecycleExec(id, j.execName)
				execName = j.execName
			}
		}
		if execErr != nil {
			return false, fmt.Errorf("firecracker: read lifecycle executable for %s: %w", id, execErr)
		}
		if found && execName != j.execName {
			return false, fmt.Errorf("firecracker: lifecycle authority for %s records executable %s, "+
				"but its jail is under %s", id, bounded(execName), bounded(j.execName))
		}

		return true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("firecracker: read lifecycle authority for %s: %w", id, err)
	}
	if !found {
		// A prior release may have removed the record and then failed to sync this
		// directory. Retrying the sync is what makes an idempotent Destroy finish the
		// durability promise instead of treating pathname absence as sufficient.
		if err := p.releaseLifecycle(id); err != nil {
			return false, fmt.Errorf("firecracker: finish absent lifecycle authority for %s: %w", id, err)
		}

		return false, nil
	}

	owner, err := ownerOf(j)
	if err != nil {
		return false, fmt.Errorf("firecracker: read which deployment owns %s: %w", j.dir(), err)
	}
	if owner != p.owner {
		return false, fmt.Errorf("firecracker: %s belongs to deployment %s, not to this one",
			j.dir(), bounded(owner))
	}
	if err := p.writeLifecycleRecord(id, j.execName); err != nil {
		return false, fmt.Errorf("firecracker: preserve lifecycle authority for %s: %w", id, err)
	}

	return true, nil
}

// writeLifecycleOwner installs one canonical owner record and makes its complete
// path durable before any allocation or teardown is allowed to proceed.
//
// A RESERVATION, so its root record says no root disk was asked for, bound to the record
// before the record's name is there (#1494): no crash leaves this binary's reservation
// without one, and a cleanup of it asks no store.
func (p *Provider) writeLifecycleOwner(id string) error {
	return p.writeLifecycle(id, p.execName, true)
}

// writeLifecycleRecord installs a lifecycle record for id's jail, which exists: whatever
// root disk it holds is its jail's to name, so no root record is written for it.
func (p *Provider) writeLifecycleRecord(id, execName string) error {
	return p.writeLifecycle(id, execName, false)
}

func (p *Provider) writeLifecycle(id, execName string, reservation bool) error {
	if err := validateLifecycleExecName(execName); err != nil {
		return err
	}
	if _, err := os.Lstat(p.lifecycleFile(id)); err == nil {
		return fmt.Errorf("firecracker: reserve lifecycle authority for %s: %w", id, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("firecracker: inspect lifecycle authority for %s: %w", id, err)
	}

	// The owner file is the authority older binaries understand. With it absent,
	// an executable sidecar can only be residue from a crash before publication or
	// from a rollback binary that completed teardown without knowing the sidecar.
	// A root record left the same way is removed by a reservation's bind before it
	// writes its own; a record written for a jail leaves one alone, since its link is
	// another inode's and reads as absent (#1494).
	if err := p.removeLifecycleExec(id); err != nil {
		return err
	}
	if err := p.writeLifecycleExec(id, execName); err != nil {
		return err
	}

	var bind func(string) error
	if reservation {
		bind = func(staged string) error { return p.bindRootRecord(id, staged) }
	}

	err := p.publishLifecycleFile(
		p.lifecycleDir(), p.lifecycleFile(id), "."+id+"-", p.owner+"\n", "authority", id, bind,
	)
	// A RESERVATION'S ROOT RECORD STAYS on a failure: a lifecycle record whose removal was
	// never flushed (a crash undoes it) or failed is one with no root disk, which its bound
	// none says, and one never published leaves a record the next reservation's bind, or a
	// List's sweep, removes.
	if err != nil {
		return errors.Join(err, p.removeLifecycleExec(id))
	}

	return nil
}

func (p *Provider) writeLifecycleExec(id, execName string) error {
	if err := validateLifecycleExecName(execName); err != nil {
		return err
	}

	return p.publishLifecycleFile(
		p.lifecycleExecDir(), p.lifecycleExecFile(id), "."+id+"-", execName+"\n", "executable", id, nil,
	)
}

func (p *Provider) ensureLifecycleExec(id, execName string) error {
	if existing, err := lifecycleExecOf(p.lifecycleExecFile(id)); err == nil && existing == execName {
		return nil
	}
	if err := p.removeLifecycleExec(id); err != nil {
		return err
	}

	return p.writeLifecycleExec(id, execName)
}

// publishLifecycleFile installs contents at path, a file in dir, by a link of a synced staged
// file, and syncs dir and its ancestors. bind, when given, runs on the staged file before it
// is linked, so what it makes of that inode is there before the name is.
func (p *Provider) publishLifecycleFile(dir, path, prefix, contents, kind, id string,
	bind func(staged string) error,
) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("firecracker: create the lifecycle %s directory %s: %w", kind, dir, err)
	}

	staged, err := os.CreateTemp(dir, prefix)
	if err != nil {
		return fmt.Errorf("firecracker: stage lifecycle %s for %s: %w", kind, id, err)
	}
	defer os.Remove(staged.Name())

	cleanup := func(cause error) error {
		return errors.Join(cause, staged.Close())
	}

	if _, err := staged.WriteString(contents); err != nil {
		return cleanup(fmt.Errorf("firecracker: write lifecycle %s for %s: %w", kind, id, err))
	}
	if err := p.syncFile(staged); err != nil {
		return cleanup(fmt.Errorf("firecracker: sync lifecycle %s for %s: %w", kind, id, err))
	}
	if err := staged.Close(); err != nil {
		return fmt.Errorf("firecracker: close lifecycle %s for %s: %w", kind, id, err)
	}
	if bind != nil {
		if err := bind(staged.Name()); err != nil {
			return err
		}
	}
	if err := os.Link(staged.Name(), path); err != nil {
		return fmt.Errorf("firecracker: publish lifecycle %s for %s: %w", kind, id, err)
	}
	if err := p.syncDir(dir); err != nil {
		return errors.Join(fmt.Errorf("firecracker: sync lifecycle %s for %s: %w", kind, id, err),
			p.removePublishedLifecycleFile(path, dir, kind, id))
	}
	if err := p.syncDirectoryAncestors(dir); err != nil {
		return errors.Join(err, p.removePublishedLifecycleFile(path, dir, kind, id))
	}

	return nil
}

// releaseLifecycle removes deployment authority only after every owned resource is
// gone. The caller holds lockLease for id, or lockLifecycle, so no replacement can
// start in the gap between removal and the directory sync.
func (p *Provider) releaseLifecycle(id string) error {
	if err := os.Remove(p.lifecycleFile(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("firecracker: release lifecycle authority for %s: %w", id, err)
	}
	if err := p.syncLifecycleDir(); err != nil {
		return fmt.Errorf("firecracker: sync released lifecycle authority for %s: %w", id, err)
	}

	return errors.Join(p.removeLifecycleExec(id), p.forgetRoot(id))
}

func (p *Provider) removeLifecycleExec(id string) error {
	return p.removePublishedLifecycleFile(p.lifecycleExecFile(id), p.lifecycleExecDir(), "executable", id)
}

func (p *Provider) removePublishedLifecycleFile(path, dir, kind, id string) error {
	if err := os.Remove(path); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("firecracker: remove lifecycle %s for %s: %w", kind, id, err)
		}
	}
	if err := p.syncDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("firecracker: sync removed lifecycle %s for %s: %w", kind, id, err)
	}

	return nil
}

func (p *Provider) syncLifecycleDir() error {
	if err := p.syncDir(p.lifecycleDir()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	return nil
}

// cleanupLifecycleOnly finishes an interrupted launch or teardown after the jail
// is provably absent. The caller holds lockLease for id, or lockLifecycle, so a
// replacement cannot appear between that proof and cleanup.
func (p *Provider) cleanupLifecycleOnly(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("firecracker: lifecycle cleanup of %s was canceled: %w", id, err)
	}

	record, err := lifecycleRecordOf(p.lifecycleFile(id))
	if err != nil {
		return fmt.Errorf("firecracker: read lifecycle authority for %s: %w", id, err)
	}
	if record.owner != p.owner {
		return fmt.Errorf("firecracker: %s is reserved by deployment %s, not this one",
			id, bounded(record.owner))
	}

	execName := record.execName
	if execName != "" {
		if err := p.ensureLifecycleExec(id, execName); err != nil {
			return fmt.Errorf("firecracker: preserve lifecycle executable for %s: %w", id, err)
		}
	} else {
		execName, err = lifecycleExecOf(p.lifecycleExecFile(id))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("firecracker: read lifecycle executable for %s: %w", id, err)
		}
	}
	if execName != "" {
		j := jail{base: p.cfg.ChrootBase, execName: execName, id: id}
		if err := p.removeCgroupFn(j); err != nil {
			return err
		}
	} else if err := p.removeLegacyCgroups(id); err != nil {
		return err
	}

	var (
		failures []error
		// THE TAP'S NAME STAYS CLAIMED UNTIL ITS GUEST'S RULES ARE OFF (#1344): a launch drawing it
		// meanwhile, while the disk's discard fails or is slow, would clear those rules at its
		// attach, and the guest's report with them. Its device goes first all the same (#1308).
		held string
	)

	if orphan, err := p.claimedBy(id); err != nil {
		failures = append(failures, err)
	} else if held, err = p.releaseOrphanedHolding(ctx, orphan, id, true); err != nil {
		failures = append(failures, err)
	}

	// WHAT BECAME OF ITS ROOT DISK (#1494): its jail, which named the store the disk was made in,
	// is gone, so its root record says, and a record that cannot be read, or a store not proved
	// this node's, keeps the disk and the lifecycle record for a person rather than discard by
	// name in whatever store the node has now. Only those: what this cleanup let go of above
	// was never the store's, and its rules come off once its tap and veth are gone.
	root, err := p.lifecycleRootOf(id)
	if err == nil {
		err = p.discardLifecycleRoot(ctx, id, root, failures)
	} else {
		err = rootKeptOr(failures, err)
	}

	if err != nil {
		if len(failures) == 0 && (errors.Is(err, errRootUnread) || errors.Is(err, errRootKept)) {
			p.detachEgress(ctx, id)

			err = errors.Join(err, p.releaseHeldTap(ctx, held, id))
		}

		return err
	}

	// ITS RULES COME OFF NOW, its tap and veth gone and its disk discarded, and before its
	// lifecycle record goes: whichever caller finishes a teardown an earlier one left (a later
	// Destroy, or a List's reconciliation), nothing is left to take them off after this. Then
	// its tap's name.
	p.detachEgress(ctx, id)

	if err := p.releaseHeldTap(ctx, held, id); err != nil {
		return err
	}

	return p.releaseLifecycle(id)
}

// releaseHeldTap lets go of a tap's name a lifecycle-only cleanup held until its guest's detach ran,
// whatever became of the caller's context since, within the bound a launch's unwind has: the detach
// keeps the guest's report first, and rules it could not take off are found again by the next guest
// given the name, as after any teardown.
func (p *Provider) releaseHeldTap(ctx context.Context, tap, id string) error {
	if tap == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.bootWait)
	defer cancel()

	return p.releaseResources(ctx, resources{Tap: tap}, id)
}

func (p *Provider) removeLegacyCgroups(id string) error {
	root, dirs, err := p.cgroupExecDirs()
	if err != nil {
		return err
	}

	var failures []error
	for _, execName := range dirs {
		j := jail{base: p.cfg.ChrootBase, execName: execName, id: id}
		if err := p.removeCgroupAtFn(root, j); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

// reconcileLifecycleOnly removes records left by a process that exited before it
// could create a durable jail, or after it had completely unwound one. It answers each it
// left because its microVM is not proved ended (#2574), by name.
func (p *Provider) reconcileLifecycleOnly(ctx context.Context, jails map[string]struct{}) (map[string]error, error) {
	p.sweepRootRecords()

	unproved := make(map[string]error)

	entries, err := os.ReadDir(p.lifecycleDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return unproved, nil
		}

		return nil, fmt.Errorf("firecracker: list lifecycle authority: %w", err)
	}

	for _, entry := range entries {
		id := entry.Name()
		if entry.IsDir() {
			continue
		}
		if _, ours := provider.LeaseOf(id); !ours {
			continue
		}
		if _, found := jails[id]; found {
			continue
		}

		record, err := lifecycleRecordOf(p.lifecycleFile(id))
		if err != nil {
			// A lifecycle-only record is not inventory and supplies no authority when
			// it cannot be read. Preserve it for an operator rather than letting one
			// interrupted publication hide every real jail on the host.
			continue
		}
		if record.owner != p.owner {
			continue
		}
		if record.execName == "" {
			if _, err := lifecycleExecOf(p.lifecycleExecFile(id)); err != nil &&
				!errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		// ITS VMM MAY STILL RUN WITH ITS JAIL GONE (#2574): nothing of it is cleaned up, and its record
		// stays for the List after its process ends.
		if err := p.vmmGoneWithJail(id); err != nil {
			unproved[id] = err

			continue
		}
		if err := p.cleanupLifecycleOnly(ctx, id); err != nil {
			// A ROOT RECORD THAT CANNOT BE READ, OR A STORE NOT PROVED THIS NODE'S, keeps the
			// record for a person as an unreadable one is kept above: it is no inventory, and
			// failing here would fail every List on the host for as long as it stays (#1494).
			if errors.Is(err, errRootUnread) || errors.Is(err, errRootKept) {
				p.log.Warn("kept an interrupted launch's record whose root disk could not be placed; a Destroy "+
					"of it, or a person, decides", "runner", id, "error", err)

				continue
			}

			return nil, fmt.Errorf("firecracker: reconcile interrupted lifecycle %s: %w", id, err)
		}
	}

	return unproved, nil
}

func lifecycleOwnerOf(path string) (string, error) {
	record, err := lifecycleRecordOf(path)
	if err != nil {
		return "", err
	}

	return record.owner, nil
}

type lifecycleRecord struct {
	owner    string
	execName string
}

func lifecycleRecordOf(path string) (lifecycleRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return lifecycleRecord{}, err
	}

	parts := strings.Split(string(raw), "\n")
	if (len(parts) != 2 && len(parts) != 3) || parts[len(parts)-1] != "" {
		return lifecycleRecord{}, errors.New("lifecycle authority is not one or two newline-terminated fields")
	}

	owner, err := parseOwnerRecord([]byte(parts[0] + "\n"))
	if err != nil {
		return lifecycleRecord{}, err
	}

	record := lifecycleRecord{owner: owner}
	if len(parts) == 3 {
		if err := validateLifecycleExecName(parts[1]); err != nil {
			return lifecycleRecord{}, err
		}
		record.execName = parts[1]
	}

	return record, nil
}

func lifecycleExecOf(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if len(raw) < 2 || raw[len(raw)-1] != '\n' || strings.Count(string(raw), "\n") != 1 {
		return "", errors.New("lifecycle executable is not one newline-terminated name")
	}

	execName := string(raw[:len(raw)-1])
	if err := validateLifecycleExecName(execName); err != nil {
		return "", err
	}

	return execName, nil
}

func validateLifecycleExecName(execName string) error {
	if execName == "" || execName == "." || execName == ".." ||
		filepath.Base(execName) != execName || strings.ContainsAny(execName, "\r\n") {
		return errors.New("lifecycle record has an invalid executable name")
	}

	return nil
}
