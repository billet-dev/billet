package tart

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

const initRow = "    1 /sbin/launchd\n"

// fakePS is a process table: pid 1's row and the lines given, or a failure.
func fakePS(t *testing.T, lines string, fail bool) string {
	t.Helper()

	return rawPS(t, initRow+lines, fail)
}

// rawPS is a process table exactly as given.
func rawPS(t *testing.T, lines string, fail bool) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "ps")
	script := "#!/bin/sh\ncat <<'EOF'\n" + lines + "EOF\n"

	if fail {
		script = "#!/bin/sh\necho 'ps: no' >&2\nexit 1\n"
	}

	writeExecutable(t, path, script)

	return path
}

func asTart(int) (string, error) { return "/opt/homebrew/bin/tart", nil }

// scriptPS is a ps that runs body, for a table whose shape the heredoc of rawPS cannot give.
func scriptPS(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "ps")
	writeExecutable(t, path, "#!/bin/sh\n"+body+"\n")

	return path
}

// volumesByPath answers each store's volume by its path, an external volume where none is given.
func volumesByPath(byPath map[string]storeVolume) func(string) (storeVolume, error) {
	return func(path string) (storeVolume, error) {
		if v, ok := byPath[path]; ok {
			return v, nil
		}

		return externalVolume(), nil
	}
}

// storeOptions are a provider's on a configured store the test proves a volume of its own, with its own account
// lock, default store and process table.
type storeOptions struct {
	lock, defaultStore, ps, lsof string
	volumes                      func(string) (storeVolume, error)
}

func (o storeOptions) with(t *testing.T) storeOptions {
	t.Helper()

	if o.lock == "" {
		o.lock = filepath.Join(t.TempDir(), ".billet", "tart-store.lock")
	}

	if o.defaultStore == "" {
		o.defaultStore = t.TempDir()
	}

	if o.ps == "" {
		o.ps = fakePS(t, "", false)
	}

	return o
}

func (o storeOptions) options(store, stateDir string) []Option {
	volumes := o.volumes
	if volumes == nil {
		volumes = func(string) (storeVolume, error) { return externalVolume(), nil }
	}

	opts := []Option{
		WithConfig(config.TartConfig{StorageDir: store}), WithStateDir(stateDir), withStoreVolumes(volumes),
		WithAccountLock(o.lock), WithDefaultStore(o.defaultStore), WithProcessTable(o.ps, asTart),
	}

	if o.lsof != "" {
		opts = append(opts, withLsof(o.lsof))
	}

	return opts
}

// recordStore builds a node's provider on store and records it as the node's start does.
func recordStore(t *testing.T, store, stateDir string, o storeOptions) (*Provider, error) {
	t.Helper()

	o = o.with(t)

	p, err := New(testOwner, o.options(store, stateDir)...)
	if err != nil {
		return nil, err
	}

	t.Cleanup(func() {
		if p.accountHeld != nil {
			_ = p.accountHeld.Close()
		}
	})

	err = p.RecordStore(t.Context())

	return p, err
}

// fakeVM makes a VM's directory in a store's vms/.
func fakeVM(t *testing.T, store, name string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Join(store, "vms", name), 0o700); err != nil {
		t.Fatal(err)
	}
}

// copyStoreID gives to a store the id another has, as a copy of the whole store would.
func copyStoreID(t *testing.T, from, to string) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(from, storeStateDir, storeIDFile))
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(to, storeStateDir), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(to, storeStateDir, storeIDFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A NODE IS HELD TO THE STORE IT LAST USED (#1460): its first start records the store, by the id it writes into
// it; a start against another path, a copy of the store there, or a store at the same path that is not the one
// recorded (a new drive put in the old one's place), is refused naming the command that moves it.
func TestANodeIsHeldToTheStoreItLastUsed(t *testing.T) {
	t.Parallel()

	stateDir, store, other := t.TempDir(), t.TempDir(), t.TempDir()

	if _, err := recordStore(t, store, stateDir, storeOptions{}); err != nil {
		t.Fatalf("a first start: %v", err)
	}

	rec, ok, err := readStoreRecord(stateDir)
	if err != nil || !ok || rec.Store != store || rec.Proof != StoreProofFirstStart {
		t.Fatalf("the record after a first start: %+v, %v, %v", rec, ok, err)
	}

	if _, err := recordStore(t, store, stateDir, storeOptions{}); err != nil {
		t.Fatalf("a start on the store recorded: %v", err)
	}

	if _, err := recordStore(t, other, stateDir, storeOptions{}); !errors.Is(err, errStoreMoved) ||
		!strings.Contains(err.Error(), "tart-store accept") {
		t.Fatalf("a start on another store: %v; want it refused naming the accept", err)
	}

	copyStoreID(t, store, other)

	if _, err := recordStore(t, other, stateDir, storeOptions{}); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a start on a copy of the store at another path: %v; want it refused", err)
	}

	// A NEW DRIVE AT THE OLD PATH: the same path, another id.
	if err := os.RemoveAll(filepath.Join(store, storeStateDir)); err != nil {
		t.Fatal(err)
	}

	if _, err := recordStore(t, store, stateDir, storeOptions{}); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a start on another store at the recorded path: %v; want it refused", err)
	}
}

// A FIRST RECORD IS NO PERMISSION TO FORGET A GUEST (#1460): with no record of its store, a node starts only once
// every guest of billet's the host runs is one this store holds, and the account's default store, where it is
// another, holds none (a base is no guest); a census that cannot be read refuses.
func TestAFirstRecordIsNoPermissionToForgetAGuest(t *testing.T) {
	t.Parallel()

	const lease = "billet-0123456789abcdef0123456789abcdef"

	for name, tc := range map[string]struct {
		running, here, left string
		rows                string
		failPS              bool
		refused             bool
	}{
		"a probe running from this store": {running: probePrefix + testOwner + "-abc",
			here: probePrefix + testOwner + "-abc", refused: true},
		"a guest running twice": {here: lease, rows: " 42 tart run " + lease + " --no-graphics\n" +
			" 43 tart run " + lease + " --no-graphics\n", refused: true},
		"nothing anywhere":                       {},
		"a guest running from this store":        {running: lease, here: lease},
		"a guest running from another store":     {running: lease, refused: true},
		"a probe running from another store":     {running: probePrefix + testOwner + "-abc", refused: true},
		"a lease's VM in the default store":      {left: lease, refused: true},
		"a probe in the default store":           {left: probePrefix + testOwner + "-abc", refused: true},
		"a base in the default store":            {left: basePrefix + testOwner + "-abc-1"},
		"another's VM in the default store":      {left: "macos-sequoia"},
		"a process table that cannot be read":    {failPS: true, refused: true},
		"another's guest running from elsewhere": {running: "macos-sequoia"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, defaultStore := t.TempDir(), t.TempDir()
			if tc.here != "" {
				fakeVM(t, store, tc.here)
			}

			if tc.left != "" {
				fakeVM(t, defaultStore, tc.left)
			}

			rows := tc.rows
			if tc.running != "" {
				rows = " 42 tart run " + tc.running + " --no-graphics\n"
			}

			stateDir := t.TempDir()

			_, err := recordStore(t, store, stateDir, storeOptions{defaultStore: defaultStore,
				ps: fakePS(t, rows, tc.failPS)})
			if got := errors.Is(err, errStoreMoved); got != tc.refused {
				t.Fatalf("a first start: %v; want refused %v", err, tc.refused)
			}

			if _, ok, rerr := readStoreRecord(stateDir); rerr != nil || ok == tc.refused {
				t.Fatalf("recorded %v (%v) after a first start refused %v", ok, rerr, tc.refused)
			}
		})
	}
}

