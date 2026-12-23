package hostauthority

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/retirement"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/wirecert"
)

// THE EXCLUSION BEFORE THE FIRST IDENTITY ACCESS, PROVED WHERE A NON-ROOT TEST
// CAN PROVE IT. The ownership hand-backs and the package's bootstrap need root
// and a real service account; the lifecycle job's container runs them. What
// this file holds to is the classification, the locks each mode takes and in
// which order, and the refusals: an absent directory a command may not create,
// a closed authority, metadata that contradicts itself.

// useRetirementRoot points the leaf at a directory the test owns and pins its
// platform to Linux, since the exclusion is Linux's.
func useRetirementRoot(t *testing.T) string {
	t.Helper()

	root := t.TempDir()

	oldRoot := retirement.Root
	retirement.Root = root

	oldPlatform := retirement.Platform
	retirement.Platform = "linux"

	t.Cleanup(func() {
		retirement.Root = oldRoot
		retirement.Platform = oldPlatform
	})

	return root
}

// locked reports whether path's flock is held by somebody else, by trying a
// non-blocking take on a fresh descriptor and releasing it at once.
func locked(t *testing.T, path string) bool {
	t.Helper()

	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false
		}

		t.Fatal(err)
	}

	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}

		return false
	}

	return true
}

func TestAFreshDirectoryIsCreatedUnderTheInitLockAndTheInnerLockTakenInsideIt(t *testing.T) {
	useRetirementRoot(t)

	parent := t.TempDir()
	dir := filepath.Join(parent, "server")

	// A command that creates nothing refuses a directory that is not there.
	if _, err := Open(t.Context(), dir, Intent{}); err == nil ||
		!strings.Contains(err.Error(), "creates nothing") {
		t.Fatalf("an absent directory must refuse a command that may not create it, got %v", err)
	}

	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the refusal must create nothing")
	}

	acc, err := Open(t.Context(), dir, Intent{Create: true, Wait: time.Second})
	if err != nil {
		t.Fatal(err)
	}

	if !acc.created {
		t.Fatal("the fresh branch must report that it created the directory")
	}

	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the directory must exist at 0700, got %v %v", info, err)
	}

	if !locked(t, retirement.InitLockPath(dir)) {
		t.Fatal("the init lock beside the directory must be held while the access is open")
	}

	if !locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("the inner lock inside the created directory must be held")
	}

	if acc.Account() != nil {
		t.Fatal("a fresh host has no recorded account")
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}

	if locked(t, retirement.InitLockPath(dir)) || locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("release must drop both locks")
	}
}

func TestTheLegacyPathTakesTheInnerLockAndExcludesASecondCommand(t *testing.T) {
	useRetirementRoot(t)

	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	acc, err := Open(t.Context(), dir, Intent{})
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := acc.Release(); err != nil {
			t.Error(err)
		}
	}()

	if acc.created || acc.Account() != nil {
		t.Fatal("an existing directory with no metadata is the legacy path: nothing created, no account")
	}

	if !locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("the legacy path must hold the inner lock")
	}

	if _, err := os.Lstat(retirement.GlobalLockPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the legacy path must not create the global lock")
	}

	// A second command on the same directory is told what holds the lock rather
	// than queued behind it: the operator command's non-blocking take.
	if _, err := Open(t.Context(), dir, Intent{}); err == nil ||
		!strings.Contains(err.Error(), "another billet is working on this deployment's certificate authority") {
		t.Fatalf("a held inner lock must refuse a second command by name, got %v", err)
	}

	// And the wirecert entry points that require the lock held refuse a nil one.
	if _, err := wirecert.RotateWith(nil, dir, "deadbeef"); err == nil {
		t.Fatal("RotateWith without a lock must refuse")
	}

	if err := wirecert.RetireWith(nil, dir, "deadbeef"); err == nil {
		t.Fatal("RetireWith without a lock must refuse")
	}
}

