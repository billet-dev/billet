package tart

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/regularfile"
)

// A STORE IS KNOWN BY AN ID OF ITS OWN (#1460), written once into its .billet/ and read on every start: a node
// restarted against another store (a new drive at the old path, or a storage_dir changed) would otherwise find its
// guests absent from its first inventory while they still run in the store it left, and their leases would go.
// The device a volume is mounted as changes on every reattach; the id travels with the store.
const (
	storeIDFile     = "store-id"
	storeIDLimit    = 64
	storeRecordFile = "tart-store.json"
	storeRecordMax  = 4096

	storeRecordSchema = 1
	accountLockWindow = 30 * time.Second
	accountPeekWindow = 2 * time.Second
)

// The proofs a store's record names: the node's first start, the old store read by its id and holding no guest,
// or the host's whole process table showing no guest of billet's running.
const (
	StoreProofFirstStart = "first-start"
	StoreProofOldStoreID = "old-store-id"
	StoreProofNoGuest    = "no-guest-running"
)

// errStoreMoved is a node asked to start against a store other than the one it last used.
var errStoreMoved = errors.New("tart: the store is not the one this node last used")

var storeIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// StoreRecord is a node's record of the tart store it last used, under its state directory.
type StoreRecord struct {
	Schema int       `json:"schema"`
	Store  string    `json:"store"`
	ID     string    `json:"id"`
	Proof  string    `json:"proof"`
	At     time.Time `json:"at"`
}

func (r StoreRecord) check() error {
	switch {
	case r.Schema != storeRecordSchema:
		return fmt.Errorf("schema %d, not %d", r.Schema, storeRecordSchema)
	case !filepath.IsAbs(r.Store) || filepath.Clean(r.Store) != r.Store:
		return errors.New("its store is not an absolute, clean path")
	case !storeIDPattern.MatchString(r.ID):
		return errors.New("its id is not one billet writes")
	case !slices.Contains([]string{StoreProofFirstStart, StoreProofOldStoreID, StoreProofNoGuest}, r.Proof):
		return errors.New("its proof is not one billet records")
	case r.At.IsZero() || r.At.Location() != time.UTC:
		return errors.New("its time is not one billet writes")
	}

	return nil
}

// encode is a record's one encoding, which the reader holds a record to byte for byte.
func (r StoreRecord) encode() ([]byte, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}

	raw = append(raw, '\n')
	if len(raw) > storeRecordMax {
		return nil, fmt.Errorf("its encoding is %d bytes, past the %d a reader takes", len(raw), storeRecordMax)
	}

	return raw, nil
}

// readStoreID reads a store's id: absent, present, or an error, never absent for a file that could not be read.
func readStoreID(home string) (string, bool, error) {
	path := filepath.Join(home, storeStateDir, storeIDFile)

	raw, err := regularfile.ReadFile(path, storeIDLimit, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("read the store's id %s: %w", path, err)
	}

	id, ok := strings.CutSuffix(string(raw), "\n")
	if !ok || !storeIDPattern.MatchString(id) {
		return "", false, fmt.Errorf("%s holds no store id billet wrote", path)
	}

	return id, true, nil
}

// makeStoreID gives a store its id once: written by a link that fails where one is already there, so two
// deployments starting on one fresh store keep the one that landed first, and the directory synced before an id
// that is already there is relied on, since one published by another can be there before its directory is.
func makeStoreID(home string) (string, error) {
	dir := filepath.Join(home, storeStateDir)
	installer := durablefile.Installer{}

	if id, ok, err := readStoreID(home); err != nil {
		return "", err
	} else if ok {
		return id, installer.SyncDirectory(dir)
	}

	if err := installer.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("make the store's %s: %w", storeStateDir, err)
	}

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("make the store's id: %w", err)
	}

	_, err := installer.InstallNew(dir, storeIDFile, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, hex.EncodeToString(raw)+"\n")

		return err
	})
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("write the store's id: %w", err)
	}

	id, ok, err := readStoreID(home)
	if err == nil && !ok {
		err = errors.New("the store's id is not there after it was written")
	}

	if err != nil {
		return "", err
	}

	return id, installer.SyncDirectory(dir)
}

// readStoreRecord reads a node's record of its store: absent, present, or an error. A record is only its one
// encoding: anything after it, a field twice or out of order, or any field the writer does not write, is refused.
func readStoreRecord(stateDir string) (StoreRecord, bool, error) {
	path := filepath.Join(stateDir, storeRecordFile)

	raw, err := regularfile.ReadFile(path, storeRecordMax, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return StoreRecord{}, false, nil
	}

	if err != nil {
		return StoreRecord{}, false, fmt.Errorf("read the node's record of its tart store %s: %w", path, err)
	}

	var rec StoreRecord

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&rec); err != nil {
		return StoreRecord{}, false, fmt.Errorf("%s is not a record of a tart store: %w", path, err)
	}

	if err := rec.check(); err != nil {
		return StoreRecord{}, false, fmt.Errorf("%s is not a record billet wrote: %w", path, err)
	}

	if canonical, err := rec.encode(); err != nil || !bytes.Equal(canonical, raw) {
		return StoreRecord{}, false, fmt.Errorf("%s is not a record billet wrote: it is not its one encoding", path)
	}

	return rec, true, nil
}

