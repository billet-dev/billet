package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/thinpool"
)

// A NODE NEVER STARTS WITHOUT A POOL ITS REGISTRY STILL RECORDS ROOT DISKS OR ORIGINS ON
// (#1573): a volume only the pool's purge removes, or an origin (a clone in the store) only
// its reclaim releases, refuses the node's provider before anything of it is recorded, and
// so does a registry that cannot be read. A node with no registry, or one configured with
// its pool, is not refused for it.
func TestANodeIsNotStartedWithoutAPoolItsRegistryRecordsOn(t *testing.T) {
	t.Parallel()

	nodeWithout := func(stateDir string, pool bool) *config.Config {
		cfg := &config.Config{Node: &config.NodeConfig{
			Name: "epyc-1", Provider: config.ProviderFirecracker, StateDir: stateDir,
			Firecracker: &config.FirecrackerConfig{ChrootBase: filepath.Join(stateDir, "jails")},
		}}
		if pool {
			cfg.Node.Firecracker.RootPool = &config.RootPoolConfig{Metadata: "/dev/disk/by-partlabel/billet-thin-metadata",
				Data: "/dev/disk/by-partlabel/billet-thin-data"}
		}

		return cfg
	}

	recorded := func(t *testing.T, volume bool) string {
		t.Helper()

		dir := t.TempDir()

		reg, err := thinpool.OpenRegistry(dir)
		if err != nil {
			t.Fatal(err)
		}

		if err := reg.RecordOrigin("billet-origin-a-g1", "ubuntu@g1"); err != nil {
			t.Fatal(err)
		}

		if volume {
			if _, err := reg.Reserve("billet-0123456789abcdef0123456789abcdef", "billet-origin-a-g1"); err != nil {
				t.Fatal(err)
			}
		}

		return dir
	}

	unreadable := t.TempDir()
	if err := os.WriteFile(filepath.Join(unreadable, "thin-volumes.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// AN ORIGIN KEPT FOR ANOTHER STORE (#1503), which the registry no longer names, and a record
	// of them that cannot be read.
	stores := func(record string) string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "thin-origin-stores.json"), []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}

		return dir
	}

	for _, c := range []struct {
		name, dir, want string
	}{
		{"a root disk and its origin", recorded(t, true), "still records 1 root disk(s) and 1 origin(s)"},
		{"an origin alone", recorded(t, false), "still records 0 root disk(s) and 1 origin(s)"},
		{"a registry that cannot be read", unreadable, "could not be told"},
		{"an origin kept for another store", stores(`{"origins":[{"name":"billet-origin-a-g0","generation":` +
			`"ubuntu@g0","store":"ceph:other/billet-cache"}]}`), "still records 0 root disk(s) and 1 origin(s)"},
		{"a record of origins' stores that cannot be read", stores("{"), "still owes origins a release could not be told"},
	} {
		before := entries(t, c.dir)

		_, err := nodeProvider(t.Context(), nodeWithout(c.dir, false), jailRootDeployment, false)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: nodeProvider without its pool = %v, want a refusal saying %q", c.name, err, c.want)
		}

		if after := entries(t, c.dir); !slices.Equal(before, after) {
			t.Errorf("%s: the refusal recorded %v beside %v", c.name, after, before)
		}
	}

	// NOT REFUSED FOR THE POOL: a node with no registry goes on to its jails, and one
	// configured with its pool to its store.
	if _, err := nodeProvider(t.Context(), nodeWithout(t.TempDir(), false), jailRootDeployment, false); err != nil &&
		strings.Contains(err.Error(), "root_pool") {
		t.Errorf("a node with no registry was refused for its pool: %v", err)
	}

	// AND WHATEVER THE NODE'S PROVIDER: one moved off Firecracker leaves the pool's records
	// as surely.
	docker := &config.Config{Node: &config.NodeConfig{Name: "epyc-1", Provider: config.ProviderDocker,
		StateDir: recorded(t, true)}}
	if _, err := nodeProvider(t.Context(), docker, jailRootDeployment, false); err == nil ||
		!strings.Contains(err.Error(), "still records 1 root disk(s)") {
		t.Errorf("a Docker node over a pool's records = %v, want the refusal", err)
	}

	if _, err := nodeProvider(t.Context(), nodeWithout(recorded(t, true), true), jailRootDeployment, false); err == nil ||
		!strings.Contains(err.Error(), "node.ceph is missing") {
		t.Errorf("a node configured with its pool = %v, want it to go on to its store", err)
	}
}

// entries is the names a directory holds.
func entries(t *testing.T, dir string) []string {
	t.Helper()

	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(list))
	for _, e := range list {
		names = append(names, e.Name())
	}

	return names
}
