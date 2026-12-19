package tart

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	lock, defaultStore, ps string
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
	return []Option{
		WithConfig(config.TartConfig{StorageDir: store}), WithStateDir(stateDir),
		withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }),
		WithAccountLock(o.lock), WithDefaultStore(o.defaultStore), WithProcessTable(o.ps, asTart),
	}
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