func writeStoreRecord(stateDir string, rec StoreRecord, first bool) error {
	if err := rec.check(); err != nil {
		return fmt.Errorf("record the tart store: %w", err)
	}

	raw, err := rec.encode()
	if err != nil {
		return fmt.Errorf("record the tart store: %w", err)
	}

	installer := durablefile.Installer{}
	install := installer.Install

	if first {
		install = installer.InstallNew
	}

	_, err = install(stateDir, storeRecordFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})
	if err != nil {
		return fmt.Errorf("record the tart store: %w", err)
	}

	return nil
}

// RecordStore holds a node's own provider to the store the node last used, or records this one on its first
// start (#1460), and holds the account's store for the process's life. The node calls it once it holds its state
// directory, before the provider is used.
func (p *Provider) RecordStore(ctx context.Context) error {
	return p.bind(ctx, true)
}

// bindForUse holds a provider that verifies or unpromotes to the store its node last used, recording nothing, and
// holds the account's store; a provider given no account lock (a test's) is not bound.
func (p *Provider) bindForUse(ctx context.Context) error {
	if p.accountLock == "" {
		return nil
	}

	return p.bind(ctx, false)
}

// bind is RecordStore and bindForUse: once, under the account's guard, so no two of the account's processes decide
// about its store at once. The store's identity is pinned whether or not it is configured, so a store that is
// another by the time it is used answers could-not-tell; only a configured one is judged as a volume of its own.
func (p *Provider) bind(ctx context.Context, record bool) error {
	p.bindMu.Lock()
	defer p.bindMu.Unlock()

	if p.bound {
		return nil
	}

	if p.stateDir == "" || p.accountLock == "" {
		return errors.New("tart: a store is held to its node's record under its state directory and the " +
			"account's lock, and one of them was not given")
	}

	if err := p.captureStore(); err != nil {
		return err
	}

	guard, err := p.accountGuard()
	if err != nil {
		return err
	}

	defer func() { _ = guard.Close() }()

	// PROVED AGAIN AFTER THE GUARD'S WAIT, and judged, before anything is made in it: a drive gone meanwhile leaves
	// its mount point, where an id would otherwise be written on the internal disk, and an unconfigured store whose
	// vms/ is a link is refused here.
	if err := p.checkStore(); err != nil {
		return err
	}

	id, err := makeStoreID(p.home)
	if err != nil {
		return err
	}

	// THE ACCOUNT'S STORE HELD BEFORE ANY RECORD IS MADE: a start refused for another store the account runs
	// records nothing.
	if err := p.holdAccountStore(id); err != nil {
		return err
	}

	p.recordsStore = record

	if err := p.bindStore(ctx, id); err != nil {
		_ = p.accountHeld.Close()
		p.accountHeld = nil

		return err
	}

	p.bound = true

	return nil
}

// captureStore reads the store's identity where the provider was built without it, an unconfigured store's, which
// tart may not have made yet (it makes ~/.tart only once it first runs): a configured one was proved when the
// provider was built. What it reads is judged by the next checkStore.
func (p *Provider) captureStore() error {
	if p.volume != nil {
		return nil
	}

	if p.cfg.StorageDir == "" {
		if err := os.MkdirAll(p.home, 0o700); err != nil {
			return fmt.Errorf("tart: make the store %s: %w", p.home, err)
		}
	}

	v, err := p.readVolume(p.home)
	if err != nil {
		return fmt.Errorf("%w: %s could not be read: %w", errStoreVolume, p.home, err)
	}

	p.volume = &v

	return nil
}

// HoldStore holds a provider that runs beside its node, an upgrade's probe, to the store the node recorded and the
// account's store, recording nothing (#1460).
func (p *Provider) HoldStore(ctx context.Context) error {
	return p.bind(ctx, false)
}

// HasStoreRecord says whether a node has recorded its store, for an accept that defers a first record to the
// node's own start.
func HasStoreRecord(stateDir string) (bool, error) {
	_, recorded, err := readStoreRecord(stateDir)

	return recorded, err
}

// acceptCommand is how an operator moves a node to another store, as every refusal names it.
const acceptCommand = "`billet node tart-store accept`"

