package tart

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	}

	return nil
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
// deployments starting on one fresh store keep the one that landed first.
func makeStoreID(home string) (string, error) {
	if id, ok, err := readStoreID(home); err != nil || ok {
		return id, err
	}

	dir := filepath.Join(home, storeStateDir)

	installer := durablefile.Installer{}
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

	return id, err
}

// readStoreRecord reads a node's record of its store: absent, present, or an error.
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

	if dec.More() {
		return StoreRecord{}, false, fmt.Errorf("%s holds more than one record", path)
	}

	if err := rec.check(); err != nil {
		return StoreRecord{}, false, fmt.Errorf("%s is not a record billet wrote: %w", path, err)
	}

	return rec, true, nil
}

func writeStoreRecord(stateDir string, rec StoreRecord) error {
	if err := rec.check(); err != nil {
		return fmt.Errorf("record the tart store: %w", err)
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	_, err = (durablefile.Installer{}).Install(stateDir, storeRecordFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(raw, '\n'))

		return err
	})
	if err != nil {
		return fmt.Errorf("record the tart store: %w", err)
	}

	return nil
}

// acceptCommand is how an operator moves a node to another store, as every refusal names it.
const acceptCommand = "`billet node tart-store accept`"

// bindStore holds a starting node to the store it last used, or records this one on its first start. A first
// start on a configured store is refused while the account's default store holds a guest of billet's, since an
// upgrade and a store change made in one step would otherwise leave those guests behind unaccounted for.
func (p *Provider) bindStore() error {
	rec, recorded, err := readStoreRecord(p.stateDir)
	if err != nil {
		return err
	}

	id, has, err := readStoreID(p.home)
	if err != nil {
		return err
	}

	if recorded {
		switch {
		case rec.Store != p.home:
			return fmt.Errorf("%w: it last used %s and is configured for %s; once nothing of billet's runs from "+
				"%s, run %s", errStoreMoved, rec.Store, p.home, rec.Store, acceptCommand)
		case !has || id != rec.ID:
			return fmt.Errorf("%w: %s is not the store it last used there (its id is not the one recorded), as a "+
				"drive put in place of another would be; reattach the drive the node used, or once nothing of "+
				"billet's runs from it, run %s", errStoreMoved, p.home, acceptCommand)
		}

		return nil
	}

	if p.cfg.StorageDir != "" && p.defaultStore != "" && p.defaultStore != p.home {
		guests, err := storeGuests(p.defaultStore)
		if err != nil {
			return fmt.Errorf("%w: whether %s holds a guest of billet's could not be read: %w", errStoreMoved,
				p.defaultStore, err)
		}

		if len(guests) > 0 {
			return fmt.Errorf("%w: this node has no record of its store, is configured for %s, and %s holds "+
				"billet's %s; once nothing of billet's runs from %s, run %s", errStoreMoved, p.home,
				p.defaultStore, strings.Join(guests, ", "), p.defaultStore, acceptCommand)
		}
	}

	if !has {
		if id, err = makeStoreID(p.home); err != nil {
			return err
		}
	}

	return writeStoreRecord(p.stateDir, StoreRecord{Schema: storeRecordSchema, Store: p.home, ID: id,
		Proof: StoreProofFirstStart, At: p.now().UTC()})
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
	_, lease := provider.LeaseOf(name)

	return lease || strings.HasPrefix(name, probePrefix)
}