// A VERIFICATION IS HELD TO THE NODE'S STORE AND RECORDS NONE (#1460): with no record it records nothing, so a
// verification racing a node's first start never chooses the node's store; with one it is held to it.
func TestAVerificationIsHeldToTheNodesStoreAndRecordsNone(t *testing.T) {
	t.Parallel()

	stateDir, store, other := t.TempDir(), t.TempDir(), t.TempDir()
	o := storeOptions{}.with(t)

	verifier, err := New(testOwner, o.options(other, stateDir)...)
	if err != nil {
		t.Fatal(err)
	}

	if err := verifier.bindForUse(t.Context()); err != nil {
		t.Fatalf("a verification with no record: %v", err)
	}

	if _, ok, err := readStoreRecord(stateDir); err != nil || ok {
		t.Fatalf("a verification recorded a store (%v)", err)
	}

	if err := verifier.accountHeld.Close(); err != nil {
		t.Fatal(err)
	}

	node, err := recordStore(t, store, stateDir, storeOptions{lock: o.lock})
	if err != nil {
		t.Fatalf("the node's first start after the verification: %v", err)
	}

	// THE NODE GONE, so what refuses is the record, not the account's lock.
	if err := node.accountHeld.Close(); err != nil {
		t.Fatal(err)
	}

	node.accountHeld = nil

	again, err := New(testOwner, o.options(other, stateDir)...)
	if err != nil {
		t.Fatal(err)
	}

	if err := again.bindForUse(t.Context()); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a verification on another store than the node's: %v; want it refused", err)
	}
}

// AN UNCONFIGURED STORE IS HELD TO ITS IDENTITY TOO (#1460): a bound provider on the account's default store,
// never judged as a volume of its own, still answers could-not-tell once the store is another directory.
func TestAnUnconfiguredStoreIsHeldToItsIdentity(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	v := externalVolume()

	p, err := New(testOwner, WithHome(home), WithStateDir(t.TempDir()),
		WithAccountLock(filepath.Join(t.TempDir(), "tart-store.lock")), WithDefaultStore(home),
		WithProcessTable(fakePS(t, "", false), asTart),
		withStoreVolumes(func(string) (storeVolume, error) { return v, nil }))
	if err != nil {
		t.Fatal(err)
	}

	if err := p.RecordStore(t.Context()); err != nil {
		t.Fatalf("an unconfigured store: %v", err)
	}

	t.Cleanup(func() { _ = p.accountHeld.Close() })

	if err := p.checkStore(); err != nil {
		t.Fatalf("the unconfigured store as bound: %v", err)
	}

	v.Inode++

	if err := p.checkStore(); !errors.Is(err, errStoreVolume) {
		t.Fatalf("an unconfigured store become another directory: %v; want could-not-tell", err)
	}
}

// ONE ACCOUNT RUNS ONE TART STORE (#1460): every billet of the account holding the same store shares its lock, one
// whose store is another is refused while any holds it, and once none does the account's store may change.
func TestOneAccountRunsOneTartStore(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), ".billet", "tart-store.lock")
	store, other := t.TempDir(), t.TempDir()

	first, err := recordStore(t, store, t.TempDir(), storeOptions{lock: lock})
	if err != nil {
		t.Fatalf("the first: %v", err)
	}

	second, err := recordStore(t, store, t.TempDir(), storeOptions{lock: lock})
	if err != nil {
		t.Fatalf("a second billet of the account on its store: %v", err)
	}

	refused := t.TempDir()

	if _, err := recordStore(t, other, refused, storeOptions{lock: lock}); err == nil ||
		!strings.Contains(err.Error(), "one account runs one tart store") {
		t.Fatalf("a billet of the account on another store: %v; want it refused", err)
	}

	if _, ok, err := readStoreRecord(refused); err != nil || ok {
		t.Fatalf("a start the account refused recorded its store (%v)", err)
	}

	// THE SAME ID AT ANOTHER PATH, as a copy of the store would carry, is another store.
	copied := t.TempDir()
	copyStoreID(t, store, copied)

	if _, err := recordStore(t, copied, t.TempDir(), storeOptions{lock: lock}); err == nil ||
		!strings.Contains(err.Error(), "one account runs one tart store") {
		t.Fatalf("a billet of the account on a copy of its store at another path: %v; want it refused", err)
	}

	for _, p := range []*Provider{first, second} {
		if err := p.accountHeld.Close(); err != nil {
			t.Fatal(err)
		}

		p.accountHeld = nil
	}

	if _, err := recordStore(t, other, t.TempDir(), storeOptions{lock: lock}); err != nil {
		t.Fatalf("another store once none of the account's runs: %v", err)
	}
}