// bindStore holds a provider to the store its node last used, under the account's guard (#1460): a store of
// another path, or without the recorded id, is refused; a verification records nothing, and only a node's own start
// records its first store, once no guest of billet's runs from any store but this one and the account's default
// store holds none.
func (p *Provider) bindStore(ctx context.Context, id string) error {
	rec, recorded, err := readStoreRecord(p.stateDir)
	if err != nil {
		return err
	}

	if recorded {
		switch {
		case rec.Store != p.home:
			return fmt.Errorf("%w: it last used %s and is configured for %s; once nothing of billet's runs from "+
				"%s, run %s", errStoreMoved, rec.Store, p.home, rec.Store, acceptCommand)
		case id != rec.ID:
			return fmt.Errorf("%w: %s is not the store it last used there (its id is not the one recorded), as a "+
				"drive put in place of another would be; reattach the drive the node used, or once nothing of "+
				"billet's runs from it, run %s", errStoreMoved, p.home, acceptCommand)
		}

		// EVERY START OF A NODE, not only its first: a record is no proof that the node's guests are its store's,
		// since a state directory the node used before can be named again while a guest it launched from another
		// store since runs on.
		if p.recordsStore {
			return p.proveRunningHere(ctx, false)
		}

		return nil
	}

	if !p.recordsStore {
		return nil
	}

	// A FIRST RECORD IS NO PERMISSION TO FORGET A GUEST: the store the node used before cannot be known (a state
	// directory new, or a record from before this one), so no guest of billet's may run from any other, and the
	// account's default store may hold none.
	if err := p.proveNoGuestElsewhere(ctx); err != nil {
		return err
	}

	// THE STORE STILL THE ONE PROVED, with the id carried through, immediately before its record is made.
	if err := p.checkStore(); err != nil {
		return err
	}

	if now, has, err := readStoreID(p.home); err != nil || !has || now != id {
		return fmt.Errorf("%w: %s's id is not the one bound", errStoreVolume, p.home)
	}

	err = writeStoreRecord(p.stateDir, StoreRecord{Schema: storeRecordSchema, Store: p.home, ID: id,
		Proof: StoreProofFirstStart, At: p.now().UTC()}, true)
	if errors.Is(err, fs.ErrExist) {
		// ANOTHER RECORDED FIRST: held to it as to any record.
		return p.bindStore(ctx, id)
	}

	return err
}

// proveNoGuestElsewhere proves, for a node with no record of its store, that every guest of billet's the host runs
// is one of this store's, and that the account's default store, where it is another, holds none.
func (p *Provider) proveNoGuestElsewhere(ctx context.Context) error {
	if err := p.proveRunningHere(ctx, true); err != nil {
		return err
	}

	if p.defaultStore == "" || p.defaultStore == p.home {
		return nil
	}

	// THE DEFAULT STORE'S INVENTORY JUDGED ITS OWN BEFORE ITS LISTING IS BELIEVED: a vms/ linked to a drive that is
	// not there reads as empty. A default store that is not there holds nothing.
	_, err := os.Lstat(p.defaultStore)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	unknown := fmt.Errorf("%w: whether %s holds a guest of billet's cannot be told, since its vms/ is not a "+
		"directory of its own or changed while it was read; once nothing of billet's runs from it, run %s",
		errStoreMoved, p.defaultStore, acceptCommand)

	if err != nil {
		return fmt.Errorf("%w: whether %s holds a guest of billet's could not be read: %w", errStoreMoved,
			p.defaultStore, err)
	}

	before, judged := p.ownInventory(p.defaultStore)
	if !judged {
		return unknown
	}

	left, err := storeGuests(p.defaultStore)
	if err != nil {
		return fmt.Errorf("%w: whether %s holds a guest of billet's could not be read: %w", errStoreMoved,
			p.defaultStore, err)
	}

	// ITS SECOND READING THE SAME: a volume gone between the two answers no listing at all.
	if after, judgedAfter := p.ownInventory(p.defaultStore); !judgedAfter || !sameInventory(before, after) {
		return unknown
	}

	if len(left) > 0 {
		return fmt.Errorf("%w: this node has no record of its store, is configured for %s, and %s holds billet's "+
			"%s; once nothing of billet's runs from %s, run %s", errStoreMoved, p.home, p.defaultStore,
			strings.Join(left, ", "), p.defaultStore, acceptCommand)
	}

	return nil
}

// proveRunningHere proves every guest of billet's the host runs is one this store holds, from the host's whole
// process table: a name running twice is in two stores at once and refuses, and so, for a first record, does any
// probe, since a probe's name is the same in every store of a deployment and a record is what tells the stores
// apart; with a record, a probe is matched to this store's like a lease.
func (p *Provider) proveRunningHere(ctx context.Context, first bool) error {
	running, err := p.billetGuestsRunning(ctx)
	if err != nil {
		return fmt.Errorf("%w: the host's processes could not be read whole to prove no guest of billet's runs "+
			"from another store than %s: %w", errStoreMoved, p.home, err)
	}

	here, err := storeGuests(p.home)
	if err != nil {
		return fmt.Errorf("%w: read the guests of %s: %w", errStoreMoved, p.home, err)
	}

	// A RENAMED VM'S PROCESS STILL HAS THE NAME IT WAS STARTED UNDER.
	renamed, err := leasesHeld(p.home)
	if err != nil {
		return fmt.Errorf("%w: read the leases of %s: %w", errStoreMoved, p.home, err)
	}

	here = append(here, renamed...)

	var elsewhere []string

	for i, g := range running {
		name := g.name

		switch {
		case !g.known:
			elsewhere = append(elsewhere, name)
		case first && strings.HasPrefix(name, probePrefix):
			elsewhere = append(elsewhere, name+" (a probe, whose store cannot be told)")
		case i > 0 && running[i-1].name == name:
			elsewhere = append(elsewhere, name+" (running twice)")
		case !slices.Contains(here, name):
			elsewhere = append(elsewhere, name)
		case strings.HasPrefix(name, probePrefix) && !p.holdsCustody(ctx, g):
			// A PROBE'S NAME IS THE SAME IN EVERY STORE OF A DEPLOYMENT, so one this store also holds is this
			// store's only when its process holds this store's custody file for it.
			elsewhere = append(elsewhere, name+" (a probe not proved this store's)")
		}
	}

	if len(elsewhere) > 0 {
		return fmt.Errorf("%w: the host runs billet's %s, which %s does not hold; once they are stopped, run %s",
			errStoreMoved, strings.Join(elsewhere, ", "), p.home, acceptCommand)
	}

	return nil
}

