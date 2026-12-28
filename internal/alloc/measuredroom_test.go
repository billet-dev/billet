package alloc

import (
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// THE ROOM IS THE HOST'S OWN READING, not what its guard makes of it: v0.90's guard
// charged adopted guests twice and sold nothing on a host with 147 GiB available (#2564).
func TestMeasuredRoomIsTheHostsOwnReading(t *testing.T) {
	const gib = config.GiB

	for _, tc := range []struct {
		name      string
		available config.ByteSize
		pressure  float64
		age       time.Duration
		unread    bool
		charged   int
		// limit is an operator's own, set once the charges are.
		limit func(a *Allocator)
		seal  bool
		want  MeasuredRoom
	}{
		{name: "room the guard hides", available: 60 * gib, charged: 10, want: MeasuredRoom{Host: "host-1", Refused: true}},
		{name: "room it sells", available: 200 * gib, want: MeasuredRoom{Host: "host-1"}},
		{name: "no room", available: 57 * gib},
		{name: "under pressure", available: 200 * gib, pressure: 50},
		{name: "no reading", unread: true, want: MeasuredRoom{Host: "host-1", Unread: true}},
		{name: "an old reading", available: 200 * gib, age: time.Hour, want: MeasuredRoom{Host: "host-1", Unread: true}},
		{name: "every GiB charged", available: 200 * gib, charged: 60},
		{name: "at the tier's cap", available: 200 * gib, charged: 1, limit: func(a *Allocator) {
			t := a.tiers["big"]
			t.MaxConcurrent = 1
			a.tiers["big"] = t
		}},
		{name: "at the tier's cap, and its guard refuses", available: 60 * gib, charged: 10, limit: func(a *Allocator) {
			t := a.tiers["big"]
			t.MaxConcurrent = 10
			a.tiers["big"] = t
		}},
		{name: "at the deployment's ceiling", available: 200 * gib, charged: 1, limit: func(a *Allocator) {
			a.limits.MaxVCPU = 1
		}},
		{name: "in its target's spent share", available: 200 * gib, charged: 1, limit: func(a *Allocator) {
			a.limits.Shares = map[string]config.TargetShare{config.ShareTarget(a.tiers["big"]): {VCPU: 1}}
		}},
		{name: "owed to another tier's floor", available: 200 * gib, limit: func(a *Allocator) {
			t := a.tiers["other"]
			t.Reserved = 1
			a.tiers["other"] = t
			a.limits.MaxVCPU = 1
		}},
		{name: "sealed", available: 200 * gib, seal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, readings, now := guardedFleet(t, NodeMemoryGuard{MinAvailable: 50 * gib, MaxFullPressure: 10})

			if tc.charged > 0 {
				readings.set("inc-1", MemoryReading{Available: 900 * gib, At: *now})

				if got := bought(t, a, tc.charged); got != tc.charged {
					t.Fatalf("bought %d, want %d", got, tc.charged)
				}
			}

			if tc.unread {
				readings.readings = nil
			} else {
				readings.set("inc-1", MemoryReading{Available: tc.available, FullPressure: tc.pressure,
					At: now.Add(-tc.age)})
			}

			if tc.limit != nil {
				tc.limit(a)
			}

			if tc.seal {
				if _, err := a.db.Seal(t.Context(), state.SealRequest{Provenance: state.ProvenanceOperator,
					Reason: "maintenance", Actor: "tester"}); err != nil {
					t.Fatalf("Seal: %v", err)
				}
			}

			got, err := a.MeasuredRooms(t.Context(), "big")
			if err != nil {
				t.Fatalf("MeasuredRooms: %v", err)
			}

			var want []MeasuredRoom
			if tc.want.Host != "" {
				want = []MeasuredRoom{tc.want}
			}

			if !slices.Equal(got, want) {
				t.Errorf("the room is %+v, want %+v", got, want)
			}

			// AND THE GUARD DOES HIDE IT, or the first case proves nothing.
			if tc.name == "room the guard hides" {
				if n := bought(t, a, 1); n != 0 {
					t.Errorf("the guard sold %d", n)
				}
			}
		})
	}
}

