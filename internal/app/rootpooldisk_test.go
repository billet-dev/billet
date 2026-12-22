package app

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinpool"
	"github.com/billet-dev/billet/internal/thinroot"
)

const (
	poolTestFSID = "0123abcd-0123-4567-89ab-0123456789ab"
	poolTestRoot = "billet-0123456789abcdef0123456789abcdef"
)

// poolDiskUnderTest is a pool node's composite over a real registry in a temporary
// directory, a pool whose every command fails, and an rbd that records its argv.
func poolDiskUnderTest(t *testing.T) (poolRootDisk, string, func() []string) {
	t.Helper()

	dir := t.TempDir()
	rbd := filepath.Join(t.TempDir(), "rbd")
	log := filepath.Join(t.TempDir(), "rbd.log")

	script := `#!/bin/sh
echo "$*" >> ` + log + `
case "$*" in
*"mon dump"*) echo '{"fsid":"` + poolTestFSID + `","mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"127.0.0.1:3300"}]}}]}' ;;
*"device list"*) echo '[]' ;;
*fsid*) echo ` + poolTestFSID + ` ;;
*) exit 0 ;;
esac
`
	if err := forkSafeWriteFile(rbd, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	client, err := ceph.New(config.CephConfig{User: "site", ImagePool: "billet-images", CachePool: "billet-cache"},
		ceph.WithBinary(rbd), ceph.WithCephBinary(rbd))
	if err != nil {
		t.Fatal(err)
	}

	pool, err := thinpool.New(thinpool.PoolName, "/dev/fake-meta", "/dev/fake-data",
		func(context.Context, string, ...string) ([]byte, error) {
			return nil, errors.New("no pool in this test")
		})
	if err != nil {
		t.Fatal(err)
	}

	thin, err := thinroot.New(slog.New(slog.DiscardHandler), client, pool, dir, "billet-origin-test", 85)
	if err != nil {
		t.Fatal(err)
	}

	ran := func() []string {
		raw, err := os.ReadFile(log)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		if err != nil {
			t.Fatal(err)
		}

		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}

	return poolRootDisk{thin: thin, store: cephRootDisk{client}}, dir, ran
}

// holdPoolLock takes the pool's volume lock as another process would, until the release it
// answers or the test's end.
func holdPoolLock(t *testing.T, dir string) func() {
	t.Helper()

	f, err := os.OpenFile(filepath.Join(dir, "thin-volumes.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	release := func() { _ = f.Close() }
	t.Cleanup(release)

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	return release
}

// recordVolume records the test's root disk as a volume in the pool's registry in dir.
func recordVolume(t *testing.T, dir string) {
	t.Helper()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := reg.RecordOrigin("billet-origin-test-g1", "ubuntu@g1"); err != nil {
		t.Fatal(err)
	}

	if _, err := reg.Reserve(poolTestRoot, "billet-origin-test-g1"); err != nil {
		t.Fatal(err)
	}
}

// volumeDiscarded says whether the registry in dir marks the test's root disk discarded.
func volumeDiscarded(t *testing.T, dir string) bool {
	t.Helper()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	v, ok := reg.Lookup(poolTestRoot)

	return ok && v.Discarded
}

func trashed(ran []string) bool {
	return slices.ContainsFunc(ran, func(line string) bool {
		return strings.Contains(line, "trash mv") && strings.Contains(line, poolTestRoot)
	})
}

// A POOL NODE DISCARDS EACH ROOT DISK WHERE ITS JAIL RECORDED IT WAS MADE (#707), and a
// disk made in the store goes there without waiting on the pool's lock, which a purge
// holds across a discard a worn drive stalls.
//
// NOT PARALLEL: it writes an executable and runs it.
func TestAPoolNodeDiscardsWhereEachRootDiskWasMade(t *testing.T) {
	const name = poolTestRoot

	store := "ceph:" + poolTestFSID + "/billet-cache"

	t.Run("a store's disk goes to the store, never waiting on the pool", func(t *testing.T) {
		disk, dir, ran := poolDiskUnderTest(t)
		holdPoolLock(t, dir)

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		if err := disk.DiscardRootRecorded(ctx, name, store); err != nil {
			t.Fatalf("DiscardRootRecorded of a store's disk with the pool locked = %v", err)
		}

		if !trashed(ran()) {
			t.Fatalf("the store was never asked to discard %s: %v", name, ran())
		}
	})

	t.Run("a pool's disk never reaches the store", func(t *testing.T) {
		disk, _, ran := poolDiskUnderTest(t)

		if err := disk.DiscardRootRecorded(t.Context(), name, thinroot.RootStore); err != nil {
			t.Fatalf("DiscardRootRecorded of a pool's disk the registry no longer holds = %v", err)
		}

		if trashed(ran()) {
			t.Fatalf("a pool's disk was discarded in the store: %v", ran())
		}
	})

	t.Run("a store's disk the pool also holds waits for the pool, then goes to both", func(t *testing.T) {
		disk, dir, ran := poolDiskUnderTest(t)
		recordVolume(t, dir)
		release := holdPoolLock(t, dir)

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()

		if err := disk.DiscardRootRecorded(ctx, name, store); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a store's disk the pool also holds, with the pool locked = %v, want a wait for the lock", err)
		}

		if trashed(ran()) || volumeDiscarded(t, dir) {
			t.Fatalf("a disk the pool holds was discarded past the pool's lock: %v", ran())
		}

		release()

		if err := disk.DiscardRootRecorded(t.Context(), name, store); err != nil {
			t.Fatalf("the same discard once the pool's lock is free = %v", err)
		}

		disk.thin.WaitPurges()

		if !trashed(ran()) {
			t.Errorf("the store's clone of a disk the pool also holds was never discarded: %v", ran())
		}
	})

	t.Run("a store's disk whose pool registry cannot be read waits for the pool", func(t *testing.T) {
		disk, dir, ran := poolDiskUnderTest(t)

		if err := os.WriteFile(filepath.Join(dir, "thin-volumes.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := disk.DiscardRootRecorded(t.Context(), name, store); err == nil ||
			!strings.Contains(err.Error(), "volume registry") {
			t.Fatalf("a store's disk over an unreadable registry = %v, want the registry's error", err)
		}

		if trashed(ran()) {
			t.Fatalf("a disk was discarded in the store though whether the pool holds it could not be told: %v",
				ran())
		}
	})

	t.Run("another store's disk is not discarded here", func(t *testing.T) {
		disk, _, ran := poolDiskUnderTest(t)

		err := disk.DiscardRootRecorded(t.Context(), name, "ceph:ffffffff-0123-4567-89ab-0123456789ab/billet-cache")
		if err == nil || !strings.Contains(err.Error(), "was made in") {
			t.Fatalf("a disk recorded in another store = %v, want it refused as made elsewhere", err)
		}

		if trashed(ran()) {
			t.Fatalf("a disk recorded in another store was discarded in this one: %v", ran())
		}
	})

	t.Run("a disk with no record is the pool's to judge", func(t *testing.T) {
		disk, dir, ran := poolDiskUnderTest(t)
		recordVolume(t, dir)

		if err := disk.DiscardRoot(t.Context(), name); err != nil {
			t.Fatalf("DiscardRoot of a volume the pool holds = %v", err)
		}

		disk.thin.WaitPurges()

		if !volumeDiscarded(t, dir) || trashed(ran()) {
			t.Fatalf("a volume with no record was not marked on the pool alone (store: %v)", ran())
		}
	})

	t.Run("a pool's record holds, and the store's is asked of the store", func(t *testing.T) {
		disk, _, _ := poolDiskUnderTest(t)

		if err := disk.RootStoreHolds(t.Context(), name, thinroot.RootStore); err != nil {
			t.Errorf("RootStoreHolds of a pool's record = %v", err)
		}

		if err := disk.RootStoreHolds(t.Context(), name, store); err != nil {
			t.Errorf("RootStoreHolds of this store's record = %v", err)
		}

		if id, err := disk.RootStoreID(t.Context()); err != nil || id != store {
			t.Errorf("RootStoreID = %q, %v, want the store's %q", id, err, store)
		}
	})

	t.Run("a launch is routed by its use", func(t *testing.T) {
		disk, _, _ := poolDiskUnderTest(t)

		if got := disk.RootDiskFor(firecracker.RootForJob); got != firecracker.RootDisk(disk.thin) {
			t.Errorf("a job's root disk is %T, want the pool's", got)
		}

		if got, ok := disk.RootDiskFor(firecracker.RootForStore).(cephRootDisk); !ok || got != disk.store {
			t.Errorf("a store's root disk is %T, want the store's", disk.RootDiskFor(firecracker.RootForStore))
		}

		if got, ok := disk.RootDiskFor(firecracker.RootUse(7)).(cephRootDisk); !ok || got != disk.store {
			t.Error("a use the composite does not know is not given the store's disk")
		}
	})
}

// A POOL NODE IS HANDED THE COMPOSITE (#707): nodeProvider passes PoolRootDisk to
// firecracker.New, never the pool's disk alone, which is a RootDisk too and would compile.
func TestAPoolNodeIsHandedTheComposite(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "rootpool.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	var news, composites int

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "nodeProvider" {
			continue
		}

		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "New" || len(call.Args) < 3 {
				return true
			}

			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "firecracker" {
				return true
			}

			news++

			if disk, ok := call.Args[2].(*ast.CallExpr); ok {
				if id, ok := disk.Fun.(*ast.Ident); ok && id.Name == "PoolRootDisk" {
					composites++
				}
			}

			return true
		})
	}

	if news != 1 || composites != 1 {
		t.Fatalf("nodeProvider calls firecracker.New %d times, %d of them with PoolRootDisk; want one, with it",
			news, composites)
	}
}

// A POOL NODE'S DISK HAS EVERY CAPABILITY THE PROVIDER ASKS ITS DISK FOR (#707): each
// interface the firecracker package asserts its disk to, read from its source, including
// the unexported ones no assertion here can name. A capability the composite dropped (its
// pool-full stop, LostWrites, or its purge, PurgeTrash) would otherwise be one the node
// silently goes without.
func TestAPoolNodesDiskHasEveryCapabilityTheProviderAsksFor(t *testing.T) {
	t.Parallel()

	interfaces, onProvider, onLaunch := providerDiskAssertions(t)
	if len(onProvider) < 10 || len(onLaunch) < 4 {
		t.Fatalf("found %v asserted on the provider's disk and %v on a launch's, fewer than it asks for today",
			onProvider, onLaunch)
	}

	has := func(disk reflect.Type, what string, names []string, except ...string) {
		for _, name := range append([]string{"RootDisk"}, names...) {
			methods, ok := interfaces[name]
			if !ok {
				t.Errorf("the provider asserts a disk to %s, which the package declares as no interface", name)

				continue
			}

			if slices.Contains(except, name) {
				continue
			}

			for _, m := range methods {
				got, ok := disk.MethodByName(m.name)

				switch {
				case !ok:
					t.Errorf("%s has no %s, so it is not the %s the provider asks for", what, m.name, name)
				case got.Type.NumIn()-1 != m.in || got.Type.NumOut() != m.out:
					t.Errorf("%s's %s takes %d and answers %d, and the %s the provider asks for takes %d and "+
						"answers %d", what, m.name, got.Type.NumIn()-1, got.Type.NumOut(), name, m.in, m.out)
				}
			}
		}
	}

	has(reflect.TypeFor[poolRootDisk](), "a pool node's disk", onProvider)

	// A LAUNCH'S DISK, chosen by RootDiskFor: a job's never boots a completion root,
	// restores a golden or resumes a suspension (rootUseOf gives each the store's, #514), and
	// the store's makes its clone only where it names, which a disk without RecordingRootDisk
	// does. A job's root on the pool is never held either: nothing of it is written back to
	// the store (#1554). Nor is a generation's size read from it: a golden build's root is the store's
	// (#516 stage 4c).
	has(reflect.TypeFor[*thinroot.Disk](), "a job's root disk on a pool node", onLaunch, "completionRootResolver",
		"GoldenRootDisk", "HeldRootDisk", "WorkspaceSuspensions", "generationSizer", "storeBinder")
	has(reflect.TypeFor[cephRootDisk](), "the store's root disk on a pool node", onLaunch, "RecordingRootDisk")
}

// diskMethod is one method an interface of the provider's declares, by its name and how
// many parameters and results it has.
type diskMethod struct {
	name    string
	in, out int
}

// providerDiskAssertions reads the firecracker package's source: every interface it
// declares, by its methods, embedded interfaces expanded; the interfaces it asserts the
// provider's disk to (`p.disk`); and those it asserts a launch's chosen disk to (a variable
// `disk`, or what `launchDisk` answers). An assertion to anything but a named interface of
// the package fails the test, since this could not judge it.
func providerDiskAssertions(t *testing.T) (map[string][]diskMethod, []string, []string) {
	t.Helper()

	dir := filepath.Join("..", "provider", "firecracker")
	fset := token.NewFileSet()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	declared := map[string]*ast.InterfaceType{}
	seen := map[string]bool{}

	var onProvider, onLaunch []string

	add := func(list *[]string, key string, n *ast.TypeAssertExpr) {
		id, ok := n.Type.(*ast.Ident)
		if !ok {
			t.Errorf("%s: a disk asserted to %T, which this test cannot judge", fset.Position(n.Pos()), n.Type)

			return
		}

		if !seen[key+id.Name] {
			seen[key+id.Name] = true
			*list = append(*list, id.Name)
		}
	}

	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}

		file, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}

		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.TypeSpec:
				if it, ok := n.Type.(*ast.InterfaceType); ok {
					declared[n.Name.Name] = it
				}
			case *ast.TypeAssertExpr:
				switch x := n.X.(type) {
				case *ast.SelectorExpr:
					if x.Sel.Name == "disk" {
						add(&onProvider, "p ", n)
					}
				case *ast.Ident:
					if x.Name == "disk" {
						add(&onLaunch, "l ", n)
					}
				case *ast.CallExpr:
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "launchDisk" {
						add(&onLaunch, "l ", n)
					}
				}
			}

			return true
		})
	}

	interfaces := map[string][]diskMethod{}

	var methodsOf func(name string, depth int) []diskMethod

	methodsOf = func(name string, depth int) []diskMethod {
		it, ok := declared[name]
		if !ok || depth > 8 {
			return nil
		}

		var out []diskMethod

		for _, f := range it.Methods.List {
			fn, ok := f.Type.(*ast.FuncType)
			if !ok {
				embedded, ok := f.Type.(*ast.Ident)
				if !ok || declared[embedded.Name] == nil {
					t.Errorf("%s embeds %T, which this test cannot expand", name, f.Type)

					continue
				}

				out = append(out, methodsOf(embedded.Name, depth+1)...)

				continue
			}

			for _, n := range f.Names {
				out = append(out, diskMethod{name: n.Name, in: fieldCount(fn.Params), out: fieldCount(fn.Results)})
			}
		}

		return out
	}

	for name := range declared {
		interfaces[name] = methodsOf(name, 0)
	}

	slices.Sort(onProvider)
	slices.Sort(onLaunch)

	return interfaces, onProvider, onLaunch
}

// fieldCount is how many parameters or results a field list declares.
func fieldCount(list *ast.FieldList) int {
	if list == nil {
		return 0
	}

	n := 0
	for _, f := range list.List {
		n += max(1, len(f.Names))
	}

	return n
}

// A LOST HOST'S ROOT IS THE STORE'S TO JUDGE ON A POOL NODE TOO (#2336): an answer without asking it would be recorded
// as the disk's proof.
func TestAPoolNodeAsksTheStoreForALostRoot(t *testing.T) {
	t.Parallel()

	d, _, _ := poolDiskUnderTest(t)

	compute := strings.Repeat("b", 32)

	for _, bad := range []struct{ compute, deployment, generation, want string }{
		{"../x", "dep", compute, "does not name a compute whose root disk is discarded"},
		{compute, " ", compute, "for the deployment that made it"},
		{compute, "dep", "g@1", "does not name a suspension's generation"},
	} {
		if err := d.DiscardLostRoot(t.Context(), bad.compute, bad.deployment, []string{bad.generation}); err == nil ||
			!strings.Contains(err.Error(), bad.want) {
			t.Errorf("a lost root's discard of %+v = %v, want the store's own refusal", bad, err)
		}
	}
}
