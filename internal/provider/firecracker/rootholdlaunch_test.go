package firecracker

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// A HELD GOLDEN BUILD'S LAUNCH IS REFUSED BEFORE ANYTHING IS CLONED, AND LEAVES NO JAIL, WHERE ITS ROOT WOULD PASS
// WHAT IT RESERVED OR ITS LAUNCH'S DISK IS IN ANOTHER STORE (#516 stage 4c), through Launch as a node asks it;
// within its reservation, in its store, it launches.
func TestAHeldBuildsLaunchIsRefusedBeforeItsClone(t *testing.T) {
	t.Parallel()

	const store = "ceph:fake/billet-cache"

	for _, tc := range []struct {
		name     string
		reserved int64
		expected string
		reason   string
	}{
		// ITS REQUESTED 20 GIB, past the 10 GiB its generation holds, is what it needs.
		{"past its reservation", 16 << 30, store, provider.RootOverReservation},
		{"in another store", 20 << 30, "ceph:fake/elsewhere", provider.RootStoreMismatch},
	} {
		h := newHarness(t)
		h.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 10 << 30}

		// A STORE THAT CANNOT DISCARD: a launch unwound as one that may have cloned would keep its jail.
		h.disk.discardErr = errors.New("the store is unreachable")

		spec := aGoldenBuild()
		spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, tc.reserved, tc.expected

		_, err := h.p.Launch(t.Context(), spec)

		refused, ok := errors.AsType[*provider.RootRefused](err)
		if !ok || refused.Reason != tc.reason {
			t.Fatalf("%s: Launch answered %v, want a refusal for %s", tc.name, err, tc.reason)
		}

		if tc.reason == provider.RootOverReservation && refused.Bytes != int64(20*config.GiB) {
			t.Errorf("%s: the refusal says its root needs %d, want its requested 20 GiB", tc.name, refused.Bytes)
		}

		h.disk.mu.Lock()
		cloned := append([]string(nil), h.disk.cloned...)
		h.disk.mu.Unlock()

		if len(cloned) != 0 {
			t.Errorf("%s: a refused build cloned %v", tc.name, cloned)
		}

		if _, found, err := h.p.Find(t.Context(), spec.Name); err != nil || found {
			t.Errorf("%s: a refused build's instance is found %t (%v), want nothing left", tc.name, found, err)
		}
	}

	h := newHarness(t)
	h.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 10 << 30}

	spec := aGoldenBuild()
	spec.RootHeld, spec.RootReserved, spec.ExpectedStore = true, 20<<30, store

	h.launchSpec(t, spec)

	if len(h.disk.cloned) != 1 {
		t.Errorf("a held build within its reservation cloned %v, want its root", h.disk.cloned)
	}
}
