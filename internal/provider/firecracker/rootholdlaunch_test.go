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

	// AN ALIAS WHOSE GENERATION WENT WHILE ITS SIZE WAS READ, its next past the reservation: refused with nothing
	// cloned on its second attempt, and no jail left by a store that cannot discard.
	moved := newHarness(t)
	moved.disk.resolved, moved.disk.resolvedAfter = "ubuntu-2404-x64@g1", "ubuntu-2404-x64@g2"
	moved.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g2": 30 << 30}
	moved.disk.discardErr = errors.New("the store is unreachable")

	alias := aGoldenBuild()
	alias.Image = "ubuntu-2404-x64@verified"
	alias.RootHeld, alias.RootReserved, alias.ExpectedStore = true, 20<<30, store

	_, err := moved.p.Launch(t.Context(), alias)
	if refused, ok := errors.AsType[*provider.RootRefused](err); !ok || refused.Generation != "ubuntu-2404-x64@g2" {
		t.Fatalf("an alias moved during its measurement answered %v, want its next generation refused", err)
	}

	if _, found, err := moved.p.Find(t.Context(), alias.Name); err != nil || found || len(moved.disk.cloned) != 0 {
		t.Errorf("an alias refused on its second attempt is found %t (%v) with %v cloned, want nothing left", found,
			err, moved.disk.cloned)
	}

	// ONE WHOSE FIRST CLONE WAS ASKED, and failed, before its next generation was refused: that clone may have left
	// something, so a store that cannot discard keeps the jail, custody of what it cannot account for.
	asked := newHarness(t)
	asked.disk.resolved, asked.disk.resolvedAfter = "ubuntu-2404-x64@g1", "ubuntu-2404-x64@g2"
	asked.disk.cloneGone = 1
	asked.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 1 << 30, "ubuntu-2404-x64@g2": 30 << 30}
	asked.disk.discardErr = errors.New("the store is unreachable")

	afterClone := aGoldenBuild()
	afterClone.Image = "ubuntu-2404-x64@verified"
	afterClone.RootHeld, afterClone.RootReserved, afterClone.ExpectedStore = true, 20<<30, store

	_, err = asked.p.Launch(t.Context(), afterClone)
	if refused, ok := errors.AsType[*provider.RootRefused](err); !ok || refused.Reason != provider.RootOverReservation ||
		refused.Generation != "ubuntu-2404-x64@g2" || refused.Bytes != 30<<30 {
		t.Fatalf("a build refused after a clone was asked answered %v, want its next generation refused needing "+
			"30 GiB", err)
	}

	if asked.disk.cloneGone != 0 || len(asked.disk.cloned) != 0 {
		t.Fatalf("its first generation's clone was asked %d more times and %v cloned, want it asked once and "+
			"nothing cloned", -asked.disk.cloneGone, asked.disk.cloned)
	}

	kept, found, err := asked.p.Find(t.Context(), afterClone.Name)
	if err != nil || !found {
		t.Fatalf("a build refused after a clone was asked is found %t (%v), want its jail kept", found, err)
	}

	// ITS KEPT JAIL RUNS NOTHING, AND GOES ONCE ITS STORE DISCARDS AGAIN (#2383): what a start asked again finishes,
	// so the build is not left launching for ever.
	if kept.Running {
		t.Errorf("the kept jail of a refused build is found running, want not running: %+v", kept)
	}

	if teardown, err := asked.p.Destroy(t.Context(), afterClone.Name); err == nil {
		t.Errorf("the kept jail was destroyed (%v) while its store still could not discard", teardown)
	}

	asked.disk.mu.Lock()
	asked.disk.discardErr = nil
	asked.disk.mu.Unlock()

	if teardown, err := asked.p.Destroy(t.Context(), afterClone.Name); err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("the kept jail's destroy once its store discards answered %v %v, want it proved gone", teardown, err)
	}

	if _, found, err := asked.p.Find(t.Context(), afterClone.Name); err != nil || found {
		t.Errorf("after its destroy the kept jail is found %t (%v), want nothing left", found, err)
	}

	// ITS REQUESTED DISK READ AS ITS STORE PROVISIONS IT: 8 GiB and a sector is a whole MiB more.
	rounded := newHarness(t)
	rounded.disk.generationBytes = map[string]int64{"ubuntu-2404-x64@g1": 1 << 30}

	odd := aGoldenBuild()
	odd.Disk = 8*config.GiB + 512
	odd.RootHeld, odd.RootReserved, odd.ExpectedStore = true, 8<<30+512, store

	if _, err := rounded.p.Launch(t.Context(), odd); err == nil {
		t.Fatal("a reservation of exactly its requested disk was taken, which its store rounds up to a whole MiB")
	} else if refused, ok := errors.AsType[*provider.RootRefused](err); !ok || refused.Bytes != 8<<30+1<<20 {
		t.Fatalf("a disk a sector past 8 GiB answered %v, want it refused needing 8 GiB and a MiB", err)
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