// A NODE MOVES TO ANOTHER STORE ONLY ON PROOF NOTHING OF BILLET'S RUNS FROM THE ONE IT LEFT, and the record names
// which (#1460): the old store read by its id and holding no guest; where it cannot be read so, the host's whole
// process table showing no guest of billet's; a table that cannot be read, or that is not whole, refuses; and no
// accept is made while any billet of the account runs.
func TestANodeMovesStoreOnlyOnProofNothingRunsFromTheOld(t *testing.T) {
	t.Parallel()

	start := func(t *testing.T) (stateDir, old string, o storeOptions) {
		t.Helper()

		stateDir, old = t.TempDir(), t.TempDir()
		o = storeOptions{}.with(t)

		p, err := recordStore(t, old, stateDir, o)
		if err != nil {
			t.Fatal(err)
		}

		if err := p.accountHeld.Close(); err != nil {
			t.Fatal(err)
		}

		p.accountHeld = nil

		return stateDir, old, o
	}

	accept := func(t *testing.T, stateDir, store string, o storeOptions, ps string) (AcceptedStore, error) {
		t.Helper()

		o.ps = ps

		return AcceptStore(t.Context(), testOwner, config.TartConfig{StorageDir: store}, stateDir,
			o.options(store, stateDir)[2:]...)
	}

	t.Run("the old store by its id", func(t *testing.T) {
		t.Parallel()

		stateDir, old, o := start(t)
		fakeVM(t, old, basePrefix+testOwner+"-abc-1")
		next := t.TempDir()

		got, err := accept(t, stateDir, next, o, fakePS(t, "", true))
		if err != nil || got.Record.Proof != StoreProofOldStoreID || got.Record.Store != next || got.Old != old {
			t.Fatalf("AcceptStore = %+v, %v; want %s proved by its id", got, err, old)
		}

		rec, _, err := readStoreRecord(stateDir)
		if err != nil || rec.Store != next || rec.Proof != StoreProofOldStoreID {
			t.Fatalf("the record: %+v, %v", rec, err)
		}

		if _, err := recordStore(t, next, stateDir, storeOptions{lock: o.lock}); err != nil {
			t.Fatalf("a start on the store accepted: %v", err)
		}
	})

	t.Run("while a billet of the account runs", func(t *testing.T) {
		t.Parallel()

		stateDir, _, o := start(t)
		next := t.TempDir()

		if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{lock: o.lock}); err != nil {
			t.Fatal(err)
		}

		if _, err := accept(t, stateDir, next, o, fakePS(t, "", false)); err == nil ||
			!strings.Contains(err.Error(), "is running on its tart store") {
			t.Fatalf("an accept while a billet of the account runs: %v; want it refused", err)
		}
	})

	t.Run("the old store holding a guest", func(t *testing.T) {
		t.Parallel()

		stateDir, old, o := start(t)
		fakeVM(t, old, "billet-0123456789abcdef0123456789abcdef")

		if _, err := accept(t, stateDir, t.TempDir(), o, fakePS(t, "", false)); err == nil ||
			!strings.Contains(err.Error(), "billet-0123456789abcdef0123456789abcdef") {
			t.Fatalf("an old store holding a guest: %v; want it refused naming the guest", err)
		}

		if rec, _, err := readStoreRecord(stateDir); err != nil || rec.Store != old {
			t.Fatalf("the record moved to %s (%v)", rec.Store, err)
		}
	})

	for name, tc := range map[string]struct {
		ps    string
		raw   bool
		fail  bool
		proof string
	}{
		"no guest running":             {ps: " 99 tart run macos-sequoia --no-graphics\n", proof: StoreProofNoGuest},
		"a lease's guest running":      {ps: " 42 tart run billet-0123456789abcdef0123456789abcdef --no-graphics\n"},
		"a probe running":              {ps: " 43 tart run " + probePrefix + testOwner + "-abc\n"},
		"a guest whose name is a flag": {ps: " 44 tart run --no-graphics billet-0123456789abcdef\n"},
		"a guest with no name":         {ps: " 45 tart run\n"},
		"a table that cannot be read":  {fail: true},
		"a table with no pid 1":        {ps: " 99 /usr/bin/true\n", raw: true},
		"a table that printed nothing": {ps: "", raw: true},
		"a row that is not a pid":      {ps: "launchd\n"},
		"an executable path naming tart twice": {
			ps: " 46 /Volumes/tart run Tools/bin/tart run billet-0123456789abcdef0123456789abcdef --no-graphics\n"},
		"a tart command that is no guest": {ps: " 47 tart list --format json\n", proof: StoreProofNoGuest},
		"a guest whose command names tart again after it": {
			ps: " 48 /Volumes/a tart/bin/tart run billet-0123456789abcdef0123456789abcdef --log x/tart list\n"},
	} {
		t.Run("a new drive at the old path, "+name, func(t *testing.T) {
			t.Parallel()

			stateDir, old, o := start(t)

			// ANOTHER DRIVE IN THE OLD ONE'S PLACE: its id is not the one recorded.
			if err := os.RemoveAll(filepath.Join(old, storeStateDir)); err != nil {
				t.Fatal(err)
			}

			ps := fakePS(t, tc.ps, tc.fail)
			if tc.raw {
				ps = rawPS(t, tc.ps, false)
			}

			got, err := accept(t, stateDir, old, o, ps)
			if tc.proof == "" {
				if err == nil {
					t.Fatalf("AcceptStore = %+v; want it refused", got)
				}

				return
			}

			if err != nil || got.Record.Proof != tc.proof {
				t.Fatalf("AcceptStore = %+v, %v; want proved by %s", got, err, tc.proof)
			}
		})
	}

	t.Run("the store already recorded", func(t *testing.T) {
		t.Parallel()

		stateDir, old, o := start(t)
		fakeVM(t, old, "billet-0123456789abcdef0123456789abcdef")

		got, err := accept(t, stateDir, old, o, fakePS(t, "", true))
		if err != nil || !got.Nothing {
			t.Fatalf("AcceptStore of the store recorded = %+v, %v; want nothing to accept", got, err)
		}
	})
}

// A RECORD IS ONLY ITS ONE ENCODING (#1460): a record followed by anything, with a field twice, or without its time,
// is not one billet wrote.
func TestARecordIsOnlyItsOneEncoding(t *testing.T) {
	t.Parallel()

	rec := StoreRecord{Schema: storeRecordSchema, Store: "/Volumes/Builds/tart",
		ID: "0123456789abcdef0123456789abcdef", Proof: StoreProofFirstStart,
		At: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}

	raw, err := rec.encode()
	if err != nil {
		t.Fatal(err)
	}

	good := strings.TrimSuffix(string(raw), "\n")

	for name, body := range map[string]string{
		"the record":        good + "\n",
		"anything after it": good + "\n}\n",
		"a field twice":     strings.Replace(good, `"proof"`, `"proof":"no-guest-running","proof"`, 1) + "\n",
		"no time":           strings.Replace(good, `,"at":"2026-12-18T12:00:00Z"`, "", 1) + "\n",
		"no newline":        good,
		"a zero time":       strings.Replace(good, "2026-12-18T12:00:00Z", "0001-01-01T00:00:00Z", 1) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, storeRecordFile), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			got, ok, err := readStoreRecord(dir)
			if name == "the record" {
				if err != nil || !ok || got != rec {
					t.Fatalf("the record read as %+v, %v, %v", got, ok, err)
				}

				return
			}

			if err == nil {
				t.Fatalf("%s read as %+v; want it refused", name, got)
			}
		})
	}
}

// THE CHECK SAYS WHETHER THE NODE WOULD START ON ITS STORE, CHANGING NOTHING (#1460): nothing for the store recorded
// or none recorded yet, the accept for another, and no record or id written by its asking.
func TestTheCheckSaysWhetherTheNodeWouldStartOnItsStore(t *testing.T) {
	t.Parallel()

	stateDir, store, other := t.TempDir(), t.TempDir(), t.TempDir()

	check := func(home string) string {
		t.Helper()

		p, err := New(testOwner, WithHome(home), WithProcessTable(fakePS(t, "", false), asTart))
		if err != nil {
			t.Fatal(err)
		}

		problem, err := p.StoreRecordProblem(t.Context(), stateDir)
		if err != nil {
			t.Fatal(err)
		}

		return problem
	}

	if got := check(store); got != "" {
		t.Fatalf("with no record: %q; want nothing", got)
	}

	if _, ok, err := readStoreRecord(stateDir); err != nil || ok {
		t.Fatalf("the check recorded a store (%v)", err)
	}

	if _, err := recordStore(t, store, stateDir, storeOptions{}); err != nil {
		t.Fatal(err)
	}

	if got := check(store); got != "" {
		t.Fatalf("on the store recorded: %q; want nothing", got)
	}

	if got := check(other); !strings.Contains(got, "tart-store accept") {
		t.Fatalf("on another store: %q; want it to name the accept", got)
	}

	if _, has, err := readStoreID(other); err != nil || has {
		t.Fatalf("the check gave another store an id (%v)", err)
	}

	copyStoreID(t, store, other)

	if got := check(other); !strings.Contains(got, "tart-store accept") {
		t.Fatalf("on a copy of the store at another path: %q; want it to name the accept", got)
	}
}