// ONLY THE HOST PLACEMENT WOULD CHOOSE IS NAMED: a second with room is rightly idle while
// the first still takes the work.
func TestMeasuredRoomIsTheHostPlacementWouldChoose(t *testing.T) {
	for _, tc := range []struct {
		policy config.PlacementPolicy
		want   string
	}{{config.PlacementPack, "small"}, {config.PlacementSpread, "large"}} {
		a := newBareAllocator(t, Limits{MaxVCPU: 200, MaxMemory: 400 * config.GiB},
			[]config.Tier{tier("big", 4, 8*config.GiB)}, WithPlacement(tc.policy))

		for host, vcpu := range map[string]int{"small": 32, "large": 128} {
			reg := testRegistration(host, config.ProviderFirecracker)
			reg.VCPU, reg.Memory = vcpu, config.ByteSize(2*vcpu)*config.GiB
			if _, err := a.RegisterNode(t.Context(), reg); err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}
		}

		got, err := a.MeasuredRooms(t.Context(), "big")
		if err != nil || !slices.Equal(got, []MeasuredRoom{{Host: tc.want}}) {
			t.Errorf("%s: the room is %+v, %v, want %s", tc.policy, got, err, tc.want)
		}

		leases, err := a.Escrow(t.Context(), "big", 1)
		if err != nil || len(leases) != 1 || leases[0].TargetNode != tc.want {
			t.Errorf("%s: placement chose %+v, %v, want %s", tc.policy, leases, err, tc.want)
		}
	}
}

// A HOST WHOSE GUARD SELLS NOTHING IS NAMED BESIDE ONE THAT SELLS, which placement would
// choose: that is the fault of #2564 on the first host a release reaches.
func TestMeasuredRoomNamesAGuardedHostBesideAHealthyOne(t *testing.T) {
	const gib = config.GiB

	a, readings, now := guardedFleet(t, NodeMemoryGuard{MinAvailable: 50 * gib, MaxFullPressure: 10})
	readings.set("inc-1", MemoryReading{Available: 900 * gib, At: *now})

	if got := bought(t, a, 10); got != 10 {
		t.Fatalf("bought %d, want 10", got)
	}

	readings.set("inc-1", MemoryReading{Available: 60 * gib, At: *now})

	for _, name := range []string{"host-2", "host-3"} {
		reg := testRegistration(name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 64, 480*gib
		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}
	}

	got, err := a.MeasuredRooms(t.Context(), "big")
	if want := []MeasuredRoom{{Host: "host-1", Refused: true}, {Host: "host-2"}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("the rooms are %+v, %v, want %+v", got, err, want)
	}
}

// A FLOOR THAT MOVES BLAMES NO HEALTHY GUARD: host-1 gives no reading, so another tier's
// floor is kept on host-2, whose own guard refuses nothing.
func TestMeasuredRoomBlamesNoGuardForAnothers(t *testing.T) {
	const gib = config.GiB

	guard := NodeMemoryGuard{MinAvailable: 50 * gib, MaxFullPressure: 10}
	a, readings, now := guardedFleet(t, guard)

	for i, name := range []string{"host-1", "host-2"} {
		reg := testRegistration(name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory, reg.MemoryGuard = 1, 8*gib, guard
		reg.Incarnation = []string{"inc-1", "inc-2"}[i]

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}
	}

	big, other := a.tiers["big"], a.tiers["other"]
	big.Node, other.Reserved = "host-2", 1
	a.tiers["big"], a.tiers["other"] = big, other

	readings.readings = map[string]MemoryReading{"host-2\x00inc-2": {Available: 200 * gib, At: *now}}

	if n := bought(t, a, 1); n != 0 {
		t.Fatalf("host-2 sold %d past the floor", n)
	}

	if got, err := a.MeasuredRooms(t.Context(), "big"); err != nil || len(got) != 0 {
		t.Errorf("the rooms are %+v, %v, want none", got, err)
	}
}