// holdsCustody is whether a running probe's process holds this store's custody file for it, as lsof says; a
// listing that cannot be read is no proof.
func (p *Provider) holdsCustody(ctx context.Context, g runningGuest) bool {
	holders, err := p.openers(ctx, p.custodyPath(g.name))

	return err == nil && slices.Contains(holders, g.pid)
}

// storeGuests names the VMs of a store's vms/ that are a guest of billet's: a lease's or a probe's. A store with
// no vms/ holds none; one that cannot be read is an error.
func storeGuests(home string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(home, "vms"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var guests []string

	for _, e := range entries {
		if isBilletGuest(e.Name()) {
			guests = append(guests, e.Name())
		}
	}

	return guests, nil
}

// isBilletGuest is whether a VM's name is a lease's or a probe's, the two that run.
func isBilletGuest(name string) bool {
	// A STAGING CLONE IS NEVER LAUNCHED (Launch refuses the name, and List leaves it out), so it is no guest.
	if strings.HasSuffix(name, stagingSuffix) {
		return false
	}

	_, lease := provider.LeaseOf(name)

	return lease || strings.HasPrefix(name, probePrefix)
}

// billetGuestsRunning is the census a store's binding is decided by: every tart guest the host runs whose name is a
// guest of billet's, or that cannot be named, from the host's whole process table. The table is whole only when
// every row is a pid and a command and pid 1 is among them, since a ps that printed part of it, or nothing, says
// nothing of what it left out; a guest whose name cannot be read is named as such and counts.
func (p *Provider) billetGuestsRunning(ctx context.Context) ([]runningGuest, error) {
	rows, err := p.processTable(ctx, true)
	if err != nil {
		return nil, err
	}

	var running []runningGuest

	for _, row := range rows {
		pid, command := row.pid, row.command

		// A COMMAND PS COULD NOT READ is shown as its executable's name in parentheses, so it is asked of its
		// executable like one that names tart.
		opaque := opaqueCommand(command)
		if tartWords(command) == 0 && !opaque {
			continue
		}

		exe, err := p.processPath(pid)
		if errors.Is(err, syscall.ESRCH) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("read the executable of pid %d: %w", pid, err)
		}

		if filepath.Base(exe) != "tart" {
			continue
		}

		name, guest, known := guestNameOf(command)

		switch {
		case opaque || !known:
			running = append(running, runningGuest{
				name: fmt.Sprintf("a tart process whose command cannot be read (pid %d)", pid), pid: pid})
		case guest && isBilletGuest(name):
			running = append(running, runningGuest{name: name, pid: pid, known: true})
		}
	}

	slices.SortFunc(running, func(a, b runningGuest) int { return strings.Compare(a.name, b.name) })

	return running, nil
}

// runningGuest is a guest the census found: its name, or what it is where its name cannot be read, and its pid.
type runningGuest struct {
	name  string
	pid   int
	known bool
}

// guestNames names the guests the census found.
func guestNames(running []runningGuest) []string {
	names := make([]string, 0, len(running))
	for _, g := range running {
		names = append(names, g.name)
	}

	return names
}

// psRow is one row of the host's process table.
type psRow struct {
	pid     int
	command string
}

// processTable reads the host's process table, held to its whole: a word on ps's error stream, a last row with no
// end, or a row that is not a pid and a command refuses, since a table missing a row may be missing what matters;
// and where whole is asked, a table with no row for pid 1 is not the host's. The one reader the store's census and
// slot admission both read (#1460).
func (p *Provider) processTable(ctx context.Context, whole bool) ([]psRow, error) {
	// #nosec G204 -- the binary is fixed and the arguments are literals.
	cmd := exec.CommandContext(ctx, p.ps, "-axww", "-o", "pid=,command=")
	cmd.WaitDelay = commandWaitDelay

	var stdout, stderr strings.Builder

	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w: %s", p.ps, err, strings.TrimSpace(stderr.String()))
	}

	if stderr.Len() > 0 {
		return nil, fmt.Errorf("%s said something on its error stream, so its table may not be whole", p.ps)
	}

	if out := stdout.String(); out != "" && !strings.HasSuffix(out, "\n") {
		return nil, fmt.Errorf("%s answered a last row with no end, so its table may not be whole", p.ps)
	}

	var (
		rows []psRow
		init bool
	)

	for line := range strings.Lines(stdout.String()) {
		field, command, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			return nil, fmt.Errorf("%s answered a row that is not a pid and a command", p.ps)
		}

		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("%s answered %q, which is not a pid", p.ps, field)
		}

		init = init || pid == 1
		rows = append(rows, psRow{pid: pid, command: strings.TrimSpace(command)})
	}

	// A TABLE OF NOTHING IS NO HOST'S: something runs ps, and a table without it says nothing of what else runs.
	if len(rows) == 0 {
		return nil, fmt.Errorf("%s answered no rows, so its table is not the host's", p.ps)
	}

	if whole && !init {
		return nil, fmt.Errorf("%s answered no row for pid 1, so its table is not the host's whole", p.ps)
	}

	return rows, nil
}