// A BOUND STORE'S OWN DIRECTORIES ARE ITS OWN, CONFIGURED OR NOT (#1460): a vms/ that is a link, whose own inode
// stays the same while the drive it points at goes away, is refused when the store is bound, and a pinned vms/ now
// on another device is could-not-tell.
func TestABoundStoresOwnDirectoriesAreItsOwn(t *testing.T) {
	t.Parallel()

	bound := func(t *testing.T, v *storeVolume) (*Provider, error) {
		t.Helper()

		p, err := New(testOwner, WithHome(t.TempDir()), WithStateDir(t.TempDir()),
			WithAccountLock(filepath.Join(t.TempDir(), "tart-store.lock")), WithDefaultStore(t.TempDir()),
			WithProcessTable(fakePS(t, "", false), asTart),
			withStoreVolumes(func(string) (storeVolume, error) { return *v, nil }))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if p.accountHeld != nil {
				_ = p.accountHeld.Close()
			}
		})

		err = p.RecordStore(t.Context())

		return p, err
	}

	linked := externalVolume()
	linked.Subdirs = []storeSubdir{{Name: "vms", Device: linked.Device, Inode: 9, IsLink: true}}

	if _, err := bound(t, &linked); !errors.Is(err, errStoreVolume) || !strings.Contains(err.Error(), "storage_dir") {
		t.Fatalf("an unconfigured store whose vms/ is a link: %v; want it refused naming storage_dir", err)
	}

	v := externalVolume()
	v.Subdirs = []storeSubdir{{Name: "vms", Device: v.Device, Inode: 9, IsDir: true}}

	p, err := bound(t, &v)
	if err != nil {
		t.Fatal(err)
	}

	// A vms/ BECOME A LINK SINCE, its inode the one pinned.
	v.Subdirs = []storeSubdir{{Name: "vms", Device: v.Device, Inode: 9, IsLink: true}}

	if err := p.checkStore(); !errors.Is(err, errStoreVolume) {
		t.Fatalf("an unconfigured store's vms/ become a link: %v; want could-not-tell", err)
	}

	// A vms/ NOW ON ANOTHER DEVICE, its inode the one pinned.
	v.Subdirs = []storeSubdir{{Name: "vms", Device: v.Device + 1, Inode: 9, IsDir: true}}

	if err := p.checkStore(); !errors.Is(err, errStoreVolume) {
		t.Fatalf("a pinned vms/ now on another device: %v; want could-not-tell", err)
	}
}

// A VERIFICATION AND AN UNPROMOTION ARE HELD TO THE NODE'S STORE THROUGH THEIR OWN ENTRY POINTS (#1460).
func TestAVerificationAndAnUnpromotionAreHeldToTheNodesStore(t *testing.T) {
	t.Parallel()

	_, p := verifiedStub(t)
	p.accountLock = filepath.Join(t.TempDir(), "tart-store.lock")
	p.defaultStore = t.TempDir()

	if err := writeStoreRecord(p.stateDir, StoreRecord{Schema: storeRecordSchema, Store: t.TempDir(),
		ID: "0123456789abcdef0123456789abcdef", Proof: StoreProofFirstStart, At: time.Now().UTC()}, true); err != nil {
		t.Fatal(err)
	}

	if _, err := p.Verify(t.Context(), verifyOpts()); !errors.Is(err, errStoreMoved) {
		t.Fatalf("Verify on a store the node did not record: %v; want it refused", err)
	}

	p.bound = false

	if _, err := p.Unpromote(t.Context(), verifiedRef, "billetbase-x"); !errors.Is(err, errStoreMoved) {
		t.Fatalf("Unpromote on a store the node did not record: %v; want it refused", err)
	}
}

// THE ACCOUNT'S LOCK IS THE ACCOUNT'S OWN FILE (#1460): a lock path that is a hard link to another file is refused,
// and that file is left as it was.
func TestTheAccountsLockIsTheAccountsOwnFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	other := filepath.Join(dir, "precious")

	if err := os.WriteFile(other, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	lock := filepath.Join(dir, "tart-store.lock")
	if err := os.Link(other, lock); err != nil {
		t.Fatal(err)
	}

	if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{lock: lock}); err == nil ||
		!strings.Contains(err.Error(), "one link") {
		t.Fatalf("an account lock linked to another file: %v; want it refused", err)
	}

	if raw, err := os.ReadFile(other); err != nil || string(raw) != "keep me\n" {
		t.Fatalf("the linked file holds %q (%v); want it untouched", raw, err)
	}
}

// THE CHECK SAYS WHAT A FIRST START WOULD REFUSE (#1460), with no record yet and changing nothing.
func TestTheCheckSaysWhatAFirstStartWouldRefuse(t *testing.T) {
	t.Parallel()

	defaultStore, stateDir := t.TempDir(), t.TempDir()
	fakeVM(t, defaultStore, "billet-0123456789abcdef0123456789abcdef")

	p, err := New(testOwner, WithConfig(config.TartConfig{StorageDir: t.TempDir()}),
		withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }),
		WithDefaultStore(defaultStore), WithProcessTable(fakePS(t, "", false), asTart))
	if err != nil {
		t.Fatal(err)
	}

	problem, err := p.StoreRecordProblem(t.Context(), stateDir)
	if err != nil || !strings.Contains(problem, "first start would be refused") {
		t.Fatalf("StoreRecordProblem = %q, %v; want the first start's refusal", problem, err)
	}

	if _, ok, err := readStoreRecord(stateDir); err != nil || ok {
		t.Fatalf("the check recorded a store (%v)", err)
	}
}

// EVERY START OF A NODE PROVES WHAT RUNS IS ITS STORE'S, not only its first (#1460): a node given back a state
// directory whose record names a store it used before, while a guest it launched from another store since runs on,
// is refused; a guest its own store holds, as a restart re-adopts it, is not.
func TestEveryStartProvesWhatRunsIsItsStores(t *testing.T) {
	t.Parallel()

	const lease = "billet-0123456789abcdef0123456789abcdef"

	stateDir, store := t.TempDir(), t.TempDir()

	first, err := recordStore(t, store, stateDir, storeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if err := first.accountHeld.Close(); err != nil {
		t.Fatal(err)
	}

	first.accountHeld = nil

	running := fakePS(t, " 42 tart run "+lease+" --no-graphics\n", false)

	if _, err := recordStore(t, store, stateDir, storeOptions{ps: running}); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a recorded start while a guest of another store runs: %v; want it refused", err)
	}

	fakeVM(t, store, lease)

	if _, err := recordStore(t, store, stateDir, storeOptions{ps: running}); err != nil {
		t.Fatalf("a recorded start re-adopting its own store's guest: %v", err)
	}
}

