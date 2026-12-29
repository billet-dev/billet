// Package jailuid is the host's registry of the jail-uid ranges its Firecracker
// deployments run microVMs as (#1336). Two VMMs under one uid are not isolated from each
// other by the boundary the jailer relies on: either may signal or trace the other and
// read what it owns.
//
// Deployments that share a chroot base share its uid claims (the provider's claims
// directory is under the base, by design), so their ranges may intersect: no uid is
// claimed twice. Deployments with different bases claim apart, and only their ranges must
// not intersect. So each entry records its base, by path and by its device and inode, and
// a node refuses to start where a deployment on another base holds a range intersecting
// its own.
//
// A node registers its range at its start, under the registry's lock, and holds its own
// lifetime lock beside its entry while it runs. A range is a deployment's until its node
// registers another and no live uid claim of its holds a uid in it, until an operator
// forgets it once its node is proved not running and nothing on the host runs as its
// uids, or until the host reboots, which ends every microVM and empties the registry.
//
// A leaf: the standard library, deploymentid, durablefile and regularfile.
package jailuid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// Dir is the host's registry: beside the egress exclusion, under the host's lock
// directory, which billet's tmpfiles entry makes at boot and the node unit names
// writable. A FIXED PATH, never node.lock_dir or node.state_dir: two deployments with
// directories of their own must still meet here. On tmpfs, so a reboot, which ends every
// microVM, ends every registration with them.
const Dir = "/run/billet/locks/jail-uids"

// Schema is the entry format this binary writes. An entry of a later schema is read for
// what every schema keeps (its deployment, its base and its ranges), and nothing else.
const Schema = 1

// lockName is the file a registration and a forget take the registry's lock on;
// heldSuffix ends the file a running node holds its lifetime lock on.
const (
	lockName   = ".lock"
	heldSuffix = ".held"
)

// lockWait bounds waiting for the registry's lock, polled every lockPoll.
var lockWait, lockPoll = 30 * time.Second, 50 * time.Millisecond

// maxEntry bounds reading one deployment's file.
const maxEntry = 4096

// maxRanges bounds how many ranges one deployment may hold at once: its current one and
// those it held before whose uids its microVMs may still run as.
const maxRanges = 16

// maxUID is the highest uid a range may hold: the kernel's uids are 32 bits and
// 4294967295 is (uid_t)-1.
const maxUID = 1<<32 - 2

// Range is a half-open range of uids, [Min, Min+Count).
type Range struct {
	Min   int `json:"min"`
	Count int `json:"count"`
}

// End is the first uid past the range.
func (r Range) End() int { return r.Min + r.Count }

// Intersects says r and o share a uid.
func (r Range) Intersects(o Range) bool { return r.Min < o.End() && o.Min < r.End() }

// String is the range as an operator writes it.
func (r Range) String() string { return fmt.Sprintf("%d-%d", r.Min, r.End()-1) }

// check refuses a range billet never registers: empty, below the first unprivileged uid
// or past what a uid holds.
func (r Range) check() error {
	if r.Min < 1 || r.Count < 1 || r.Min > maxUID-r.Count+1 {
		return fmt.Errorf("jailuid: %d uids from %d is not a range of uids", r.Count, r.Min)
	}

	return nil
}

// Base is a chroot base, by its path and by the device and inode the path named when its
// node registered: two bases are one only by device and inode.
type Base struct {
	Path  string `json:"path"`
	Dev   uint64 `json:"dev"`
	Inode uint64 `json:"inode"`
}

// BaseOf reads the base at path, which must be a directory, recorded by the path its links
// resolve to: the provider follows a link at its base, so a base reached through one is
// the directory it names.
func BaseOf(path string) (Base, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Base{}, fmt.Errorf("jailuid: read the chroot base %s: %w", path, err)
	}

	dev, inode, err := dirIdentity(resolved)
	if err != nil {
		return Base{}, fmt.Errorf("jailuid: read the chroot base %s: %w", path, err)
	}

	return Base{Path: resolved, Dev: dev, Inode: inode}, nil
}