// opaqueCommand is a command ps could not read, shown as its executable's name in parentheses.
func opaqueCommand(command string) bool {
	return strings.HasPrefix(command, "(") && strings.HasSuffix(command, ")")
}

// tartWords counts the words of a command that name tart's executable.
func tartWords(command string) int {
	n := 0

	for _, f := range strings.Fields(command) {
		if filepath.Base(f) == "tart" {
			n++
		}
	}

	return n
}

// guestNameOf reads a tart process's command for a decision: exactly one word names tart's executable, and the
// word after it is its verb; a guest is `run` or `create`, whose name is the next word where that is there and is
// not a flag. Any other verb is no guest, and anything else (tart named twice, as an executable path with spaces in
// it can make it, no verb, or a guest with no name) cannot be read.
func guestNameOf(command string) (string, bool, bool) {
	fields := strings.Fields(command)

	at := -1

	for i, f := range fields {
		if filepath.Base(f) == "tart" {
			if at >= 0 {
				return "", false, false
			}

			at = i
		}
	}

	if at < 0 || at+1 >= len(fields) {
		return "", false, false
	}

	if verb := fields[at+1]; verb != "run" && verb != "create" {
		return "", false, !strings.HasPrefix(verb, "-")
	}

	if at+2 >= len(fields) || strings.HasPrefix(fields[at+2], "-") {
		return "", true, false
	}

	return fields[at+2], true, true
}

// openAccountFile opens one of the account's lock files, held to being a regular file of this account's with one
// link, since one is truncated and written: a hard link to another file would be that file.
func openAccountFile(path string) (*os.File, error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}

	return admitAccountFile(f, path)
}

// peekAccountFile opens one of the account's lock files to look at it, never making it and never waiting on what is
// not a regular file: absent is fs.ErrNotExist.
func peekAccountFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}

	return admitAccountFile(f, path)
}

// admitAccountFile holds an opened account file to being a regular file of this account's with one link, closing it
// otherwise.
func admitAccountFile(f *os.File, path string) (*os.File, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()

		return nil, err
	}

	// WRITABLE BY ITS OWNER TOO, since a binding opens it to write: one it could not is refused at the look as it
	// would be at the start.
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG || int(st.Uid) != os.Getuid() || st.Nlink != 1 ||
		st.Mode&0o200 == 0 {
		_ = f.Close()

		return nil, fmt.Errorf("%s is not a lock file of this account's alone (a regular file it owns and can "+
			"write, with one link)", path)
	}

	return f, nil
}

// accountGuard takes the account's guard, which every decision about the account's store is made under.
func (p *Provider) accountGuard() (*os.File, error) {
	guard, err := openAccountFile(p.accountLock + ".guard")
	if err != nil {
		return nil, fmt.Errorf("tart: open the account's store guard %s: %w", p.accountLock, err)
	}

	if err := flockWithin(guard, syscall.LOCK_EX, accountLockWindow); err != nil {
		_ = guard.Close()

		return nil, fmt.Errorf("tart: take the account's store guard %s: %w", p.accountLock, err)
	}

	return guard, nil
}

// holdAccountStore holds, for this process's life, the account's one tart store (#1460): every deployment under
// one account admits its macOS guests through slots in its store, so two stores would each admit up to the limit.
// A shared flock on a file outside any store, naming the store's id and path, is held by every node and
// verification; one whose store is another is refused while any holder runs. The caller holds the guard, so no two
// processes decide at once and the file names the store every holder holds.
func (p *Provider) holdAccountStore(id string) error {
	f, err := openAccountFile(p.accountLock)
	if err != nil {
		return fmt.Errorf("tart: open the account's store lock %s: %w", p.accountLock, err)
	}

	mine := id + " " + p.home

	free, err := tryFlock(f, syscall.LOCK_EX)
	if err != nil {
		_ = f.Close()

		return fmt.Errorf("tart: lock the account's store %s: %w", p.accountLock, err)
	}

	if free {
		if err := nameAccountStore(f, mine+"\n"); err != nil {
			_ = f.Close()

			return fmt.Errorf("tart: name this account's store in %s: %w", p.accountLock, err)
		}

		p.accountHeld = f

		return nil
	}

	raw, err := regularfile.ReadAllLimited(f, p.accountLock, storeRecordMax)
	if err != nil {
		_ = f.Close()

		return fmt.Errorf("tart: read the account's store %s: %w", p.accountLock, err)
	}

	if held := strings.TrimSuffix(string(raw), "\n"); held != mine {
		_ = f.Close()

		_, home, _ := strings.Cut(held, " ")

		return fmt.Errorf("tart: another billet of this account runs tart's store %s, and this one's is %s; one "+
			"account runs one tart store, since each admits its macOS guests through its own slots, so stop that "+
			"one or configure this one's node.tart.storage_dir as its", home, p.home)
	}

	if err := flockWithin(f, syscall.LOCK_SH, accountLockWindow); err != nil {
		_ = f.Close()

		return fmt.Errorf("tart: share the account's store %s: %w", p.accountLock, err)
	}

	p.accountHeld = f

	return nil
}

