package firecracker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
)

func (d *fakeDisk) DiscardLostRoot(_ context.Context, compute, deployment string, generations []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.lostRoots = append(d.lostRoots, compute+" "+deployment+" "+strings.Join(generations, ","))

	return nil
}

// A ROOT THIS HOST STILL HOLDS IS ITS OWN TEARDOWN'S (#2336): a host that came back, or never went, never discards the
// disk of a compute whose jail it holds on another's word; any other is its store's to judge, for this deployment.
func TestALostRootThisHostHoldsIsNotDiscarded(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchSpec(t, aBrowserGoldenBuild())

	held, ok := provider.LeaseOf(theInstance)
	if !ok {
		t.Fatalf("%s names no lease", theInstance)
	}

	if err := h.p.DiscardLostRoot(t.Context(), held, nil); err == nil || !strings.Contains(err.Error(), "this node holds "+held) {
		t.Errorf("the root of a compute this host holds = %v, want it refused", err)
	}

	if err := h.p.DiscardLostRoot(t.Context(), "../x", nil); err == nil {
		t.Error("a compute that is no lease was discarded")
	}

	gone, gen := strings.Repeat("b", 32), strings.Repeat("d", 32)
	if err := h.p.DiscardLostRoot(t.Context(), gone, []string{gen}); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()

	if want := []string{gone + " " + h.p.owner + " " + gen}; !slices.Equal(h.disk.lostRoots, want) {
		t.Errorf("the store was asked for %v, want %v", h.disk.lostRoots, want)
	}
}

// A HOST THAT CANNOT SAY WHETHER IT HOLDS A COMPUTE DISCARDS NOTHING OF IT (#2336).
func TestALostRootIsNotDiscardedWhereTheJailsCannotBeRead(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	h.p.cfg.ChrootBase = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(h.p.cfg.ChrootBase, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.p.DiscardLostRoot(t.Context(), strings.Repeat("b", 32), nil); err == nil ||
		!strings.Contains(err.Error(), "could not tell whether this node holds") {
		t.Errorf("with its jails unread the discard = %v, want could-not-tell", err)
	}

	h.disk.mu.Lock()
	defer h.disk.mu.Unlock()

	if len(h.disk.lostRoots) != 0 {
		t.Errorf("the store was asked for %v", h.disk.lostRoots)
	}
}