// A CENSUS IS WHOLE ONLY AS PS LEFT IT WITH NOTHING TO SAY, AND A COMMAND IT COULD NOT READ IS ASKED OF ITS
// EXECUTABLE (#1460): a word on ps's error stream, a last row with no end, or a tart process shown only as its
// executable's name, refuses an accept that would rest on the census.
func TestACensusIsWholeOnlyAsPsLeftIt(t *testing.T) {
	t.Parallel()

	for name, ps := range map[string]string{
		"a word on its error stream":  "printf '    1 /sbin/launchd\\n'; echo 'ps: some rows were not read' >&2",
		"a last row with no end":      "printf '    1 /sbin/launchd\\n   42 /opt/homebrew/bin/tart run bille'",
		"a tart process shown opaque": "printf '    1 /sbin/launchd\\n   42 (tart)\\n'",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stateDir, old := t.TempDir(), t.TempDir()

			p, err := recordStore(t, old, stateDir, storeOptions{})
			if err != nil {
				t.Fatal(err)
			}

			_ = p.accountHeld.Close()
			p.accountHeld = nil

			// THE OLD STORE CANNOT BE READ AS ITSELF, so the census decides.
			if err := os.RemoveAll(filepath.Join(old, storeStateDir)); err != nil {
				t.Fatal(err)
			}

			o := storeOptions{lock: p.accountLock, ps: scriptPS(t, ps)}.with(t)

			if got, err := AcceptStore(t.Context(), testOwner, config.TartConfig{StorageDir: old}, stateDir,
				o.options(old, stateDir)[2:]...); err == nil {
				t.Fatalf("AcceptStore = %+v; want it refused on %s", got, name)
			}
		})
	}
}

// AN OLD STORE'S INVENTORY IS ITS OWN BEFORE IT IS BELIEVED (#1460): an old store read by its id whose vms/ is a link,
// or a volume mounted inside it, is not proved left by its listing; the census decides instead.
func TestAnOldStoresInventoryIsItsOwnBeforeItIsBelieved(t *testing.T) {
	t.Parallel()

	for name, vms := range map[string]storeSubdir{
		"a link":                     {Name: "vms", Inode: 9, IsLink: true},
		"a volume mounted inside it": {Name: "vms", Inode: 9, IsDir: true, Device: externalVolume().Device + 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stateDir, old, next := t.TempDir(), t.TempDir(), t.TempDir()

			p, err := recordStore(t, old, stateDir, storeOptions{})
			if err != nil {
				t.Fatal(err)
			}

			_ = p.accountHeld.Close()
			p.accountHeld = nil

			if vms.Device == 0 {
				vms.Device = externalVolume().Device
			}

			oldVolume := externalVolume()
			oldVolume.Subdirs = []storeSubdir{vms}

			o := storeOptions{lock: p.accountLock}.with(t)

			got, err := AcceptStore(t.Context(), testOwner, config.TartConfig{StorageDir: next}, stateDir,
				WithAccountLock(o.lock), WithDefaultStore(o.defaultStore), WithProcessTable(o.ps, asTart),
				withStoreVolumes(volumesByPath(map[string]storeVolume{old: oldVolume})))
			if err != nil || got.Record.Proof != StoreProofNoGuest {
				t.Fatalf("AcceptStore from an old store whose vms/ is %s = %+v, %v; want the census's proof", name,
					got, err)
			}
		})
	}
}

// A STAGING CLONE IS NO GUEST (#1460): never launched, it keeps no first start from recording its store.
func TestAStagingCloneIsNoGuest(t *testing.T) {
	t.Parallel()

	defaultStore := t.TempDir()
	fakeVM(t, defaultStore, "billet-0123456789abcdef0123456789abcdef"+stagingSuffix)

	if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{defaultStore: defaultStore}); err != nil {
		t.Fatalf("a first start beside a staging clone in the default store: %v", err)
	}
}

// AN ACCEPT JUDGES THE STORE AS A START WOULD (#1460): an unconfigured store whose vms/ is a link is not recorded,
// since its node's start would refuse it.
func TestAnAcceptJudgesTheStoreAsAStartWould(t *testing.T) {
	t.Parallel()

	linked := externalVolume()
	linked.Subdirs = []storeSubdir{{Name: "vms", Device: linked.Device, Inode: 9, IsLink: true}}

	stateDir := t.TempDir()
	o := storeOptions{}.with(t)

	if _, err := AcceptStore(t.Context(), testOwner, config.TartConfig{}, stateDir, WithHome(t.TempDir()),
		WithAccountLock(o.lock), WithDefaultStore(o.defaultStore), WithProcessTable(o.ps, asTart),
		withStoreVolumes(func(string) (storeVolume, error) { return linked, nil })); !errors.Is(err, errStoreVolume) {
		t.Fatalf("an accept of a store whose vms/ is a link: %v; want it refused", err)
	}

	if _, ok, err := readStoreRecord(stateDir); err != nil || ok {
		t.Fatalf("the accept recorded a store (%v)", err)
	}
}