// dirIdentity is the device and inode of the directory path names now.
func dirIdentity(path string) (uint64, uint64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok {
		return 0, 0, fmt.Errorf("%s is not a directory", path)
	}

	return devOf(st), st.Ino, nil
}

// sameBase says an entry's base is the directory o is: its recorded path names it now. By
// the path read again, never by the identity recorded alone: a base removed and made again
// keeps its path and changes its inode, and another directory may take the old one.
// Anything that cannot be read is not the same base, which refuses where they intersect.
func sameBase(recorded, o Base) bool {
	dev, inode, err := dirIdentity(recorded.Path)

	return err == nil && dev == o.Dev && inode == o.Inode
}

// Entry is one deployment's registration.
type Entry struct {
	Schema     int     `json:"schema"`
	Deployment string  `json:"deployment"`
	Base       Base    `json:"base"`
	Ranges     []Range `json:"ranges"`
}

// check refuses an entry billet does not write.
func (e Entry) check() error {
	if e.Schema < Schema {
		return fmt.Errorf("jailuid: %s's registration is of schema %d", e.Deployment, e.Schema)
	}

	if err := deploymentid.Validate(e.Deployment); err != nil {
		return fmt.Errorf("jailuid: %w", err)
	}

	if !filepath.IsAbs(e.Base.Path) || e.Base.Inode == 0 {
		return fmt.Errorf("jailuid: %s's registration names no chroot base", e.Deployment)
	}

	if len(e.Ranges) == 0 || len(e.Ranges) > maxRanges {
		return fmt.Errorf("jailuid: %s registers %d ranges", e.Deployment, len(e.Ranges))
	}

	for _, r := range e.Ranges {
		if err := r.check(); err != nil {
			return err
		}
	}

	return nil
}

// OverlapError is a range refused for another deployment's, on another chroot base.
type OverlapError struct {
	Deployment string
	Range      Range
	Other      string
	Theirs     Range
	TheirBase  string
}

func (e *OverlapError) Error() string {
	if e.Other == e.Deployment {
		return fmt.Sprintf("jailuid: deployment %s's node registered its jail uids %s on another chroot base "+
			"(%s), where it claims them, so a microVM started here on %s could share a uid with one of "+
			"its; restart its node on the chroot base it is configured with first",
			e.Deployment, e.Theirs, e.TheirBase, e.Range)
	}

	return fmt.Sprintf("jailuid: deployment %s's jail uids %s intersect deployment %s's %s, whose microVMs "+
		"claim their uids under another chroot base (%s), so the two could hand one uid to two microVMs; "+
		"give node.firecracker.jail_uid_min a range no other deployment here holds, share its "+
		"chroot base, or, if %s no longer runs here, `billet node jail-uids forget %s` once its node "+
		"is stopped and nothing runs as its uids",
		e.Deployment, e.Range, e.Other, e.Theirs, e.TheirBase, e.Other, e.Other)
}

// ErrNotRegistered is Forget's answer for a deployment with no registration.
var ErrNotRegistered = errors.New("jailuid: no range is registered for that deployment")

// ErrRunning is Forget's refusal of a deployment whose node holds its lifetime lock.
var ErrRunning = errors.New("jailuid: a node of that deployment is running on this host")

// Registry is the registry in one directory: Dir on a host, another in a test.
type Registry struct {
	Dir string
}

// Host is the host's registry.
func Host() Registry { return Registry{Dir: Dir} }

// Read answers every registration. A registry whose directory is not there holds none;
// anything else billet cannot read whole, or that it did not write, is an error and never
// an empty registry.
func (g Registry) Read() ([]Entry, error) {
	if err := g.proveDir(); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}

		return nil, err
	}

	return g.read()
}

// Check refuses (*OverlapError) deployment's range r on base where a deployment on
// another base holds a range intersecting it, writing nothing: for what runs a
// deployment's microVMs beside its node (an image's probe or completion, and an upgrade's
// readiness probe), which must not run where the node would be refused.
func (g Registry) Check(deployment string, r Range, base Base) error {
	entries, err := g.Read()
	if err != nil {
		return err
	}

	// ITS OWN ENTRY TOO, where it is on another base: the deployment's node claims under
	// that one, and this probe would claim the same uids under its own (a base changed in
	// the configuration and the node not yet restarted on it).
	return refuseOverlap(entries, deployment, r, base, false)
}

