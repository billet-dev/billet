package tart

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// boundStore builds a node's provider held to its record, on a configured store the test proves a volume of its own.
func boundStore(t *testing.T, store, stateDir, defaultStore string, opts ...Option) (*Provider, error) {
	t.Helper()

	return New(testOwner, append([]Option{
		WithConfig(config.TartConfig{StorageDir: store}), WithStateDir(stateDir), WithBoundStore(),
		withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }),
		withDefaultStore(defaultStore),
	}, opts...)...)
}

// fakeVM makes a VM's directory in a store's vms/.
func fakeVM(t *testing.T, store, name string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Join(store, "vms", name), 0o700); err != nil {
		t.Fatal(err)
	}
}

// A NODE IS HELD TO THE STORE IT LAST USED (#1460): its first start records the store, by the id it writes into
// it; a start against another path, or against a store at the same path that is not the one recorded (a new drive
// put in the old one's place), is refused naming the command that moves it; the store recorded starts again.
func TestANodeIsHeldToTheStoreItLastUsed(t *testing.T) {
	t.Parallel()

	stateDir, store, other := t.TempDir(), t.TempDir(), t.TempDir()

	if _, err := boundStore(t, store, stateDir, t.TempDir()); err != nil {
		t.Fatalf("a first start: %v", err)
	}

	rec, ok, err := readStoreRecord(stateDir)
	if err != nil || !ok || rec.Store != store || rec.Proof != StoreProofFirstStart {
		t.Fatalf("the record after a first start: %+v, %v, %v", rec, ok, err)
	}

	if _, err := boundStore(t, store, stateDir, t.TempDir()); err != nil {
		t.Fatalf("a start on the store recorded: %v", err)
	}

	if _, err := boundStore(t, other, stateDir, t.TempDir()); !errors.Is(err, errStoreMoved) ||
		!strings.Contains(err.Error(), "tart-store accept") {
		t.Fatalf("a start on another store: %v; want it refused naming the accept", err)
	}

	// A COPY OF THE STORE AT ANOTHER PATH, ITS ID WITH IT: the store left may still run what it held.
	copyStoreID(t, store, other)

	if _, err := boundStore(t, other, stateDir, t.TempDir()); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a start on a copy of the store at another path: %v; want it refused", err)
	}

	// A NEW DRIVE AT THE OLD PATH: the same path, its id not the one recorded.
	if err := os.RemoveAll(filepath.Join(store, storeStateDir)); err != nil {
		t.Fatal(err)
	}

	if _, err := boundStore(t, store, stateDir, t.TempDir()); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a start on another store at the recorded path: %v; want it refused", err)
	}

	if _, err := makeStoreID(store); err != nil {
		t.Fatal(err)
	}

	if _, err := boundStore(t, store, stateDir, t.TempDir()); !errors.Is(err, errStoreMoved) {
		t.Fatalf("a start on a store whose id is another: %v; want it refused", err)
	}
}

// A FIRST START ON A CONFIGURED STORE PROVES THE DEFAULT ONE HOLDS NO GUEST (#1460): an upgrade and a store change
// made in one step would otherwise leave a guest running in ~/.tart unaccounted for. A base is no guest.
func TestAFirstStartOnAConfiguredStoreProvesTheDefaultOneHoldsNoGuest(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		vm      string
		refused bool
	}{
		"a lease's guest": {"billet-0123456789abcdef0123456789abcdef", true},
		"a probe":         {probePrefix + testOwner + "-abc", true},
		"a base":          {basePrefix + testOwner + "-abc-1", false},
		"another's VM":    {"macos-sequoia", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			defaultStore := t.TempDir()
			fakeVM(t, defaultStore, tc.vm)

			_, err := boundStore(t, t.TempDir(), t.TempDir(), defaultStore)
			if got := errors.Is(err, errStoreMoved); got != tc.refused {
				t.Fatalf("a first start beside a default store holding %s: %v; want refused %v", tc.vm, err,
					tc.refused)
			}
		})
	}
}

// ONE ACCOUNT RUNS ONE TART STORE (#1460): every billet of the account holding the same store shares its lock, one
// whose store is another is refused while any holds it, and once none does the account's store may change.
func TestOneAccountRunsOneTartStore(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), ".billet", "tart-store.lock")
	store, other := t.TempDir(), t.TempDir()

	first, err := boundStore(t, store, t.TempDir(), t.TempDir(), WithAccountLock(lock))
	if err != nil {
		t.Fatalf("the first: %v", err)
	}

	second, err := boundStore(t, store, t.TempDir(), t.TempDir(), WithAccountLock(lock))
	if err != nil {
		t.Fatalf("a second billet of the account on its store: %v", err)
	}

	if _, err := boundStore(t, other, t.TempDir(), t.TempDir(), WithAccountLock(lock)); err == nil ||
		!strings.Contains(err.Error(), "one account runs one tart store") {
		t.Fatalf("a billet of the account on another store: %v; want it refused", err)
	}

	for _, p := range []*Provider{first, second} {
		if err := p.accountHeld.Close(); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := boundStore(t, other, t.TempDir(), t.TempDir(), WithAccountLock(lock)); err != nil {
		t.Fatalf("another store once none of the account's runs: %v", err)
	}
}