// THE CHECK SAYS WHAT A START WOULD REFUSE OF THE STORE ITSELF (#1460): a vms/ that is a link, or an id billet did not
// write, with no record yet.
func TestTheCheckSaysWhatAStartWouldRefuseOfTheStoreItself(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	check := func(v storeVolume) string {
		t.Helper()

		p, err := New(testOwner, WithHome(home), WithProcessTable(fakePS(t, "", false), asTart),
			withStoreVolumes(func(string) (storeVolume, error) { return v, nil }))
		if err != nil {
			t.Fatal(err)
		}

		problem, err := p.StoreRecordProblem(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		return problem
	}

	if got := check(externalVolume()); got != "" {
		t.Fatalf("a store of its own: %q; want nothing", got)
	}

	linked := externalVolume()
	linked.Subdirs = []storeSubdir{{Name: "vms", Device: linked.Device, Inode: 9, IsLink: true}}

	if got := check(linked); !strings.Contains(got, "not a directory of the store's own") {
		t.Fatalf("a store whose vms/ is a link: %q; want it said", got)
	}

	if err := os.MkdirAll(filepath.Join(home, storeStateDir), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(home, storeStateDir, storeIDFile), []byte("not an id\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := check(externalVolume()); !strings.Contains(got, "holds no store id billet wrote") {
		t.Fatalf("a store whose id billet did not write: %q; want it said", got)
	}
}

// A RECORDED START BELIEVES A RUNNING PROBE IS ITS STORE'S ONLY ON ITS CUSTODY (#1460): a probe's name is the same
// in every store of a deployment, so one this store holds is its own only once its process holds this store's
// custody file; lsof saying otherwise, or nothing, refuses the start.
func TestARecordedStartBelievesARunningProbeOnlyOnItsCustody(t *testing.T) {
	t.Parallel()

	probe := probePrefix + testOwner + "-abc"

	for name, tc := range map[string]struct {
		holder  string
		refused bool
	}{
		"its process holds this store's custody":  {holder: "42"},
		"another process holds it":                {holder: "77", refused: true},
		"nothing holds this store's custody file": {refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stateDir, store := t.TempDir(), t.TempDir()

			first, err := recordStore(t, store, stateDir, storeOptions{})
			if err != nil {
				t.Fatal(err)
			}

			_ = first.accountHeld.Close()
			first.accountHeld = nil

			fakeVM(t, store, probe)

			// ASKED OF THIS STORE'S CUSTODY FILE FOR THE PROBE, and of nothing else.
			custody := filepath.Join(store, ".billet", "probe-"+probe+".custody")
			answer := "exit 1"

			if tc.holder != "" {
				answer = "echo " + tc.holder
			}

			lsof := filepath.Join(t.TempDir(), "lsof")
			writeExecutable(t, lsof, "#!/bin/sh\n[ \"$4\" = '"+custody+"' ] || { echo \"asked of $4\" >&2; exit 2; }\n"+
				answer+"\n")

			_, err = recordStore(t, store, stateDir, storeOptions{lsof: lsof,
				ps: fakePS(t, " 42 tart run "+probe+" --no-graphics\n", false)})

			switch {
			case tc.refused && !errors.Is(err, errStoreMoved):
				t.Fatalf("a recorded start while another store's probe runs: %v; want it refused", err)
			case !tc.refused && err != nil:
				t.Fatalf("a recorded start while its own store's probe runs: %v", err)
			}
		})
	}
}

// NOTHING OF THE SLOTS IS WRITTEN IN A STORE THAT CHANGED (#1460): the token sweep answers the store's failure, and a
// slot count or a deployment's limit is never written past it.
func TestNothingOfTheSlotsIsWrittenInAStoreThatChanged(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	v := externalVolume()
	p := &Provider{home: home, volume: &v, log: slog.New(slog.DiscardHandler),
		readVolume: func(string) (storeVolume, error) {
			gone := externalVolume()
			gone.Device++

			return gone, nil
		}}

	if err := p.sweepTokens(); !errors.Is(err, errStoreVolume) {
		t.Fatalf("a token sweep in a store that changed: %v; want could-not-tell", err)
	}

	count := filepath.Join(home, storeStateDir, "slots-count")
	if err := p.writeStoreFile(count, "2"); !errors.Is(err, errStoreVolume) {
		t.Fatalf("a slot count written in a store that changed: %v; want could-not-tell", err)
	}

	if _, err := os.Stat(count); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the slot count was written (%v)", err)
	}
}

// SLOT ADMISSION READS THE ONE STRICT TABLE (#1460): a ps that said something on its error stream refuses, and a tart
// process whose command cannot be read is counted as a guest.
func TestSlotAdmissionReadsTheOneStrictTable(t *testing.T) {
	t.Parallel()

	p := &Provider{ps: scriptPS(t, "printf '    1 /sbin/launchd\\n'; echo 'ps: no' >&2"), processPath: asTart}

	if _, err := p.tartGuests(t.Context()); err == nil {
		t.Fatal("a ps that said something on its error stream was read as whole")
	}

	p.ps = scriptPS(t, "printf '    1 /sbin/launchd\\n   42 (tart)\\n   43 /opt/homebrew/bin/tart\\n"+
		"   44 tart --verbose run x\\n   45 tart list --format json\\n'")

	guests, err := p.tartGuests(t.Context())
	if err != nil || guests[42] != "(tart)" || guests[43] == "" || guests[44] == "" || guests[45] != "" {
		t.Fatalf("tartGuests = %v, %v; want the opaque, verbless and flag-first tart processes counted, and "+
			"`tart list` not", guests, err)
	}
}

// THE CHECK ASKS A RECORDED STORE WHAT ITS START WOULD (#1460): a guest of another store running is said, with the
// store recorded and matching.
func TestTheCheckAsksARecordedStoreWhatItsStartWould(t *testing.T) {
	t.Parallel()

	stateDir, store := t.TempDir(), t.TempDir()

	if _, err := recordStore(t, store, stateDir, storeOptions{}); err != nil {
		t.Fatal(err)
	}

	p, err := New(testOwner, WithConfig(config.TartConfig{StorageDir: store}),
		withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }),
		WithProcessTable(fakePS(t, " 42 tart run billet-0123456789abcdef0123456789abcdef --no-graphics\n", false),
			asTart))
	if err != nil {
		t.Fatal(err)
	}

	problem, err := p.StoreRecordProblem(t.Context(), stateDir)
	if err != nil || !strings.Contains(problem, "its start would be refused") {
		t.Fatalf("StoreRecordProblem of a recorded store while another's guest runs = %q, %v", problem, err)
	}
}

// A DEFAULT STORE'S INVENTORY IS ITS OWN BEFORE A FIRST RECORD BELIEVES IT (#1460): one whose vms/ is a link, as a
// drive that is not there would leave, refuses rather than reading as empty.
func TestADefaultStoresInventoryIsItsOwnBeforeAFirstRecordBelievesIt(t *testing.T) {
	t.Parallel()

	defaultStore := t.TempDir()
	linked := externalVolume()
	linked.Subdirs = []storeSubdir{{Name: "vms", Device: linked.Device, Inode: 9, IsLink: true}}

	if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{defaultStore: defaultStore,
		volumes: volumesByPath(map[string]storeVolume{defaultStore: linked})}); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a first start beside a default store whose vms/ is a link: %v; want it refused", err)
	}
}