// nameAccountStore writes the account's store into its lock, held exclusively, and shares it.
func nameAccountStore(f *os.File, line string) error {
	if err := f.Truncate(0); err != nil {
		return err
	}

	if _, err := f.WriteAt([]byte(line), 0); err != nil {
		return err
	}

	if err := f.Sync(); err != nil {
		return err
	}

	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH)
}

// AccountHome is the account's home as its uid names it, never the environment's HOME, which two processes of one
// account may each set differently (measured, a CGO_ENABLED=0 build on darwin, 2026-12-18).
func AccountHome() (string, error) {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil {
		return "", fmt.Errorf("tart: look up this account's home by its uid: %w", err)
	}

	if !filepath.IsAbs(u.HomeDir) {
		return "", fmt.Errorf("tart: this account's home %q is not an absolute path", u.HomeDir)
	}

	return u.HomeDir, nil
}

// AccountStoreLock is where the account's one tart store is named, under its home: outside any store.
func AccountStoreLock(home string) string {
	return filepath.Join(home, ".billet", "tart-store.lock")
}

// AccountDefaultStore is the store tart uses for the account where none is configured or named.
func AccountDefaultStore(home string) string {
	return filepath.Join(home, ".tart")
}

// StoreRecordProblem says what a node's start would refuse of its store, read and changing nothing, for
// `billet check`: empty when the store is the one recorded, or, with none recorded yet, when its first record's
// proof would hold as things are now.
func (p *Provider) StoreRecordProblem(ctx context.Context, stateDir string) (string, error) {
	// EVERY OBSERVATION UNDER THE ACCOUNT'S GUARD, so the record, the store's id and the account's lock it reads are
	// of one moment, between decisions, never across an accept or a binding.
	release, problem := p.holdCheckGuard()
	if problem != "" {
		return problem, nil
	}

	defer release()

	rec, recorded, err := readStoreRecord(stateDir)
	if err != nil {
		return "", err
	}

	if !recorded {
		if problem := p.storeProblem(); problem != "" {
			return problem, nil
		}

		if problem := p.accountProblem(); problem != "" {
			return problem, nil
		}

		return firstStartProblem(p.proveNoGuestElsewhere(ctx)), nil
	}

	id, has, err := readStoreID(p.home)
	if err != nil {
		return "", err
	}

	switch {
	case rec.Store != p.home:
		return fmt.Sprintf("the node last used the tart store %s and is configured for %s; its start is refused "+
			"until %s", rec.Store, p.home, acceptCommand), nil
	case !has || id != rec.ID:
		return fmt.Sprintf("%s is not the tart store the node last used there (its id is not the one recorded); "+
			"its start is refused until the drive it used is back, or %s", p.home, acceptCommand), nil
	}

	// THE STORE RECORDED IS STILL ASKED OF ITSELF, and what runs of it, as every start asks.
	if problem := p.storeProblem(); problem != "" {
		return problem, nil
	}

	if problem := p.accountProblem(); problem != "" {
		return problem, nil
	}

	return startProblem(p.proveRunningHere(ctx, false)), nil
}

// accountProblem says, taking nothing, whether the account's store lock would refuse this store: a lock some billet
// of the account holds naming another store. A lock not there, or that nothing holds, refuses nothing; one that
// cannot be read is said so.
func (p *Provider) accountProblem() string {
	if p.accountLock == "" {
		return ""
	}

	// THE CALLER HOLDS THE GUARD, where there is one (holdCheckGuard): with none there is no holder, since a binding
	// makes the guard before the lock, but a lock there is still looked at, since a start would refuse one that is
	// not the account's own file.
	f, err := peekAccountFile(p.accountLock)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}

	if err != nil {
		return fmt.Sprintf("the account's tart store lock %s could not be read: %v", p.accountLock, err)
	}

	defer func() { _ = f.Close() }()

	// THE STORE'S ID READ UNDER THE GUARD, as a binding reads it: one made meanwhile by another billet on this store
	// is this store's. None made yet matches no store another billet holds.
	id, _, err := readStoreID(p.home)
	if err != nil {
		return fmt.Sprintf("whether the account's tart store would refuse %s could not be told: %v", p.home, err)
	}

	free, err := tryFlock(f, syscall.LOCK_EX)
	if err != nil {
		return fmt.Sprintf("the account's tart store lock %s could not be asked: %v", p.accountLock, err)
	}

	// NOTHING HOLDS IT: the lock taken to ask is let go when the descriptor closes, deferred above.
	if free {
		return ""
	}

	raw, err := regularfile.ReadAllLimited(f, p.accountLock, storeRecordMax)
	if err != nil {
		return fmt.Sprintf("the account's tart store lock %s could not be read: %v", p.accountLock, err)
	}

	if held := strings.TrimSuffix(string(raw), "\n"); held != id+" "+p.home {
		_, home, _ := strings.Cut(held, " ")

		return fmt.Sprintf("another billet of this account runs tart's store %s, so the node's start on %s would "+
			"be refused; one account runs one tart store", home, p.home)
	}

	return ""
}