// fakePS is a process table: the lines a ps prints, or a failure.
func fakePS(t *testing.T, lines string, fail bool) string {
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

// A NODE MOVES TO ANOTHER STORE ONLY ON PROOF NOTHING OF BILLET'S RUNS FROM THE ONE IT LEFT, and the record names
// which (#1460): the old store read by its id and holding no guest; where it cannot be read so, the host's whole
// process table showing no guest of billet's; and a table that cannot be read refuses.
func TestANodeMovesStoreOnlyOnProofNothingRunsFromTheOld(t *testing.T) {
	t.Parallel()

	start := func(t *testing.T) (stateDir, old string) {
		t.Helper()

		stateDir, old = t.TempDir(), t.TempDir()
		if _, err := boundStore(t, old, stateDir, t.TempDir()); err != nil {
			t.Fatal(err)
		}

		return stateDir, old
	}

	accept := func(t *testing.T, stateDir, store, ps string) (AcceptedStore, error) {
		t.Helper()

		return AcceptStore(t.Context(), testOwner, config.TartConfig{StorageDir: store}, stateDir,
			withStoreVolumes(func(string) (storeVolume, error) { return externalVolume(), nil }),
			withDefaultStore(t.TempDir()), withProcessTable(ps, asTart))
	}

	t.Run("the old store by its id", func(t *testing.T) {
		t.Parallel()

		stateDir, old := start(t)
		fakeVM(t, old, basePrefix+testOwner+"-abc-1")
		next := t.TempDir()

		got, err := accept(t, stateDir, next, fakePS(t, "", true))
		if err != nil || got.Record.Proof != StoreProofOldStoreID || got.Record.Store != next || got.Old != old {
			t.Fatalf("AcceptStore = %+v, %v; want %s proved by its id", got, err, old)
		}

		rec, _, err := readStoreRecord(stateDir)
		if err != nil || rec.Store != next || rec.Proof != StoreProofOldStoreID {
			t.Fatalf("the record: %+v, %v", rec, err)
		}

		if _, err := boundStore(t, next, stateDir, t.TempDir()); err != nil {
			t.Fatalf("a start on the store accepted: %v", err)
		}
	})

	t.Run("the old store holding a guest", func(t *testing.T) {
		t.Parallel()

		stateDir, old := start(t)
		fakeVM(t, old, "billet-0123456789abcdef0123456789abcdef")

		if _, err := accept(t, stateDir, t.TempDir(), fakePS(t, "", false)); err == nil ||
			!strings.Contains(err.Error(), "billet-0123456789abcdef0123456789abcdef") {
			t.Fatalf("an old store holding a guest: %v; want it refused naming the guest", err)
		}

		if rec, _, err := readStoreRecord(stateDir); err != nil || rec.Store != old {
			t.Fatalf("the record moved to %s (%v)", rec.Store, err)
		}
	})

	for name, tc := range map[string]struct {
		ps    string
		fail  bool
		proof string
	}{
		"no guest running":         {"  1 /sbin/launchd\n 99 tart run macos-sequoia --no-graphics\n", false, StoreProofNoGuest},
		"a lease's guest running":  {" 42 tart run billet-0123456789abcdef0123456789abcdef --no-graphics\n", false, ""},
		"a probe running":          {" 43 tart run " + probePrefix + testOwner + "-abc\n", false, ""},
		"a table that cannot read": {"", true, ""},
	} {
		t.Run("a new drive at the old path, "+name, func(t *testing.T) {
			t.Parallel()

			stateDir, old := start(t)

			// ANOTHER DRIVE IN THE OLD ONE'S PLACE: its id is not the one recorded.
			if err := os.RemoveAll(filepath.Join(old, storeStateDir)); err != nil {
				t.Fatal(err)
			}

			got, err := accept(t, stateDir, old, fakePS(t, tc.ps, tc.fail))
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

		stateDir, old := start(t)
		fakeVM(t, old, "billet-0123456789abcdef0123456789abcdef")

		got, err := accept(t, stateDir, old, fakePS(t, "", true))
		if err != nil || !got.Nothing {
			t.Fatalf("AcceptStore of the store recorded = %+v, %v; want nothing to accept", got, err)
		}
	})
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

	if _, err := boundStore(t, store, stateDir, t.TempDir()); err != nil {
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