// CheckStart answers, writing nothing, what deployment's node would be told registering r
// on base at its start (its own entry passed over, as Register passes it), and the
// registry it read: for `billet check`, which reports a node that would be refused.
func (g Registry) CheckStart(deployment string, r Range, base Base) ([]Entry, error) {
	entries, err := g.Read()
	if err != nil {
		return nil, err
	}

	return entries, refuseOverlap(entries, deployment, r, base, true)
}

// refuseOverlap is the one rule: a range on another base must not intersect r. Another
// deployment's, always; the deployment's own, unless ownSkipped, which a node's start asks
// once its base is proved to hold every jail of it (#1085).
func refuseOverlap(entries []Entry, deployment string, r Range, base Base, ownSkipped bool) error {
	for _, e := range entries {
		if (ownSkipped && e.Deployment == deployment) || sameBase(e.Base, base) {
			continue
		}

		for _, theirs := range e.Ranges {
			if theirs.Intersects(r) {
				return &OverlapError{Deployment: deployment, Range: r, Other: e.Deployment, Theirs: theirs,
					TheirBase: e.Base.Path}
			}
		}
	}

	return nil
}

// Free is the lowest jail_uid_min from from, in steps of count, whose range of count uids
// ends at or below highest and intersects no range registered on another base than base:
// what `billet init` writes for a node on base. A base that does not exist yet (Base{})
// shares nothing. False where no such range is left.
func Free(entries []Entry, base Base, count, from, highest int) (int, bool) {
	if count < 1 {
		return 0, false
	}

	for minUID := from; minUID+count-1 <= highest; minUID += count {
		if refuseOverlap(entries, "", Range{Min: minUID, Count: count}, base, false) == nil {
			return minUID, true
		}
	}

	return 0, false
}

// Register records deployment's range r on base, refusing (*OverlapError) where a
// deployment on another base holds a range intersecting it. Each range deployment
// registered before stays its own while held says a live uid claim of its may still hold
// a uid in it, or cannot tell: a node whose range changed under running microVMs still
// owns the uids they run as.
func (g Registry) Register(deployment string, r Range, base Base, held func(Range) (bool, error)) error {
	if err := deploymentid.Validate(deployment); err != nil {
		return fmt.Errorf("jailuid: %w", err)
	}

	if err := r.check(); err != nil {
		return err
	}

	if err := g.makeDir(); err != nil {
		return err
	}

	unlock, err := g.lock()
	if err != nil {
		return err
	}

	defer unlock()

	entries, err := g.read()
	if err != nil {
		return err
	}

	if err := refuseOverlap(entries, deployment, r, base, true); err != nil {
		return err
	}

	mine := Entry{Schema: Schema, Deployment: deployment, Base: base, Ranges: []Range{r}}

	for _, e := range entries {
		if e.Deployment != deployment {
			continue
		}

		for _, before := range e.Ranges {
			if before == r {
				continue
			}

			stillHeld, err := held(before)
			if err != nil || stillHeld {
				mine.Ranges = append(mine.Ranges, before)
			}
		}
	}

	if len(mine.Ranges) > maxRanges {
		return fmt.Errorf("jailuid: %s would hold %d ranges, each still held by a uid claim; "+
			"let its microVMs end before its range changes again", deployment, len(mine.Ranges))
	}

	return g.write(mine)
}

// Hold takes deployment's lifetime lock, which its node holds for as long as it runs so
// that Forget can tell a stopped deployment from one between jobs; the answer releases
// it. A lock another process holds is refused: one node of a deployment runs at a time.
func (g Registry) Hold(deployment string) (func(), error) {
	if err := deploymentid.Validate(deployment); err != nil {
		return nil, fmt.Errorf("jailuid: %w", err)
	}

	if err := g.makeDir(); err != nil {
		return nil, err
	}

	f, err := g.openLock(deployment + heldSuffix)
	if err != nil {
		return nil, err
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("jailuid: hold %s's jail uids: %w", deployment, err), f.Close())
	}

	return func() { letGo(f) }, nil
}