// holdCheckGuard takes the account's guard for a check, never making it: its release, or what could not be told. No
// guard is no decision ever made, and nothing to wait for. The guard is waited for a moment, not tried once, since a
// child forked meanwhile holds a descriptor's lock until it execs.
func (p *Provider) holdCheckGuard() (func(), string) {
	if p.accountLock == "" {
		return func() {}, ""
	}

	guard, err := peekAccountFile(p.accountLock + ".guard")
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, ""
	}

	if err != nil {
		return nil, fmt.Sprintf("the account's tart store guard could not be read: %v", err)
	}

	if err := flockWithin(guard, syscall.LOCK_EX, accountPeekWindow); err != nil {
		_ = guard.Close()

		return nil, fmt.Sprintf("whether the account's tart store would refuse %s could not be told: another "+
			"billet of the account is deciding about it now", p.home)
	}

	return func() { _ = guard.Close() }, ""
}

// startProblem says a recorded start's refusal as the check reports it: a refusal is a problem the check says,
// never a failure of the check.
func startProblem(refusal error) string {
	if refusal == nil {
		return ""
	}

	return "its start would be refused: " + refusal.Error()
}

// storeProblem says, reading only, what a node's start would refuse of the store itself before any record is asked:
// one that is there but is not judged a store of its own, or whose id is not one billet wrote. One not there yet
// is a store tart would make.
func (p *Provider) storeProblem() string {
	v, err := p.readVolume(p.home)

	switch {
	case errors.Is(err, fs.ErrNotExist) && p.cfg.StorageDir == "":
		return ""
	case err != nil:
		return fmt.Sprintf("%s could not be read: %v", p.home, err)
	}

	judge := judgeStoreStructure
	if p.cfg.StorageDir != "" {
		judge = judgeStoreVolume
	}

	if err := judge(p.home, v); err != nil {
		return err.Error()
	}

	if _, _, err := readStoreID(p.home); err != nil {
		return err.Error()
	}

	return ""
}

// firstStartProblem says a first start's refusal as the check reports it: a refusal is a problem the check says,
// never a failure of the check.
func firstStartProblem(refusal error) string {
	if refusal == nil {
		return ""
	}

	return "the node has no record of its tart store yet, and its first start would be refused: " + refusal.Error()
}

// AcceptedStore is what `billet node tart-store accept` did: the store now recorded, the one it replaced and the
// proof that nothing of billet's runs from that one.
type AcceptedStore struct {
	Record  StoreRecord
	Old     string
	Nothing bool
}

// AcceptStore records cfg's store as the node's, once nothing of billet's is proved to run from the store it last
// used (#1460), and names the proof: that store read by its recorded id, before and after its guests are listed,
// and holding none, or, where it cannot be read so, the host's whole process table showing no guest of billet's
// running. A store already the one recorded is accepted as it is. It holds the account's store lock exclusively
// throughout, so no node or verification of the account runs while it decides; the caller holds the node's state
// directory, so no node of this one starts meanwhile.
func AcceptStore(ctx context.Context, owner string, cfg config.TartConfig, stateDir string,
	opts ...Option,
) (AcceptedStore, error) {
	p, err := New(owner, append([]Option{WithConfig(cfg), WithStateDir(stateDir)}, opts...)...)
	if err != nil {
		return AcceptedStore{}, err
	}

	if p.accountLock == "" {
		return AcceptedStore{}, errors.New("tart: an accept is made under the account's store lock, and none " +
			"was given")
	}

	// THE STORE ACCEPTED IS JUDGED AS A START WOULD JUDGE IT, so no store is recorded that the start refuses.
	if err := p.captureStore(); err != nil {
		return AcceptedStore{}, err
	}

	guard, err := p.accountGuard()
	if err != nil {
		return AcceptedStore{}, err
	}

	defer func() { _ = guard.Close() }()

	held, err := openAccountFile(p.accountLock)
	if err != nil {
		return AcceptedStore{}, fmt.Errorf("tart: open the account's store lock %s: %w", p.accountLock, err)
	}

	defer func() { _ = held.Close() }()

	if free, err := tryFlock(held, syscall.LOCK_EX); err != nil {
		return AcceptedStore{}, fmt.Errorf("tart: lock the account's store %s: %w", p.accountLock, err)
	} else if !free {
		return AcceptedStore{}, errors.New("tart: a billet of this account (a node or a verification) is running " +
			"on its tart store; stop it before a node's store is moved")
	}

	rec, recorded, err := readStoreRecord(stateDir)
	if err != nil {
		return AcceptedStore{}, err
	}

	old := StoreRecord{Store: p.defaultStore}
	if recorded {
		old = rec
	}

	if recorded && rec.Store == p.home {
		if id, has, err := readStoreID(p.home); err != nil {
			return AcceptedStore{}, err
		} else if has && id == rec.ID {
			// THE STORE JUDGED AS A START WOULD JUDGE IT, even where nothing is to be accepted.
			if err := p.checkStore(); err != nil {
				return AcceptedStore{}, err
			}

			// RELIED ON ONLY ONCE DURABLE: an accept that failed after publishing it, retried, finds it here.
			if err := (durablefile.Installer{}).SyncDirectory(stateDir); err != nil {
				return AcceptedStore{}, err
			}

			return AcceptedStore{Record: rec, Old: rec.Store, Nothing: true}, nil
		}
	}

	proof, err := p.proveStoreLeft(ctx, old)
	if err != nil {
		return AcceptedStore{}, err
	}

	if err := p.checkStore(); err != nil {
		return AcceptedStore{}, err
	}

	id, err := makeStoreID(p.home)
	if err != nil {
		return AcceptedStore{}, err
	}

	// STILL THE STORE PROVED, its id the one made, immediately before it is recorded.
	if err := p.checkStore(); err != nil {
		return AcceptedStore{}, err
	}

	if now, has, err := readStoreID(p.home); err != nil || !has || now != id {
		return AcceptedStore{}, fmt.Errorf("%w: %s's id is not the one made", errStoreVolume, p.home)
	}

	next := StoreRecord{Schema: storeRecordSchema, Store: p.home, ID: id, Proof: proof, At: p.now().UTC()}
	if err := writeStoreRecord(stateDir, next, false); err != nil {
		return AcceptedStore{}, err
	}

	return AcceptedStore{Record: next, Old: old.Store}, nil
}

