package firecracker

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// A HELD GOLDEN BUILD'S ROOT IS REFUSED BEFORE ANYTHING IS CLONED WHERE ITS GENERATION, GROWN TO ITS REQUESTED
// DISK, WOULD PASS WHAT IT RESERVED (#516 stage 4c), saying what it needs and the generation it resolved; within
// it, or unheld, it is cloned; and a size that cannot be read is could-not-tell, nothing cloned.
func TestAHeldBuildsRootIsRefusedPastItsReservation(t *testing.T) {
	t.Parallel()

	const generation = "ubuntu-2404-x64@g20261206"

	for _, tc := range []struct {
		name     string
		held     bool
		reserved int64
		disk     config.ByteSize
		sizes    map[string]int64
		reason   string
		needed   int64
	}{
		{"past its reservation", true, 8 << 30, 0, map[string]int64{generation: 10 << 30}, provider.RootOverReservation,
			10 << 30},
		{"grown past its reservation", true, 12 << 30, 16 * config.GiB, map[string]int64{generation: 10 << 30},
			provider.RootOverReservation, 16 << 30},
		{"within its reservation", true, 16 << 30, 16 * config.GiB, map[string]int64{generation: 10 << 30}, "", 0},
		{"unheld", false, 0, 0, map[string]int64{generation: 10 << 30}, "", 0},
	} {
		disk := &fakeDisk{device: "/dev/rbd0", generationBytes: tc.sizes}
		p := &Provider{disk: disk, log: slog.New(slog.DiscardHandler)}
		spec := provider.Spec{Name: "probe", Image: generation, Disk: tc.disk, RootHeld: tc.held,
			RootReserved: tc.reserved}

		_, err := p.cloneResolved(t.Context(), p.disk, generation, &spec, nil, nil, p.rootHold(p.disk, &spec))

		refused, ok := errors.AsType[*provider.RootRefused](err)
		if tc.reason == "" {
			if err != nil || len(disk.cloned) != 1 {
				t.Errorf("%s: the clone answered %v with %v cloned, want one clone", tc.name, err, disk.cloned)
			}

			continue
		}

		if !ok || refused.Reason != tc.reason || refused.Bytes != tc.needed || refused.Generation != generation ||
			len(disk.cloned) != 0 {
			t.Errorf("%s: the clone answered %v with %v cloned, want %s needing %d of %s and nothing cloned",
				tc.name, err, disk.cloned, tc.reason, tc.needed, generation)
		}
	}
}

// A GENERATION GONE BEFORE ITS SIZE IS READ IS RESOLVED AGAIN UNDER ITS ALIAS, AS A CLONE OF IT WOULD BE, AND THE
// NEXT IS HELD AS THE FIRST WAS (#516 stage 4c); a pinned one is not, and a size the store cannot say is could-
// not-tell.
func TestAHeldBuildsGenerationGoneBeforeItsSizeIsResolvedAgain(t *testing.T) {
	t.Parallel()

	const gone, next = "ubuntu-2404-x64@g20261205", "ubuntu-2404-x64@g20261206"

	disk := &fakeDisk{device: "/dev/rbd0", resolved: gone, resolvedAfter: next,
		generationBytes: map[string]int64{next: 6 << 30}}
	p := &Provider{disk: disk, log: slog.New(slog.DiscardHandler)}
	spec := provider.Spec{Name: "probe", Image: gone, RootHeld: true, RootReserved: 8 << 30}

	if _, err := p.cloneResolved(t.Context(), p.disk, "ubuntu-2404-x64@verified", &spec, nil, nil,
		p.rootHold(p.disk, &spec)); err != nil || spec.Image != next || len(disk.cloned) != 1 {
		t.Fatalf("a generation gone before its size was read answered %v, cloning %v of %s; want %s cloned", err,
			disk.cloned, spec.Image, next)
	}

	// THE NEXT HELD TOO: past the reservation, it is refused rather than cloned.
	disk = &fakeDisk{device: "/dev/rbd0", resolved: gone, resolvedAfter: next,
		generationBytes: map[string]int64{next: 9 << 30}}
	p = &Provider{disk: disk, log: slog.New(slog.DiscardHandler)}
	spec = provider.Spec{Name: "probe", Image: gone, RootHeld: true, RootReserved: 8 << 30}

	_, err := p.cloneResolved(t.Context(), p.disk, "ubuntu-2404-x64@verified", &spec, nil, nil,
		p.rootHold(p.disk, &spec))
	if refused, ok := errors.AsType[*provider.RootRefused](err); !ok || refused.Generation != next ||
		len(disk.cloned) != 0 {
		t.Fatalf("the next generation past the reservation answered %v, cloning %v; want it refused", err,
			disk.cloned)
	}

	// PINNED: gone is gone.
	disk = &fakeDisk{device: "/dev/rbd0", generationBytes: map[string]int64{}}
	p = &Provider{disk: disk, log: slog.New(slog.DiscardHandler)}
	spec = provider.Spec{Name: "probe", Image: gone, RootHeld: true, RootReserved: 8 << 30}

	if _, err := p.cloneResolved(t.Context(), p.disk, gone, &spec, nil, nil, p.rootHold(p.disk, &spec)); !errors.Is(err,
		errGenerationGone) || len(disk.cloned) != 0 {
		t.Fatalf("a pinned generation gone answered %v, cloning %v; want it gone, nothing cloned", err, disk.cloned)
	}
}