// A RUN LOG IS KEPT, AND ITS STORE'S FAILURE SAID, WHERE THE STORE IS NOT PROVED (#1460).
func TestARunLogIsKeptWhereTheStoreIsNotProved(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	v := externalVolume()
	p := &Provider{home: home, volume: &v, log: slog.New(slog.DiscardHandler),
		readVolume: func(string) (storeVolume, error) {
			gone := externalVolume()
			gone.Device++

			return gone, nil
		}}

	log := p.runLogPath("billet-0123456789abcdef0123456789abcdef")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(log, []byte("a run\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := p.removeRunLog("billet-0123456789abcdef0123456789abcdef"); !errors.Is(err, errStoreVolume) {
		t.Fatalf("removeRunLog in a store not proved: %v; want could-not-tell", err)
	}

	if _, err := os.Stat(log); err != nil {
		t.Fatalf("the run log went: %v", err)
	}
}

// AN OLD STORE'S SECOND READING IS ASKED TOO (#1460): a store judged its own before its listing whose vms/ is another
// directory after it is no proof, and the census decides.
func TestAnOldStoresSecondReadingIsAskedToo(t *testing.T) {
	t.Parallel()

	stateDir, old, next := t.TempDir(), t.TempDir(), t.TempDir()

	p, err := recordStore(t, old, stateDir, storeOptions{})
	if err != nil {
		t.Fatal(err)
	}

	_ = p.accountHeld.Close()
	p.accountHeld = nil

	var reads atomic.Int32

	volumes := func(path string) (storeVolume, error) {
		v := externalVolume()
		if path != old {
			return v, nil
		}

		inode := uint64(9)
		if reads.Add(1) > 1 {
			inode = 10
		}

		v.Subdirs = []storeSubdir{{Name: "vms", Device: v.Device, Inode: inode, IsDir: true}}

		return v, nil
	}

	o := storeOptions{lock: p.accountLock}.with(t)

	got, err := AcceptStore(t.Context(), testOwner, config.TartConfig{StorageDir: next}, stateDir,
		WithAccountLock(o.lock), WithDefaultStore(o.defaultStore), WithProcessTable(o.ps, asTart),
		withStoreVolumes(volumes))
	if err != nil || got.Record.Proof != StoreProofNoGuest {
		t.Fatalf("AcceptStore from an old store whose vms/ changed across its listing = %+v, %v; want the census's "+
			"proof", got, err)
	}
}

// A TABLE OF NOTHING ADMITS NOTHING (#1460): slot admission refuses a ps that answered no rows.
func TestATableOfNothingAdmitsNothing(t *testing.T) {
	t.Parallel()

	p := &Provider{ps: scriptPS(t, "exit 0"), processPath: asTart}

	if _, err := p.tartGuests(t.Context()); err == nil {
		t.Fatal("a ps that answered no rows was read as a host running nothing")
	}
}

// A DEFAULT STORE'S SECOND READING IS ASKED TOO (#1460): one judged its own before its listing whose vms/ is another
// directory after it refuses a first record.
func TestADefaultStoresSecondReadingIsAskedToo(t *testing.T) {
	t.Parallel()

	defaultStore := t.TempDir()

	var reads atomic.Int32

	volumes := func(path string) (storeVolume, error) {
		v := externalVolume()
		if path != defaultStore {
			return v, nil
		}

		inode := uint64(9)
		if reads.Add(1) > 1 {
			inode = 10
		}

		v.Subdirs = []storeSubdir{{Name: "vms", Device: v.Device, Inode: inode, IsDir: true}}

		return v, nil
	}

	if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{defaultStore: defaultStore,
		volumes: volumes}); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a first start beside a default store whose vms/ changed across its listing: %v; want it refused", err)
	}
}

// THE CHECK SAYS A STORE ANOTHER BILLET OF THE ACCOUNT RUNS (#1460), taking nothing: the node's start on its own
// recorded store would be refused by the account's lock.
func TestTheCheckSaysAStoreAnotherBilletOfTheAccountRuns(t *testing.T) {
	t.Parallel()

	stateDir, store := t.TempDir(), t.TempDir()
	o := storeOptions{}.with(t)

	first, err := recordStore(t, store, stateDir, o)
	if err != nil {
		t.Fatal(err)
	}

	_ = first.accountHeld.Close()
	first.accountHeld = nil

	if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{lock: o.lock}); err != nil {
		t.Fatal(err)
	}

	p, err := New(testOwner, o.options(store, stateDir)...)
	if err != nil {
		t.Fatal(err)
	}

	problem, err := p.StoreRecordProblem(t.Context(), stateDir)
	if err != nil || !strings.Contains(problem, "another billet of this account runs") {
		t.Fatalf("StoreRecordProblem while another store holds the account = %q, %v", problem, err)
	}
}

// NOTHING OF THE SLOTS IS WRITTEN PAST A STORE THAT CHANGED AFTER THE SLOT LOCK (#1460): a Linux guest's token, and
// a deployment's limit and the slot count, through the callers that write them.
func TestNothingOfTheSlotsIsWrittenPastAStoreThatChangedAfterTheSlotLock(t *testing.T) {
	t.Parallel()

	steered := func(t *testing.T, goodReads int32) *Provider {
		t.Helper()

		var reads atomic.Int32

		v := externalVolume()

		return &Provider{home: t.TempDir(), owner: testOwner, volume: &v, log: slog.New(slog.DiscardHandler),
			storeLockWindow: time.Second, storeLockRetry: time.Millisecond,
			readVolume: func(string) (storeVolume, error) {
				now := externalVolume()
				if reads.Add(1) > goodReads {
					now.Device++
				}

				return now, nil
			}}
	}

	// THE TOKEN SWEEP'S READING, after the slot lock's two.
	p := steered(t, 2)
	if _, err := p.claimLinuxToken(t.Context(), "billet-0123456789abcdef0123456789abcdef"); !errors.Is(err,
		errStoreVolume) {
		t.Fatalf("a token claimed past a store that changed: %v; want could-not-tell", err)
	}

	if _, err := os.Stat(p.billetPath(tokenPrefix + "billet-0123456789abcdef0123456789abcdef")); !errors.Is(err,
		os.ErrNotExist) {
		t.Fatalf("the token was made (%v)", err)
	}

	// THE LIMIT'S WRITE, after the slot lock's two readings and the sweep's.
	p = steered(t, 3)
	if _, _, err := p.admitMacOS(t.Context(), "billet-0123456789abcdef0123456789abcdef", 2); !errors.Is(err,
		errStoreVolume) {
		t.Fatalf("a macOS admission past a store that changed: %v; want could-not-tell", err)
	}

	for _, name := range []string{limitPrefix + testOwner, slotsCount} {
		if _, err := os.Stat(p.billetPath(name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was written (%v)", name, err)
		}
	}

	// THE SLOT COUNT'S WRITE, after the limit's.
	p = steered(t, 4)
	if _, _, err := p.admitMacOS(t.Context(), "billet-0123456789abcdef0123456789abcdef", 2); !errors.Is(err,
		errStoreVolume) {
		t.Fatalf("a macOS admission past a store that changed at its slot count: %v; want could-not-tell", err)
	}

	if raw, err := os.ReadFile(p.billetPath(limitPrefix + testOwner)); err != nil || strings.TrimSpace(string(raw)) != "2" {
		t.Fatalf("the deployment's limit reads %q (%v); want it written before the store changed", raw, err)
	}

	if _, err := os.Stat(p.billetPath(slotsCount)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the slot count was written past a store that changed (%v)", err)
	}
}

// THE CHECK ASKS THE ACCOUNT'S LOCK UNDER ITS GUARD AND ONLY AS IT IS (#1460): a first start whose store has no id yet
// is told another billet's store; a decision under way is could-not-tell; a lock linked to another file, or a FIFO, is
// said, never waited on or believed.
func TestTheCheckAsksTheAccountsLockUnderItsGuardAndOnlyAsItIs(t *testing.T) {
	t.Parallel()

	check := func(t *testing.T, lock string) string {
		t.Helper()

		p, err := New(testOwner, WithHome(t.TempDir()), WithAccountLock(lock),
			WithProcessTable(fakePS(t, "", false), asTart),
			withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }))
		if err != nil {
			t.Fatal(err)
		}

		problem, err := p.StoreRecordProblem(t.Context(), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		return problem
	}

	t.Run("another billet's store, a first start", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "tart-store.lock")
		if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{lock: lock}); err != nil {
			t.Fatal(err)
		}

		if got := check(t, lock); !strings.Contains(got, "another billet of this account runs") {
			t.Fatalf("the check of a first start beside another billet's store: %q", got)
		}
	})

	t.Run("a decision under way", func(t *testing.T) {
		t.Parallel()

		lock := filepath.Join(t.TempDir(), "tart-store.lock")
		if _, err := recordStore(t, t.TempDir(), t.TempDir(), storeOptions{lock: lock}); err != nil {
			t.Fatal(err)
		}

		guard, err := openAccountFile(lock + ".guard")
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = guard.Close() }()

		if err := flockWithin(guard, syscall.LOCK_EX, time.Second); err != nil {
			t.Fatal(err)
		}

		if got := check(t, lock); !strings.Contains(got, "could not be told") {
			t.Fatalf("the check while a decision is under way: %q", got)
		}
	})

	for name, make := range map[string]func(t *testing.T, lock string){
		"a lock linked to another file": func(t *testing.T, lock string) {
			t.Helper()

			other := lock + ".other"
			if err := os.WriteFile(other, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Link(other, lock); err != nil {
				t.Fatal(err)
			}
		},
		"a FIFO": func(t *testing.T, lock string) {
			t.Helper()

			if err := syscall.Mkfifo(lock, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			lock := filepath.Join(t.TempDir(), "tart-store.lock")
			if err := os.WriteFile(lock+".guard", nil, 0o600); err != nil {
				t.Fatal(err)
			}

			make(t, lock)

			if got := check(t, lock); !strings.Contains(got, "could not be read") {
				t.Fatalf("the check of %s: %q; want it said", name, got)
			}
		})
	}
}