// Forget removes deployment's registration once its node is proved not running (its
// lifetime lock taken here) and unused says, for each of its ranges, that nothing on the
// host runs as any uid in it: an error from either, could-not-tell included, keeps it.
func (g Registry) Forget(deployment string, unused func(Range, Base) error) error {
	if err := deploymentid.Validate(deployment); err != nil {
		return fmt.Errorf("jailuid: %w", err)
	}

	if err := g.proveDir(); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotRegistered
		}

		return err
	}

	unlock, err := g.lock()
	if err != nil {
		return err
	}

	defer unlock()

	entries, err := g.read()
	if err != nil {
		return err
	}

	i := slices.IndexFunc(entries, func(e Entry) bool { return e.Deployment == deployment })
	if i < 0 {
		return ErrNotRegistered
	}

	// ITS NODE PROVED NOT RUNNING, held across the proof and the removal: a node between
	// jobs runs as none of its uids and would otherwise pass for one that has gone.
	held, err := g.openLock(deployment + heldSuffix)
	if err != nil {
		return err
	}

	defer letGo(held)

	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("%w (%s)", ErrRunning, deployment)
		}

		return fmt.Errorf("jailuid: could not tell whether a node of %s is running: %w", deployment, err)
	}

	for _, r := range entries[i].Ranges {
		if err := unused(r, entries[i].Base); err != nil {
			return fmt.Errorf("jailuid: %s's uids %s may still be in use: %w", deployment, r, err)
		}
	}

	if err := os.Remove(filepath.Join(g.Dir, deployment)); err != nil {
		return fmt.Errorf("jailuid: forget %s: %w", deployment, err)
	}

	return durablefile.Installer{}.SyncDirectory(g.Dir)
}

// makeDir makes the registry's directory where it is not, and its parent as egress makes
// it, and proves it billet's.
func (g Registry) makeDir() error {
	if err := os.MkdirAll(filepath.Dir(g.Dir), 0o750); err != nil {
		return fmt.Errorf("jailuid: make the lock directory %s: %w", filepath.Dir(g.Dir), err)
	}

	if err := os.Mkdir(g.Dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("jailuid: make the registry %s: %w", g.Dir, err)
	}

	return g.proveDir()
}

// proveDir proves the registry's directory a directory, not a link, owned by this
// process's account and writable by no other: what another account could write into
// would register ranges for it.
func (g Registry) proveDir() error {
	info, err := os.Lstat(g.Dir)
	if err != nil {
		return fmt.Errorf("jailuid: read the registry %s: %w", g.Dir, err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)

	switch {
	case !info.IsDir():
		return fmt.Errorf("jailuid: the registry %s is not a directory", g.Dir)
	case !ok:
		return fmt.Errorf("jailuid: could not tell who owns the registry %s", g.Dir)
	case int(st.Uid) != os.Geteuid():
		return fmt.Errorf("jailuid: the registry %s is uid %d's, not this process's", g.Dir, st.Uid)
	case info.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("jailuid: the registry %s is writable by another account (%v)", g.Dir, info.Mode().Perm())
	}

	return nil
}

// openLock opens a lock file in the registry, following no link.
func (g Registry) openLock(name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(g.Dir, name),
		os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("jailuid: open the registry's lock %s: %w", name, err)
	}

	return f, nil
}

// letGo gives up a lock file's lock and closes it. THE LOCK FIRST, for a close alone does not end it: a process this one
// starts holds a copy of every open descriptor from its fork to its exec, and the lock with it.
func letGo(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck // the close below lets go of what this could not.
	_ = f.Close()
}