func TestAPreparedHostTakesTheGlobalLockFirstAndAClosedStatusRefuses(t *testing.T) {
	useRetirementRoot(t)

	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// An installer's publication, as far as a non-root test can make it: the
	// record and the global lock file (created by the test's own uid).
	acct := retirement.ServiceAccount{User: "billet", UID: os.Getuid(), Group: "billet", GID: os.Getgid()}
	if err := retirement.WriteServiceAccount(acct); err != nil {
		t.Fatal(err)
	}

	hold, err := retirement.Acquire(t.Context(), retirement.AcquireOptions{Privileged: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := hold.Release(); err != nil {
		t.Fatal(err)
	}

	acc, err := Open(t.Context(), dir, Intent{Wait: time.Second})
	if err != nil {
		t.Fatal(err)
	}

	if acc.Account() == nil || acc.Account().UID != os.Getuid() {
		t.Fatalf("a prepared host carries its recorded account, got %+v", acc.Account())
	}

	if !locked(t, retirement.GlobalLockPath()) || !locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("a prepared host holds the global lock and the inner lock together")
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}

	if locked(t, retirement.GlobalLockPath()) || locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("release must drop both")
	}

	// A closed authority refuses every ordinary command, naming its phase.
	if err := retirement.WriteStatus(retirement.PhaseArchived, retirement.VariantServerOnly, time.Now()); err != nil {
		t.Fatal(err)
	}

	var retiring retirement.ErrRetiring
	if _, err := Open(t.Context(), dir, Intent{Wait: time.Second}); !errors.As(err, &retiring) ||
		retiring.Phase != retirement.PhaseArchived {
		t.Fatalf("a closed status must refuse naming the phase, got %v", err)
	}

	if locked(t, retirement.GlobalLockPath()) {
		t.Fatal("a refused command must not leave the global lock held")
	}

	// `intent` is not closed: the retirement has stopped nothing yet.
	if err := retirement.WriteStatus(retirement.PhaseIntent, retirement.VariantServerOnly, time.Now()); err != nil {
		t.Fatal(err)
	}

	acc, err = Open(t.Context(), dir, Intent{Wait: time.Second})
	if err != nil {
		t.Fatalf("intent admits, got %v", err)
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestMetadataThatContradictsItselfRefusesRatherThanDowngrading(t *testing.T) {
	useRetirementRoot(t)

	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// A global lock file beside no record: an established exclusion whose
	// record is gone is damage, never the legacy path.
	hold, err := retirement.Acquire(t.Context(), retirement.AcquireOptions{Privileged: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := hold.Release(); err != nil {
		t.Fatal(err)
	}

	var damaged retirement.DamagedError
	if _, err := Open(t.Context(), dir, Intent{}); !errors.As(err, &damaged) {
		t.Fatalf("a lock without a record must refuse as damage, got %v", err)
	}

	if locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("a refused command holds nothing")
	}

	// The server's own path on such a host refuses the same way: it is not the
	// unprepared host the exemption is for.
	if _, err := ServerAccess(t.Context(), dir); !errors.As(err, &damaged) {
		t.Fatalf("the server's access must refuse damage too, got %v", err)
	}
}

func TestTheUnprivilegedServerOnAnUnpreparedHostHoldsOnlyTheInitLockWhereItCouldRecreate(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("the exemption is the unprivileged server's")
	}

	useRetirementRoot(t)

	parent := t.TempDir()
	dir := filepath.Join(parent, "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	acc, err := ServerAccess(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	// The parent is this test's, so the server COULD recreate the directory
	// there: the init lock beside it is held, and nothing else is.
	if !locked(t, retirement.InitLockPath(dir)) {
		t.Fatal("a server whose parent it can write holds the init lock while it reads")
	}

	if locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("the unprepared host's server takes no inner lock, as before")
	}

	if acc.Lock() != nil {
		t.Fatal("the exemption carries no inner lock")
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}

	if locked(t, retirement.InitLockPath(dir)) {
		t.Fatal("release drops the init lock")
	}

	// Where an installer prepared the host between the classification and the
	// acquisition, the server proceeds on the prepared path: global, then inner.
	acct := retirement.ServiceAccount{User: "billet", UID: os.Getuid(), Group: "billet", GID: os.Getgid()}
	if err := retirement.WriteServiceAccount(acct); err != nil {
		t.Fatal(err)
	}

	hold, err := retirement.Acquire(t.Context(), retirement.AcquireOptions{Privileged: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := hold.Release(); err != nil {
		t.Fatal(err)
	}

	acc, err = ServerAccess(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if acc.Lock() == nil || !locked(t, retirement.GlobalLockPath()) {
		t.Fatal("on a prepared host the server holds the global lock and the inner lock")
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestADarwinHostKeepsTheInnerLockAsItsWholeExclusion(t *testing.T) {
	root := useRetirementRoot(t)
	retirement.Platform = "darwin"

	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	acc, err := Open(t.Context(), dir, Intent{})
	if err != nil {
		t.Fatal(err)
	}

	if !locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("darwin takes the inner lock")
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Fatalf("darwin writes nothing under the state root, found %v", entries)
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestTheArtefactSetsAreTheProducersOwnNames(t *testing.T) {
	dir := "/var/lib/billet/server"

	names := func(set ArtefactSet) map[string]bool {
		targets, err := ArtefactTargets(dir, set)
		if err != nil {
			t.Fatal(err)
		}

		out := map[string]bool{}
		for _, target := range targets {
			out[target.Name] = target.Dir
		}

		return out
	}

	identity := names(IdentityArtefacts)
	for _, want := range []string{"deployment-id", "authority-created", "ca.lock", "ca", "ca/ca.crt", "ca/ca.key", "ca/ca-previous.crt", "ca/ca-previous.key"} {
		if _, ok := identity[want]; !ok {
			t.Errorf("the identity set must name %s; got %v", want, identity)
		}
	}

	if !identity["ca"] {
		t.Error("ca/ is the one directory in the identity set")
	}

	ledger := names(LedgerArtefacts)
	for _, want := range []string{"billet.db", "billet.db-wal", "billet.db-shm", "billet.lock"} {
		if _, ok := ledger[want]; !ok {
			t.Errorf("the ledger set must name %s; got %v", want, ledger)
		}
	}

	for name := range ledger {
		if strings.HasPrefix(name, "/") {
			t.Errorf("%s must be relative to the directory", name)
		}
	}
}

// AN IDLE STOP'S EXCLUSION LENDS ITS LOCK (#2256 part D): the stop's backup borrows the inner
// lock the exclusion holds, since a second take in the same process would be refused; it waits
// for no one, and its release drops the lock.
func TestAnIdleStopsExclusionLendsTheLockItHolds(t *testing.T) {
	useRetirementRoot(t)

	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	release, lock, err := HeldLock(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if lock == nil || !locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatalf("HeldLock lent %v without holding the inner lock", lock)
	}

	if _, _, err := HeldLock(t.Context(), dir); err == nil ||
		!strings.Contains(err.Error(), "another billet is working on this deployment's certificate authority") {
		t.Fatalf("a second idle stop's exclusion must be refused at once, got %v", err)
	}

	if err := release(); err != nil {
		t.Fatal(err)
	}

	if locked(t, wirecert.AuthorityLockPath(dir)) {
		t.Fatal("the release must drop the lock it lent")
	}
}

// A LOCK THIS PROCESS MAY NOT OPEN IS SAID SO: an unprivileged server on a host no installer
// prepared, its lock root's, takes no idle stop's exclusion, and the refusal is a permission's, not
// another command's hold.
func TestAnIdleStopsExclusionSaysALockItMayNotOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any lock")
	}

	useRetirementRoot(t)

	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	lock := wirecert.AuthorityLockPath(dir)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(lock, nil, 0o000); err != nil {
		t.Fatal(err)
	}

	if _, _, err := HeldLock(t.Context(), dir); !LockUnopenable(err) {
		t.Fatalf("a lock this process may not open: %v, want it said as unopenable", err)
	}

	// AND NEVER A HOLD: another command holding the lock is not unopenable.
	held := filepath.Join(t.TempDir(), "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}

	release, _, err := HeldLock(t.Context(), held)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})

	if _, _, err := HeldLock(t.Context(), held); err == nil || LockUnopenable(err) {
		t.Errorf("a lock another command holds: %v, want refused and not unopenable", err)
	}
}

// A command that changes the directory reads the fence under the locks (#2479): refused by
// the fence's own sentinel, holding nothing afterwards, while the fencing command gets in.
func TestAFencedDirectoryRefusesACommandThatWouldChangeIt(t *testing.T) {
	useRetirementRoot(t)

	dir := t.TempDir()
	lock := wirecert.AuthorityLockPath(dir)

	acc, err := Open(t.Context(), dir, Intent{})
	if err != nil {
		t.Fatalf("with no fence: %v", err)
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}

	if _, err := state.WriteMaintenanceFence(dir, "a test's upgrade"); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(t.Context(), dir, Intent{}); !errors.Is(err, state.ErrMaintenance) {
		t.Fatalf("under a fence: %v, want %v", err, state.ErrMaintenance)
	}

	if locked(t, lock) || Held(dir) {
		t.Fatal("the refused command still holds the directory")
	}

	acc, err = Open(t.Context(), dir, Intent{AcrossFence: true})
	if err != nil {
		t.Fatalf("across the fence: %v", err)
	}

	if !locked(t, lock) {
		t.Error("the fence was crossed without the lock")
	}

	if err := acc.Release(); err != nil {
		t.Fatal(err)
	}
}

// signalled is a context that says when somebody first waits on it.
type signalled struct {
	context.Context
	once    *sync.Once
	waiting chan struct{}
}

func (s signalled) Done() <-chan struct{} {
	s.once.Do(func() { close(s.waiting) })

	return s.Context.Done()
}

// THE FENCE IS READ AFTER THE LOCKS: a command that found none while it waited for them
// would go on to change a directory an upgrade is copying.
func TestAFencePutUpDuringTheWaitForTheLocksRefuses(t *testing.T) {
	useRetirementRoot(t)

	dir := t.TempDir()

	holder, err := Open(t.Context(), dir, Intent{})
	if err != nil {
		t.Fatal(err)
	}

	ctx := signalled{Context: t.Context(), once: &sync.Once{}, waiting: make(chan struct{})}
	answered := make(chan error, 1)

	go func() {
		acc, err := Open(ctx, dir, Intent{Wait: time.Minute})
		answered <- errors.Join(err, acc.Release())
	}()

	select {
	case <-ctx.waiting:
	case err := <-answered:
		t.Fatalf("the command answered without waiting for the lock: %v", err)
	}

	if _, err := state.WriteMaintenanceFence(dir, "a test's upgrade"); err != nil {
		t.Fatal(err)
	}

	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}

	if err := <-answered; !errors.Is(err, state.ErrMaintenance) {
		t.Fatalf("a command that waited past the fence: %v, want %v", err, state.ErrMaintenance)
	}
}

// AN UPGRADE'S PROBE IS A SERVER STARTED UNDER THE UPGRADE'S FENCE. A prepared host's is
// TestAPreparedHostsServerTakesTheExclusionUnderAFence.
func TestTheServerTakesTheExclusionUnderAFence(t *testing.T) {
	for _, platform := range []string{"linux", "darwin"} {
		t.Run(platform, func(t *testing.T) {
			useRetirementRoot(t)
			retirement.Platform = platform

			dir := t.TempDir()
			if _, err := state.WriteMaintenanceFence(dir, "a test's upgrade"); err != nil {
				t.Fatal(err)
			}

			acc, err := ServerAccess(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}

			if err := acc.Release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// WHO CROSSES A FENCE IS A CLOSED LIST: the commands that put one up, and those whose ledger
// open judges it. One added is a change an upgrade copies half done, and one lost is an
// upgrade's probe, or a resumed restore, that can never run.
func TestOnlyTheListedCommandsCrossAFence(t *testing.T) {
	want := map[string]int{
		"hostauthority/access.go Under": 1, "hostauthority/access.go ServerAccess": 3,
		"ops/host/check.go checkIntent": 1, "ops/host/localrecover.go runLocalRecover": 1,
		"ops/host/localrestore.go runLocalRestore": 1, "ops/host/hostledger.go ledgerIntent": 1,
		"ops/host/unitpaths.go backupPaths": 1,
	}
	got := map[string]int{}

	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}

			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}

			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}

				ast.Inspect(fn, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.KeyValueExpr:
						if key, ok := n.Key.(*ast.Ident); ok && key.Name == "AcrossFence" {
							if v, ok := n.Value.(*ast.Ident); !ok || v.Name != "true" {
								t.Errorf("%s: %s says AcrossFence other than as true", path, fn.Name.Name)
							}

							got[strings.TrimPrefix(filepath.ToSlash(path), "../")+" "+fn.Name.Name]++
						}
					case *ast.AssignStmt:
						for _, l := range n.Lhs {
							if sel, ok := l.(*ast.SelectorExpr); ok && sel.Sel.Name == "AcrossFence" {
								t.Errorf("%s: %s sets AcrossFence outside its literal", path, fn.Name.Name)
							}
						}
					}

					return true
				})
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	if !maps.Equal(got, want) {
		t.Errorf("the fence is crossed by %v, want %v", got, want)
	}
}