// ownInventory reads a store's identity and whether its own directories are its own, as a bound store's are
// judged; not judged is a store whose listing cannot be vouched for.
func (p *Provider) ownInventory(home string) (storeVolume, bool) {
	v, err := p.readVolume(home)
	if err != nil || judgeStoreStructure(home, v) != nil {
		return storeVolume{}, false
	}

	return v, true
}

// sameInventory is whether two readings of a store name the same store and the same vms/.
func sameInventory(a, b storeVolume) bool {
	va, oka := subdirNamed(a.Subdirs, "vms")
	vb, okb := subdirNamed(b.Subdirs, "vms")

	return a.Device == b.Device && a.Inode == b.Inode && oka == okb && va == vb
}

// isStore is whether the store a record names reads as itself, by its id: an id that cannot be read, or another,
// is a store that cannot be read as itself.
func isStore(rec StoreRecord) bool {
	id, has, err := readStoreID(rec.Store)

	return err == nil && has && id == rec.ID
}

// listedGuests is storeGuests answering only whether it could list them, for a proof that falls back to the census
// on anything it cannot read.
func listedGuests(home string) ([]string, bool) {
	guests, err := storeGuests(home)

	return guests, err == nil
}

// proveStoreLeft proves nothing of billet's runs from the store a node last used, and names how.
func (p *Provider) proveStoreLeft(ctx context.Context, old StoreRecord) (string, error) {
	if proof, ok, err := p.proveByID(old); err != nil || ok {
		return proof, err
	}

	// THE OLD STORE CANNOT BE READ AS ITSELF (its drive gone, or another in its place), so only the host's whole
	// process table proves that no guest of billet's runs from it: a guest is a tart process, wherever its store.
	running, err := p.billetGuestsRunning(ctx)
	if err != nil {
		return "", fmt.Errorf("tart: %s cannot be read as the store this node last used, and the host's processes "+
			"could not be read whole to prove no guest of billet's runs: %w", old.Store, err)
	}

	if len(running) > 0 {
		return "", fmt.Errorf("tart: %s cannot be read as the store this node last used, and the host runs "+
			"billet's %s; stop them before its node is moved", old.Store, strings.Join(guestNames(running), ", "))
	}

	return StoreProofNoGuest, nil
}

// proveByID proves the old store left by reading it as itself: its id the one recorded before its guests are
// listed and after, and none listed. Not ok, with no error, is a store that cannot be read as itself.
func (p *Provider) proveByID(old StoreRecord) (string, bool, error) {
	if old.ID == "" || old.Store == "" || !isStore(old) {
		return "", false, nil
	}

	// ITS INVENTORY ITS OWN: its vms/ no link and no other volume, and the same directory before the listing and
	// after it, since a store's id says nothing of what is mounted over or linked from its vms/.
	before, judged := p.ownInventory(old.Store)
	if !judged {
		return "", false, nil
	}

	guests, listed := listedGuests(old.Store)

	// STILL ITSELF AFTER THE LISTING: a volume gone between the two answers no listing at all.
	if after, judgedAfter := p.ownInventory(old.Store); !listed || !judgedAfter || !isStore(old) ||
		!sameInventory(before, after) {
		return "", false, nil
	}

	if len(guests) > 0 {
		return "", false, fmt.Errorf("tart: %s, the store this node last used, still holds billet's %s; destroy "+
			"them there, or move them by hand, before its node is moved", old.Store, strings.Join(guests, ", "))
	}

	return StoreProofOldStoreID, true, nil
}
