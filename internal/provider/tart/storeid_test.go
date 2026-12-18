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
		WithAccountLock(o.lock), WithDefaultStore(o.defaultStore), withProcessTable(o.ps, asTart),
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
		failPS              bool
		refused             bool
	}{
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

			rows := ""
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

	if _, err := recordStore(t, store, stateDir, storeOptions{lock: o.lock}); err != nil {
		t.Fatalf("the node's first start after the verification: %v", err)
	}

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
		withProcessTable(fakePS(t, "", false), asTart),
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

	if _, err := recordStore(t, other, t.TempDir(), storeOptions{lock: lock}); err == nil ||
		!strings.Contains(err.Error(), "one account runs one tart store") {
		t.Fatalf("a billet of the account on another store: %v; want it refused", err)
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

		p, err := New(testOwner, WithHome(home))
		if err != nil {
			t.Fatal(err)
		}

		problem, err := p.StoreRecordProblem(stateDir)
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