// holdAccountStore holds, for this process's life, the account's one tart store (#1460): every deployment under
// one account admits its macOS guests through slots in its store, so two stores would each admit up to the limit.
// A shared flock on a file outside any store, naming the store's id, is held by every node and verification; one
// whose store is another is refused while any holder runs. The decision is made under a guard lock, so no two
// processes decide at once and the file names the store every holder holds.
func (p *Provider) holdAccountStore(id string) error {
	guard, err := openLockFile(p.accountLock + ".guard")
	if err != nil {
		return fmt.Errorf("tart: open the account's store guard %s: %w", p.accountLock, err)
	}

	defer func() { _ = guard.Close() }()

	if err := flockWithin(guard, syscall.LOCK_EX, accountLockWindow); err != nil {
		return fmt.Errorf("tart: take the account's store guard %s: %w", p.accountLock, err)
	}

	f, err := openLockFile(p.accountLock)
	if err != nil {
		return fmt.Errorf("tart: open the account's store lock %s: %w", p.accountLock, err)
	}

	free, err := tryFlock(f, syscall.LOCK_EX)
	if err != nil {
		_ = f.Close()

		return fmt.Errorf("tart: lock the account's store %s: %w", p.accountLock, err)
	}

	if free {
		if err := nameAccountStore(f, id+" "+p.home+"\n"); err != nil {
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

	held, home, _ := strings.Cut(strings.TrimSuffix(string(raw), "\n"), " ")
	if held != id {
		_ = f.Close()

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

// AccountStoreLock is where the account's one tart store is named: under the account's home, outside any store.
func AccountStoreLock() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("tart: resolve the account's home: %w", err)
	}

	return filepath.Join(home, ".billet", "tart-store.lock"), nil
}

// StoreRecordProblem says what a node's start would refuse of its store, read and changing nothing, for
// `billet check`: empty when the store is the one recorded, or when none is recorded yet.
func (p *Provider) StoreRecordProblem(stateDir string) (string, error) {
	rec, recorded, err := readStoreRecord(stateDir)
	if err != nil || !recorded {
		return "", err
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

	return "", nil
}

// AcceptedStore is what `billet node tart-store accept` did: the store now recorded, the one it replaced and the
// proof that nothing of billet's runs from that one.
type AcceptedStore struct {
	Record  StoreRecord
	Old     string
	Nothing bool
}

// AcceptStore records cfg's store as the node's, once nothing of billet's is proved to run from the store it last
// used (#1460), and names the proof: that store read by its recorded id and holding no guest of billet's, or, where
// it cannot be read so, the host's whole process table showing no guest of billet's running. A store already the
// one recorded is accepted as it is. The caller holds the node stopped.
func AcceptStore(ctx context.Context, owner string, cfg config.TartConfig, stateDir string,
	opts ...Option,
) (AcceptedStore, error) {
	p, err := New(owner, append([]Option{WithConfig(cfg), WithStateDir(stateDir)}, opts...)...)
	if err != nil {
		return AcceptedStore{}, err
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

	next := StoreRecord{Schema: storeRecordSchema, Store: p.home, ID: id, Proof: proof, At: p.now().UTC()}
	if err := writeStoreRecord(stateDir, next); err != nil {
		return AcceptedStore{}, err
	}

	return AcceptedStore{Record: next, Old: old.Store}, nil
}

// proveStoreLeft proves nothing of billet's runs from the store a node last used, and names how.
func (p *Provider) proveStoreLeft(ctx context.Context, old StoreRecord) (string, error) {
	if old.ID != "" && old.Store != "" {
		id, has, err := readStoreID(old.Store)
		if err == nil && has && id == old.ID {
			guests, err := storeGuests(old.Store)
			if err != nil {
				return "", fmt.Errorf("tart: read the guests of %s: %w", old.Store, err)
			}

			if len(guests) > 0 {
				return "", fmt.Errorf("tart: %s, the store this node last used, still holds billet's %s; destroy "+
					"them there, or move them by hand, before its node is moved", old.Store,
					strings.Join(guests, ", "))
			}

			return StoreProofOldStoreID, nil
		}
	}

	// THE OLD STORE CANNOT BE READ AS ITSELF (its drive gone, or another in its place), so only the host's whole
	// process table proves that no guest of billet's runs from it: a guest is a tart process, wherever its store.
	guests, err := p.tartGuests(ctx)
	if err != nil {
		return "", fmt.Errorf("tart: %s cannot be read as the store this node last used, and the host's processes "+
			"could not be read whole to prove no guest of billet's runs: %w", old.Store, err)
	}

	var running []string

	for _, command := range guests {
		name := guestNameIn(command)
		if name == "" || strings.HasPrefix(name, "-") || isBilletGuest(name) {
			running = append(running, cmp.Or(name, "a tart guest whose name cannot be read"))
		}
	}

	if len(running) > 0 {
		slices.Sort(running)

		return "", fmt.Errorf("tart: %s cannot be read as the store this node last used, and the host runs "+
			"billet's %s; stop them before its node is moved", old.Store, strings.Join(running, ", "))
	}

	return StoreProofNoGuest, nil
}
