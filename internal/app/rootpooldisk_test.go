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

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

const poolTestFSID = "0123abcd-0123-4567-89ab-0123456789ab"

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

// holdPoolLock takes the pool's volume lock as another process would, for the test's length.
func holdPoolLock(t *testing.T, dir string) {
	t.Helper()

	f, err := os.OpenFile(filepath.Join(dir, "thin-volumes.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
}

func trashed(ran []string, name string) bool {
	return slices.ContainsFunc(ran, func(line string) bool {
		return strings.Contains(line, "trash mv") && strings.Contains(line, name)
	})
}

// A POOL NODE DISCARDS EACH ROOT DISK WHERE ITS JAIL RECORDED IT WAS MADE (#707), and a
// disk made in the store goes there without waiting on the pool's lock, which a purge
// holds across a discard a worn drive stalls.
//
// NOT PARALLEL: it writes an executable and runs it.
func TestAPoolNodeDiscardsWhereEachRootDiskWasMade(t *testing.T) {
	const name = "billet-0123456789abcdef0123456789abcdef"

	store := "ceph:" + poolTestFSID + "/billet-cache"

	t.Run("a store's disk goes to the store, never waiting on the pool", func(t *testing.T) {
		disk, dir, ran := poolDiskUnderTest(t)
		holdPoolLock(t, dir)

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		if err := disk.DiscardRootRecorded(ctx, name, store); err != nil {
			t.Fatalf("DiscardRootRecorded of a store's disk with the pool locked = %v", err)
		}

		if !trashed(ran(), name) {
			t.Fatalf("the store was never asked to discard %s: %v", name, ran())
		}
	})

	t.Run("a pool's disk never reaches the store", func(t *testing.T) {
		disk, _, ran := poolDiskUnderTest(t)

		if err := disk.DiscardRootRecorded(t.Context(), name, thinroot.RootStore); err != nil {
			t.Fatalf("DiscardRootRecorded of a pool's disk the registry no longer holds = %v", err)
		}

		if trashed(ran(), name) {
			t.Fatalf("a pool's disk was discarded in the store: %v", ran())
		}
	})

	t.Run("a store's disk the pool also holds waits for the pool", func(t *testing.T) {
		disk, dir, ran := poolDiskUnderTest(t)

		reg, err := thinpool.OpenRegistry(dir)
		if err != nil {
			t.Fatal(err)
		}

		if err := reg.RecordOrigin("billet-origin-test-g1", "ubuntu@g1"); err != nil {
			t.Fatal(err)
		}

		if _, err := reg.Reserve(name, "billet-origin-test-g1"); err != nil {
			t.Fatal(err)
		}

		holdPoolLock(t, dir)

		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()

		if err := disk.DiscardRootRecorded(ctx, name, store); err == nil {
			t.Fatal("a store's disk the pool also holds was discarded without the pool's lock")
		}

		if trashed(ran(), name) {
			t.Fatalf("a disk the pool holds was discarded in the store past the pool: %v", ran())
		}
	})

	t.Run("another store's disk is not discarded here", func(t *testing.T) {
		disk, _, ran := poolDiskUnderTest(t)

		if err := disk.DiscardRootRecorded(t.Context(), name, "ceph:ffffffff-0123-4567-89ab-0123456789ab/billet-cache"); err == nil {
			t.Fatal("a disk recorded in another store was discarded here")
		}

		if trashed(ran(), name) {
			t.Fatalf("a disk recorded in another store was discarded in this one: %v", ran())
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

// A POOL NODE'S DISK HAS EVERY CAPABILITY THE PROVIDER ASKS ITS DISK FOR (#707): each
// interface the firecracker package asserts its disk to, read from its source, including
// the unexported ones no assertion here can name. A capability the composite dropped (its
// pool-full stop, LostWrites, or its purge, PurgeTrash) would otherwise be one the node
// silently goes without.
func TestAPoolNodesDiskHasEveryCapabilityTheProviderAsksFor(t *testing.T) {
	t.Parallel()

	interfaces, onProvider, onLaunch := providerDiskAssertions(t)
	if len(onProvider) < 10 || len(onLaunch) < 3 {
		t.Fatalf("found %v asserted on the provider's disk and %v on a launch's, fewer than it asks for today",
			onProvider, onLaunch)
	}

	has := func(disk reflect.Type, what string, names []string, except ...string) {
		for _, name := range names {
			methods, ok := interfaces[name]
			if !ok {
				t.Errorf("the provider asserts a disk to %s, which the package declares as no interface", name)

				continue
			}

			if slices.Contains(except, name) {
				continue
			}

			for _, m := range append(slices.Clone(interfaces["RootDisk"]), methods...) {
				if _, ok := disk.MethodByName(m); !ok {
					t.Errorf("%s has no %s, so it is not the %s the provider asks for", what, m, name)
				}
			}
		}
	}

	has(reflect.TypeFor[poolRootDisk](), "a pool node's disk", onProvider)

	// A LAUNCH'S DISK, chosen by RootDiskFor: a job's never boots a completion root (rootUseOf
	// gives that the store's), and the store's makes its clone only where it names, which a
	// disk without RecordingRootDisk does.
	has(reflect.TypeFor[*thinroot.Disk](), "a job's root disk on a pool node", onLaunch, "completionRootResolver")
	has(reflect.TypeFor[cephRootDisk](), "the store's root disk on a pool node", onLaunch, "RecordingRootDisk")
}

// providerDiskAssertions reads the firecracker package's source: every interface it
// declares, by its methods; the interfaces it asserts the provider's disk to (`p.disk`); and
// those it asserts a launch's chosen disk to (a variable `disk`).
func providerDiskAssertions(t *testing.T) (map[string][]string, []string, []string) {
	t.Helper()

	dir := filepath.Join("..", "provider", "firecracker")
	fset := token.NewFileSet()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	interfaces := map[string][]string{}
	seen := map[string]bool{}

	var onProvider, onLaunch []string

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
					for _, f := range it.Methods.List {
						for _, name := range f.Names {
							interfaces[n.Name.Name] = append(interfaces[n.Name.Name], name.Name)
						}
					}
				}
			case *ast.TypeAssertExpr:
				id, ok := n.Type.(*ast.Ident)
				if !ok {
					return true
				}

				switch x := n.X.(type) {
				case *ast.SelectorExpr:
					if x.Sel.Name == "disk" && !seen["p "+id.Name] {
						seen["p "+id.Name] = true
						onProvider = append(onProvider, id.Name)
					}
				case *ast.Ident:
					if x.Name == "disk" && !seen["l "+id.Name] {
						seen["l "+id.Name] = true
						onLaunch = append(onLaunch, id.Name)
					}
				}
			}

			return true
		})
	}

	slices.Sort(onProvider)
	slices.Sort(onLaunch)

	return interfaces, onProvider, onLaunch
}