// lock takes the registry's lock, answering its release.
func (g Registry) lock() (func(), error) {
	f, err := g.openLock(lockName)
	if err != nil {
		return nil, err
	}

	// BOUNDED, never a blocking flock: another node holds the lock for a read and a write,
	// and one that holds it past lockWait is a process stopped with it, which this start
	// cannot see past. Could-not-tell refuses.
	deadline := time.Now().Add(lockWait)

	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { letGo(f) }, nil
		}

		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(fmt.Errorf("jailuid: lock the registry: %w", err), f.Close())
		}

		if time.Now().After(deadline) {
			return nil, errors.Join(fmt.Errorf("jailuid: the registry %s stayed locked for %s", g.Dir, lockWait),
				f.Close())
		}

		time.Sleep(lockPoll)
	}
}

// read answers every entry in the registry's directory, refusing anything billet did
// not write there.
func (g Registry) read() ([]Entry, error) {
	names, err := os.ReadDir(g.Dir)
	if err != nil {
		return nil, fmt.Errorf("jailuid: list the registry %s: %w", g.Dir, err)
	}

	var entries []Entry

	for _, n := range names {
		name := n.Name()
		if name == lockName || durablefile.IsStagingName(name) {
			continue
		}

		if held, ok := strings.CutSuffix(name, heldSuffix); ok && deploymentid.Validate(held) == nil {
			continue
		}

		e, err := g.readEntry(name)
		if err != nil {
			return nil, err
		}

		entries = append(entries, e)
	}

	return entries, nil
}

// readEntry reads one deployment's file: one JSON object naming the deployment its file
// is named for, held to every field of this schema, and with no field it lacks where it is
// of this schema.
func (g Registry) readEntry(name string) (Entry, error) {
	if err := deploymentid.Validate(name); err != nil {
		return Entry{}, fmt.Errorf("jailuid: %s in the registry is not a deployment's: %w", name, err)
	}

	raw, err := regularfile.ReadFile(filepath.Join(g.Dir, name), maxEntry, regularfile.Options{NoFollow: true})
	if err != nil {
		return Entry{}, fmt.Errorf("jailuid: read %s's registration: %w", name, err)
	}

	e, err := decodeEntry(raw, false)
	if err == nil && e.Schema == Schema {
		e, err = decodeEntry(raw, true)
	}

	if err != nil {
		return Entry{}, fmt.Errorf("jailuid: %s's registration is not one billet wrote: %w", name, err)
	}

	if e.Deployment != name {
		return Entry{}, fmt.Errorf("jailuid: the registration named %s says it is %q's", name, e.Deployment)
	}

	if err := e.check(); err != nil {
		return Entry{}, err
	}

	return e, nil
}

// decodeEntry decodes one JSON object and nothing after it, refusing a field Entry lacks
// when strict.
func decodeEntry(raw []byte, strict bool) (Entry, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if strict {
		dec.DisallowUnknownFields()
	}

	var e Entry
	if err := dec.Decode(&e); err != nil {
		return Entry{}, err
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Entry{}, errors.New("it holds more than one object")
	}

	return e, nil
}

// write installs e as its deployment's file, whole or not at all.
func (g Registry) write(e Entry) error {
	if err := e.check(); err != nil {
		return err
	}

	encoded, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("jailuid: encode %s's registration: %w", e.Deployment, err)
	}

	// NEVER ONE THAT WOULD NOT READ BACK: every start and probe on the host refuses an entry
	// it cannot read, until a reboot.
	if len(encoded)+1 > maxEntry {
		return fmt.Errorf("jailuid: %s's registration would be %d bytes, past the %d a registry reads; "+
			"shorten its chroot base's path", e.Deployment, len(encoded)+1, maxEntry)
	}

	_, err = durablefile.Installer{}.Install(g.Dir, e.Deployment, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(encoded, '\n'))

		return err
	})
	if err != nil {
		return fmt.Errorf("jailuid: record %s's jail uids: %w", e.Deployment, err)
	}

	return nil
}

// Describe is the registry for an operator: one line a deployment, its ranges and its
// chroot base.
func Describe(entries []Entry) string {
	var b strings.Builder

	for _, e := range entries {
		ranges := make([]string, len(e.Ranges))
		for i, r := range e.Ranges {
			ranges[i] = r.String()
		}

		fmt.Fprintf(&b, "%s %s %s\n", e.Deployment, strings.Join(ranges, ","), e.Base.Path)
	}

	return b.String()
}
