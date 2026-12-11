package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinpool"
)

// abandonStore is the site's store as an abandon asks it: what prefix it listed.
type abandonStore struct{ listed []string }

func (s *abandonStore) ResolveGeneration(context.Context, string, string) (string, error) {
	return "", nil
}
func (s *abandonStore) CloneRoot(context.Context, string, string, config.ByteSize) (string, error) {
	return "", nil
}
func (s *abandonStore) KernelFor(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}
func (s *abandonStore) GenerationGone(error) bool                                    { return false }
func (s *abandonStore) CreateOrigin(context.Context, string, string) (string, error) { return "", nil }
func (s *abandonStore) MapOrigin(context.Context, string, string) (*ceph.OriginDevice, error) {
	return nil, errors.New("no map")
}
func (s *abandonStore) ReleaseOrigin(context.Context, string) error { return nil }
func (s *abandonStore) Origins(_ context.Context, prefix string) ([]string, error) {
	s.listed = append(s.listed, prefix)

	return nil, nil
}
func (s *abandonStore) DiscardRoot(context.Context, string) error                  { return nil }
func (s *abandonStore) PurgeTrash(context.Context) (int, error)                    { return 0, nil }
func (s *abandonStore) RemoveRootGeneration(context.Context, string, string) error { return nil }
func (s *abandonStore) StoreID(context.Context) (string, error)                    { return "", nil }

// AN ABANDON PROVES BOTH CONFIGURED DEVICES GONE AND LISTS THE NODE'S OWN ORIGINS (#1579):
// a configured device that is something other than a gone drive stops it, whichever of
// the two it is, and a node whose devices are gone lists the origins under its own prefix.
func TestAnAbandonAsksBothDevicesAndTheNodesOwnPrefix(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("the drive's proof reads the kernel's block class, which only Linux has")
	}

	const deployment = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	dir := t.TempDir()
	absent := filepath.Join(dir, "by-partlabel-gone")
	plain := filepath.Join(dir, "a-file")

	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	noPool := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return nil, errors.New("device-mapper: table ioctl on " + args[len(args)-1] + " failed: No such device or address")
	}

	cfgFor := func() *config.Config {
		return &config.Config{Node: &config.NodeConfig{Name: "node-7", StateDir: t.TempDir(),
			Provider: config.ProviderFirecracker}}
	}

	for name, rp := range map[string]*config.RootPoolConfig{
		"metadata": {Metadata: plain, Data: absent},
		"data":     {Metadata: absent, Data: plain},
	} {
		store := &abandonStore{}
		cfg := cfgFor()

		_, err := abandonRootPool(t.Context(), cfg, rp, deployment, store, noPool)
		if err == nil || errors.Is(err, thinpool.ErrNotGone) || len(store.listed) != 0 {
			t.Fatalf("a %s device that is a plain file answered %v and listed %v, want could-not-tell", name, err,
				store.listed)
		}
	}

	store := &abandonStore{}
	cfg := cfgFor()

	if _, err := abandonRootPool(t.Context(), cfg, &config.RootPoolConfig{Metadata: absent, Data: absent}, deployment,
		store, noPool); err != nil {
		t.Fatalf("devices gone: %v", err)
	}

	if want := ceph.OriginPrefixFor(deployment, "node-7"); len(store.listed) != 1 || store.listed[0] != want {
		t.Fatalf("listed %v, want the node's own prefix %s", store.listed, want)
	}
}