// SLOT ADMISSION ASKS A PROCESS'S EXECUTABLE BEFORE IT BELIEVES ITS VERB (#1460): a `tart list` whose executable cannot
// be read refuses, as the census does; one that is tart's is no guest.
func TestSlotAdmissionAsksAnExecutableBeforeItBelievesAVerb(t *testing.T) {
	t.Parallel()

	ps := scriptPS(t, "printf '    1 /sbin/launchd\\n   45 tart list --format json\\n'")

	p := &Provider{ps: ps, processPath: func(int) (string, error) { return "", syscall.EPERM }}
	if _, err := p.tartGuests(t.Context()); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("tartGuests with an executable that cannot be read: %v; want the refusal", err)
	}

	p.processPath = asTart

	guests, err := p.tartGuests(t.Context())
	if err != nil || len(guests) != 0 {
		t.Fatalf("tartGuests = %v, %v; want `tart list` no guest", guests, err)
	}
}

// THE CHECK LOOKS AT A LOCK WITH NO GUARD TOO, AND KNOWS A STORE'S OWN BILLET (#1460): a lock that is not the
// account's own file is said even where no guard was made, and another billet on the same store is no conflict.
func TestTheCheckLooksAtALockWithNoGuardAndKnowsAStoresOwnBillet(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lock := filepath.Join(dir, "tart-store.lock")
	other := filepath.Join(dir, "other")

	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Link(other, lock); err != nil {
		t.Fatal(err)
	}

	p, err := New(testOwner, WithHome(t.TempDir()), WithAccountLock(lock),
		WithProcessTable(fakePS(t, "", false), asTart),
		withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }))
	if err != nil {
		t.Fatal(err)
	}

	if problem, err := p.StoreRecordProblem(t.Context(), t.TempDir()); err != nil ||
		!strings.Contains(problem, "could not be read") {
		t.Fatalf("the check of a hard-linked lock with no guard: %q, %v; want it said", problem, err)
	}

	// ANOTHER BILLET ON THE SAME STORE: its id and path are this store's.
	sharedLock := filepath.Join(t.TempDir(), "tart-store.lock")
	store := t.TempDir()

	if _, err := recordStore(t, store, t.TempDir(), storeOptions{lock: sharedLock}); err != nil {
		t.Fatal(err)
	}

	q, err := New(testOwner, WithConfig(config.TartConfig{StorageDir: store}), WithAccountLock(sharedLock),
		WithProcessTable(fakePS(t, "", false), asTart),
		withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }))
	if err != nil {
		t.Fatal(err)
	}

	if problem, err := q.StoreRecordProblem(t.Context(), t.TempDir()); err != nil || problem != "" {
		t.Fatalf("the check of a first start beside a billet on the same store: %q, %v; want nothing", problem, err)
	}
}

// AN UNCONFIGURED TART_HOME IS HELD TO THE ONE PATH POLICY (#1460): a relative one is refused, and one with a trailing
// slash is the clean path its record names.
func TestAnUnconfiguredTartHomeIsHeldToTheOnePathPolicy(t *testing.T) {
	home := t.TempDir()

	t.Setenv("TART_HOME", "relative/tart")

	if _, err := New(testOwner); err == nil {
		t.Fatal("a relative TART_HOME was taken")
	}

	t.Setenv("TART_HOME", home+"/")

	p, err := New(testOwner)
	if err != nil {
		t.Fatal(err)
	}

	if p.home != home {
		t.Fatalf("TART_HOME with a trailing slash is %q; want %q", p.home, home)
	}
}

// A STORE NAMED THROUGH A RELATIVE HOME IS REFUSED (#1460): with no TART_HOME, a relative HOME would name a store the
// working directory decides and no record can take.
func TestAStoreNamedThroughARelativeHomeIsRefused(t *testing.T) {
	t.Setenv("TART_HOME", "")
	t.Setenv("HOME", "relative")

	if _, err := New(testOwner); err == nil {
		t.Fatal("a store named through a relative HOME was taken")
	}
}

// THE CHECK OF A RECORDED STORE IS MADE UNDER THE ACCOUNT'S GUARD TOO, and an account lock its owner cannot write is
// said, as a start would refuse it (#1460).
func TestTheCheckOfARecordedStoreIsMadeUnderTheGuard(t *testing.T) {
	t.Parallel()

	stateDir, store := t.TempDir(), t.TempDir()
	o := storeOptions{}.with(t)

	first, err := recordStore(t, store, stateDir, o)
	if err != nil {
		t.Fatal(err)
	}

	_ = first.accountHeld.Close()
	first.accountHeld = nil

	p, err := New(testOwner, o.options(store, stateDir)...)
	if err != nil {
		t.Fatal(err)
	}

	guard, err := openAccountFile(o.lock + ".guard")
	if err != nil {
		t.Fatal(err)
	}

	if err := flockWithin(guard, syscall.LOCK_EX, time.Second); err != nil {
		t.Fatal(err)
	}

	if problem, err := p.StoreRecordProblem(t.Context(), stateDir); err != nil ||
		!strings.Contains(problem, "could not be told") {
		t.Fatalf("the check of a recorded store while a decision is under way: %q, %v", problem, err)
	}

	_ = guard.Close()

	if err := os.Chmod(o.lock, 0o400); err != nil {
		t.Fatal(err)
	}

	if problem, err := p.StoreRecordProblem(t.Context(), stateDir); err != nil ||
		!strings.Contains(problem, "could not be read") {
		t.Fatalf("the check of an account lock its owner cannot write: %q, %v", problem, err)
	}
}
