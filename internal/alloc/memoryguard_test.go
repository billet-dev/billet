package alloc

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// guardReadings is a control plane's newest reading per node and incarnation.
type guardReadings struct {
	mu       sync.Mutex
	readings map[string]MemoryReading
}

func (g *guardReadings) set(incarnation string, r MemoryReading) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.readings == nil {
		g.readings = map[string]MemoryReading{}
	}
	g.readings["host-1\x00"+incarnation] = r
}

func (g *guardReadings) MemoryReading(node, incarnation string) (MemoryReading, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	r, ok := g.readings[node+"\x00"+incarnation]

	return r, ok
}

// guardedFleet is an allocator over one Firecracker host whose charges never
// bind: 64 vCPU and 480 GiB, an 8 GiB tier, and the host's guard as given.
func guardedFleet(t *testing.T, guard NodeMemoryGuard) (*Allocator, *guardReadings, *time.Time) {
	t.Helper()

	readings := &guardReadings{}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := newBareAllocator(t, Limits{MaxVCPU: 512, MaxMemory: 4096 * config.GiB},
		[]config.Tier{{
			Label: "big", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
			VCPU: 1, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		}, {
			Label: "other", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
			VCPU: 1, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64",
		}, {
			Label: "huge", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
			VCPU: 1, Memory: 32 * config.GiB, Image: "ubuntu-2404-x64",
		}},
		WithMemoryReadings(readings), WithClock(func() time.Time { return now }))

	if _, err := a.RegisterNode(t.Context(), NodeRegistration{
		Name: "host-1", Provider: config.ProviderFirecracker, VCPU: 64, Memory: 480 * config.GiB,
		Incarnation: "inc-1", MemoryGuard: guard,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, readings, &now
}

func bought(t *testing.T, a *Allocator, want int) int {
	t.Helper()

	return len(buy(t, a, want))
}

func buy(t *testing.T, a *Allocator, want int) []*Lease {
	t.Helper()

	leases, err := a.Escrow(t.Context(), "big", want)
	if err != nil {
		t.Fatalf("Escrow: %v", err)
	}

	return leases
}

var nextRequest atomic.Int64

// launch takes leases into launching on host-1, where a pool runner's lease stays
// through its whole job.
func launch(t *testing.T, a *Allocator, leases []*Lease) {
	t.Helper()

	for _, l := range leases {
		request := nextRequest.Add(1)
		if err := a.Assign(t.Context(), l.ID, l.Epoch, request, request); err != nil {
			t.Fatalf("Assign: %v", err)
		}
		if err := a.Bind(t.Context(), l.ID, l.Epoch, "host-1"); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		if err := a.Advance(t.Context(), l.ID, l.Epoch, PhaseLaunching); err != nil {
			t.Fatalf("Advance: %v", err)
		}
	}
}

var guard16 = NodeMemoryGuard{MinAvailable: 16 * config.GiB, MaxFullPressure: 5}

// ids are the leases' ids, which a node's reading names as running.
func ids(leases ...*Lease) map[string]bool {
	out := map[string]bool{}
	for _, l := range leases {
		out[l.ID] = true
	}

	return out
}

// EVERY OPEN CHARGE ON A GUARDED HOST COUNTS AGAINST ITS READING UNLESS THE NODE
// NAMES IT AS A GUEST IT HAD RUNNING (#754). One 8 GiB lease in each state, a reading
// of 40 GiB available with 16 kept: counted, it leaves two more 8 GiB guests to sell;
// named, three.
func TestEveryChargeIsCountedUnlessTheNodeNamesItRunning(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		phase Phase
		named bool
		want  int
	}{
		{"bought, not launched", PhaseCapacity, false, 2},
		{"assigned", PhaseAssigned, false, 2},
		{"launching, the provider not answered", PhaseLaunching, false, 2},
		{"launching, the guest running (a pool runner's job)", PhaseLaunching, true, 3},
		{"online and running", PhaseOnline, true, 3},
		{"online, not named (a node restarted, not yet adopted)", PhaseOnline, false, 2},
		{"in custody", PhaseCustody, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, readings, now := guardedFleet(t, guard16)
			readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, At: *now})
			l := buy(t, a, 1)[0]
			switch tc.phase {
			case PhaseCapacity:
			case PhaseAssigned:
				request := nextRequest.Add(1)
				if err := a.Assign(t.Context(), l.ID, l.Epoch, request, request); err != nil {
					t.Fatalf("Assign: %v", err)
				}
			default:
				launch(t, a, []*Lease{l})
				for _, phase := range []Phase{PhaseOnline, PhaseCustody} {
					if tc.phase == PhaseLaunching {
						break
					}
					if err := a.Advance(t.Context(), l.ID, l.Epoch, phase); err != nil {
						t.Fatalf("Advance %s: %v", phase, err)
					}
					if phase == tc.phase {
						break
					}
				}
			}

			running := map[string]bool{}
			if tc.named {
				running = ids(l)
			}
			readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, Running: running, At: *now})
			if got := bought(t, a, 10); got != tc.want {
				t.Fatalf("sold %d more 8 GiB guests, want %d", got, tc.want)
			}
		})
	}
}

// A GUARDED HOST SELLS ONLY WHAT IT HAS AVAILABLE, LESS WHAT IT MUST KEEP, whatever
// its charges leave: 40 GiB available with 16 kept is three 8 GiB guests on a host
// whose charges would take sixty. What it sold counts against the same reading, and
// a reading that names them running starts from what the host then has.
func TestAGuardedHostBuysOnlyWhatItHasAvailable(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})

	first := buy(t, a, 10)
	if len(first) != 3 {
		t.Fatalf("bought %d with 24 GiB to spare above the reserve, want 3", len(first))
	}
	if got := bought(t, a, 10); got != 0 {
		t.Fatalf("bought %d more on the same reading, want none: what it sold counts", got)
	}

	launch(t, a, first)
	*now = now.Add(time.Minute)
	readings.set("inc-1", MemoryReading{Available: 32 * config.GiB, Running: ids(first...), At: *now})
	if got := bought(t, a, 10); got != 2 {
		t.Fatalf("bought %d with 16 GiB to spare on a reading naming the three, want 2", got)
	}
}

// COULD NOT TELL REFUSES: no reading, one from another process of the host, a stale
// one, and one past the pressure each sell a guarded host nothing.
func TestAGuardedHostWithoutAFreshCalmReadingBuysNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		set  func(r *guardReadings, now time.Time)
	}{
		{"no reading", func(*guardReadings, time.Time) {}},
		{"another incarnation's reading", func(r *guardReadings, now time.Time) {
			r.set("inc-0", MemoryReading{Available: 400 * config.GiB, At: now})
		}},
		{"a stale reading", func(r *guardReadings, now time.Time) {
			r.set("inc-1", MemoryReading{Available: 400 * config.GiB,
				At: now.Add(-memoryReadingStale - time.Second)})
		}},
		{"pressure past the guard", func(r *guardReadings, now time.Time) {
			r.set("inc-1", MemoryReading{Available: 400 * config.GiB, FullPressure: 5.01, At: now})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, readings, now := guardedFleet(t, guard16)
			tc.set(readings, *now)
			if got := bought(t, a, 10); got != 0 {
				t.Fatalf("bought %d, want none", got)
			}
		})
	}

	// AT THE PRESSURE ITSELF it still buys: the guard is "above".
	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, FullPressure: 5, At: *now})
	if got := bought(t, a, 2); got != 2 {
		t.Fatalf("at the pressure itself bought %d, want 2", got)
	}
}

// AN UNGUARDED HOST BUYS AS IT ALWAYS DID: its charges alone decide.
func TestAnUnguardedHostIsHeldToItsChargesAlone(t *testing.T) {
	t.Parallel()

	a, _, _ := guardedFleet(t, NodeMemoryGuard{})
	if got := bought(t, a, 100); got != 60 {
		t.Fatalf("an unguarded 480 GiB host bought %d 8 GiB guests, want 60", got)
	}
}

// THE CHARGES STILL BIND A GUARDED HOST: a reading of more than the host offers
// sells no more than its charges leave.
func TestAGuardedHostIsStillHeldToItsCharges(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 4096 * config.GiB, At: *now})
	if got := bought(t, a, 100); got != 60 {
		t.Fatalf("bought %d, want the 60 the charges allow", got)
	}
}

// A REFUSAL NAMES THE GUARDED HOST AND THE FIGURE that held it, not only that its
// hosts are full.
func TestARefusalSaysWhatTheMemoryGuardHeld(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	why, err := a.WhyNoRoom(t.Context(), "big")
	if err != nil {
		t.Fatalf("WhyNoRoom: %v", err)
	}
	if got := why.String(); !strings.Contains(got, "host-1: no memory reading from its current process") {
		t.Fatalf("with no reading: %q", got)
	}

	readings.set("inc-1", MemoryReading{Available: 20 * config.GiB, At: *now})
	why, err = a.WhyNoRoom(t.Context(), "big")
	if err != nil {
		t.Fatalf("WhyNoRoom: %v", err)
	}
	want := "host-1: 20GiB available, 16GiB kept, 0B charged that the reading does not include, 4GiB to sell"
	if got := why.String(); !strings.Contains(got, want) || strings.Contains(got, "adopted") {
		t.Fatalf("with a reading short of the shape: %q", got)
	}
}

// AN ADOPTED GUEST COUNTS FOR WHAT IT WAS CHARGED AND HAS NOT TAKEN (#2564). One adopted
// 32 GiB guest beside a reading of 56 GiB available with 16 kept: what it has not taken is
// what the host sells less by, whole for one that has touched nothing, and never less
// than nothing for one that holds more than its charge.
func TestAnAdoptedGuestCountsForWhatItHasNotTaken(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		adopted func(id string) map[string]config.ByteSize
		want    int
		says    string
	}{
		{"not proved running", func(string) map[string]config.ByteSize { return nil }, 1,
			"32GiB charged that the reading does not include, 8GiB to sell"},
		{"another lease proved", func(string) map[string]config.ByteSize {
			return map[string]config.ByteSize{"another": 32 * config.GiB}
		}, 1, "32GiB charged that the reading does not include, 8GiB to sell"},
		{"touched nothing yet", func(id string) map[string]config.ByteSize {
			return map[string]config.ByteSize{id: 0}
		}, 1, "8GiB to sell (32GiB charged to adopted guests, 0B of it already in use)"},
		{"half taken", func(id string) map[string]config.ByteSize {
			return map[string]config.ByteSize{id: 16 * config.GiB}
		}, 3, "16GiB charged that the reading does not include, 24GiB to sell " +
			"(32GiB charged to adopted guests, 16GiB of it already in use)"},
		{"all taken", func(id string) map[string]config.ByteSize {
			return map[string]config.ByteSize{id: 32 * config.GiB}
		}, 5, "0B charged that the reading does not include, 40GiB to sell " +
			"(32GiB charged to adopted guests, 32GiB of it already in use)"},
		{"holding more than its charge", func(id string) map[string]config.ByteSize {
			return map[string]config.ByteSize{id: 64 * config.GiB}
		}, 5, "40GiB to sell (32GiB charged to adopted guests, 32GiB of it already in use)"},
		{"holding less than nothing", func(id string) map[string]config.ByteSize {
			return map[string]config.ByteSize{id: -64 * config.GiB}
		}, 1, "8GiB to sell (32GiB charged to adopted guests, 0B of it already in use)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, readings, now := guardedFleet(t, guard16)
			readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, At: *now})
			leases, err := a.Escrow(t.Context(), "huge", 1)
			if err != nil || len(leases) != 1 {
				t.Fatalf("Escrow: %v, %v", leases, err)
			}
			launch(t, a, leases)

			readings.set("inc-1", MemoryReading{
				Available: 56 * config.GiB, Adopted: tc.adopted(leases[0].ID), At: *now,
			})
			if err := a.db.View(t.Context(), func(tx querier) error {
				rooms, err := a.guardRooms(t.Context(), tx, map[string]nodeGuard{
					"host-1": {incarnation: "inc-1", minAvailable: guard16.MinAvailable, maxFullCenti: 500},
				})
				if got := rooms["host-1"].why; !strings.HasSuffix(got, tc.says) {
					t.Errorf("said %q, want %q", got, tc.says)
				}

				return err
			}); err != nil {
				t.Fatalf("guardRooms: %v", err)
			}
			if got := bought(t, a, 10); got != tc.want {
				t.Fatalf("sold %d 8 GiB guests, want %d", got, tc.want)
			}
		})
	}
}

// WHAT A GUEST HELD GOES WITH ITS CHARGE: of 40 GiB available with 16 kept, a 32 GiB
// guest holding 16 leaves 8 to sell. Once its lease is released, the same reading leaves
// the 24 above the reserve: it neither counts the guest nor credits it.
func TestAnEndedAdoptedGuestLeavesNothingBehindInAReading(t *testing.T) {
	t.Parallel()

	for ended, want := range map[bool]int{false: 1, true: 3} {
		a, readings, now := guardedFleet(t, guard16)
		readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, At: *now})
		leases, err := a.Escrow(t.Context(), "huge", 1)
		if err != nil || len(leases) != 1 {
			t.Fatalf("Escrow: %v, %v", leases, err)
		}
		launch(t, a, leases)
		l := leases[0]
		readings.set("inc-1", MemoryReading{
			Available: 40 * config.GiB, Adopted: map[string]config.ByteSize{l.ID: 16 * config.GiB}, At: *now,
		})
		if ended {
			if err := a.Release(t.Context(), l.ID, l.Epoch, PhaseDone); err != nil {
				t.Fatalf("Release: %v", err)
			}
		}
		if got := bought(t, a, 10); got != want {
			t.Errorf("ended %v: sold %d, want %d", ended, got, want)
		}
	}
}

// SEVERAL ADOPTED GUESTS ARE SAID TOGETHER, each held to its own charge.
func TestARefusalSumsTheAdoptedGuests(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, At: *now})
	leases := buy(t, a, 2)
	launch(t, a, leases)
	readings.set("inc-1", MemoryReading{Available: 24 * config.GiB, At: *now, Adopted: map[string]config.ByteSize{
		leases[0].ID: 64 * config.GiB, leases[1].ID: 2 * config.GiB,
	}})
	why, err := a.WhyNoRoom(t.Context(), "big")
	if err != nil {
		t.Fatalf("WhyNoRoom: %v", err)
	}
	if got, want := why.String(), "6GiB charged that the reading does not include, 2GiB to sell "+
		"(16GiB charged to adopted guests, 10GiB of it already in use)"; !strings.Contains(got, want) {
		t.Fatalf("said %q, want %q", got, want)
	}
}

// THE ADMISSION MODEL COUNTS WHAT AN ADOPTED GUEST HOLDS ONCE: another tier's two 8 GiB
// guests, holding 4 each, give those back when they end, so 16 GiB available with 16 kept
// could then hold an 8 GiB guest, and 12 could not.
func TestTheAdmissionModelCountsAnAdoptedGuestOnce(t *testing.T) {
	t.Parallel()

	for available, want := range map[config.ByteSize]bool{16 * config.GiB: true, 12 * config.GiB: false} {
		a, readings, now := guardedFleet(t, guard16)
		readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, At: *now})
		others, err := a.Escrow(t.Context(), "other", 2)
		if err != nil || len(others) != 2 {
			t.Fatalf("Escrow other: %v, %v", others, err)
		}
		launch(t, a, others)
		readings.set("inc-1", MemoryReading{Available: available, At: *now, Adopted: map[string]config.ByteSize{
			others[0].ID: 4 * config.GiB, others[1].ID: 4 * config.GiB,
		}})
		if got := guardAdmission(t, a, "big").CanGrow; got != want {
			t.Errorf("with %s available the tier could grow: %v, want %v", available, got, want)
		}
	}
}

// guardAdmission is the admission model's view of tier, failing the test on an error.
func guardAdmission(t *testing.T, a *Allocator, tier string) TierAdmission {
	t.Helper()

	view, err := a.AdmissionView(t.Context())
	if err != nil {
		t.Fatalf("AdmissionView: %v", err)
	}

	return view[tier]
}

// THE ADMISSION MODEL DOES NOT HOLD A WAITER FOR A HOST THE GUARD WILL NEVER LET
// BUY ITS SHAPE: with no reading it could hold nothing, with 4 GiB to sell above its
// reserve never an 8 GiB guest, with 24 GiB three.
func TestTheAdmissionModelBoundsAGuardedHostByItsReading(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	if guardAdmission(t, a, "big").CanGrow {
		t.Fatal("with no reading the tier could grow")
	}

	readings.set("inc-1", MemoryReading{Available: 20 * config.GiB, At: *now})
	if guardAdmission(t, a, "big").CanGrow {
		t.Fatal("with 4 GiB to sell the tier could grow")
	}

	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if !guardAdmission(t, a, "big").CanGrow {
		t.Fatal("with 24 GiB to sell the tier could not grow")
	}
}

// A HOST WHOSE READING STOPPED COULD HOLD NOTHING, whatever another tier's work there
// would free: could-not-tell, not "what its work frees".
func TestAGuardedHostWhoseReadingStoppedCouldHoldNothing(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	others, err := a.Escrow(t.Context(), "other", 3)
	if err != nil || len(others) != 3 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}
	launch(t, a, others)

	*now = now.Add(memoryReadingStale + time.Second)
	if guardAdmission(t, a, "big").CanGrow {
		t.Fatal("a host whose reading stopped, with 24 GiB of another tier's work, could grow")
	}
}

// THE MODEL COUNTS WORK THE READING DOES NOT INCLUDE ONCE: its memory is still in the
// reading's available and is taken before it is freed, so 40 GiB available, 16 kept
// and 24 unnamed could hold 24 GiB once the work ends, never the 32 a waiter needs.
func TestTheAdmissionModelCountsUnnamedWorkOnce(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	if others, err := a.Escrow(t.Context(), "other", 3); err != nil || len(others) != 3 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}

	if guardAdmission(t, a, "huge").CanGrow {
		t.Fatal("a 32 GiB tier could grow on a host that will have 24 GiB")
	}
	if !guardAdmission(t, a, "big").CanGrow {
		t.Fatal("an 8 GiB tier could not grow on a host that will have 24 GiB")
	}
}

// A RESERVE DEFICIT IS NOT FORGIVEN: 8 GiB available under a 16 GiB reserve, with 8
// GiB of named running work, could hold nothing once that work ends.
func TestTheAdmissionModelKeepsAReserveDeficit(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	others, err := a.Escrow(t.Context(), "other", 1)
	if err != nil || len(others) != 1 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}
	launch(t, a, others)

	readings.set("inc-1", MemoryReading{Available: 8 * config.GiB, Running: ids(others...), At: *now})
	if guardAdmission(t, a, "big").CanGrow {
		t.Fatal("a host 8 GiB short of its reserve, with 8 GiB of work, could grow")
	}
}

// RUNNING WORK THE NODE NAMES IS WHAT IT FREES: three running 8 GiB jobs, 16 GiB
// available and 16 kept still let an 8 GiB waiter in line.
func TestNamedRunningWorkIsWhatTheModelFrees(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, guard16)
	readings.set("inc-1", MemoryReading{Available: 40 * config.GiB, At: *now})
	others, err := a.Escrow(t.Context(), "other", 3)
	if err != nil || len(others) != 3 {
		t.Fatalf("Escrow other: %d, %v", len(others), err)
	}
	launch(t, a, others)

	readings.set("inc-1", MemoryReading{Available: 16 * config.GiB, Running: ids(others...), At: *now})
	if !guardAdmission(t, a, "big").CanGrow {
		t.Fatal("with 24 GiB of named running work to free, an 8 GiB tier could not grow")
	}
}

// A WORKSPACE COMPUTE IS ALWAYS COUNTED: the node does not name its workspaces, so a
// guarded host running one is sold less than it could be, never more.
func TestAWorkspaceComputeIsAlwaysCounted(t *testing.T) {
	t.Parallel()

	readings := &guardReadings{}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 1, 4*config.GiB)},
		WithMemoryReadings(readings), WithClock(func() time.Time { return now }))

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	// AT THE WIRE A WORKSPACE IS PLACED ON (#976), above the guard's.
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true
	reg.Incarnation, reg.MemoryGuard = "inc-1", NodeMemoryGuard{MinAvailable: 4 * config.GiB, MaxFullPressure: 5}
	nodeEpoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	readings.mu.Lock()
	readings.readings = map[string]MemoryReading{wsHost + "\x00inc-1": {Available: 16 * config.GiB, At: now}}
	readings.mu.Unlock()
	g := publishedGolden(t, a, nodeEpoch)
	_, c := createWorkspace(t, a, g, "ws-guarded")
	launched, err := a.MarkComputeLaunching(t.Context(), c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}
	if _, err := a.MarkComputeRunning(t.Context(), c.ID, launched); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	readings.mu.Lock()
	readings.readings[wsHost+"\x00inc-1"] = MemoryReading{
		Available: 12 * config.GiB, At: now.Add(time.Minute),
		// NOT EVEN BY A READING THAT NAMES IT ADOPTED, which no node sends.
		Adopted: map[string]config.ByteSize{c.ID: 4 * config.GiB},
	}
	readings.mu.Unlock()
	now = now.Add(time.Minute)

	leases, err := a.Escrow(t.Context(), "small", 5)
	if err != nil {
		t.Fatalf("Escrow: %v", err)
	}
	if len(leases) != 1 {
		t.Fatalf("with 12 GiB available, 4 kept and a 4 GiB workspace running, sold %d 4 GiB leases, want 1",
			len(leases))
	}

	// NOR IS IT ROOM BY THE HOST'S OWN MEASURE, or a guard doing its work would be
	// reported as a host that starts nothing.
	for available, want := range map[config.ByteSize][]MeasuredRoom{
		// Refused, as the guard also holds back what the lease just sold has yet to use.
		12 * config.GiB: {{Host: wsHost, Refused: true}}, 11 * config.GiB: nil,
	} {
		readings.mu.Lock()
		readings.readings[wsHost+"\x00inc-1"] = MemoryReading{Available: available, At: now}
		readings.mu.Unlock()

		if room, err := a.MeasuredRooms(t.Context(), "small"); err != nil || !slices.Equal(room, want) {
			t.Errorf("with %s available the measured room is %+v, %v, want %+v", available, room, err, want)
		}
	}
}

// A LIMIT FINER THAN A HUNDREDTH IS NEVER RAISED by how the ledger keeps it: 5.006
// is kept as 5.00, so a pressure of 5.01 sells nothing.
func TestAPressureLimitIsKeptAtOrBelowWhatWasWritten(t *testing.T) {
	t.Parallel()

	a, readings, now := guardedFleet(t, NodeMemoryGuard{MinAvailable: 16 * config.GiB, MaxFullPressure: 5.006})
	readings.set("inc-1", MemoryReading{Available: 400 * config.GiB, FullPressure: 5.01, At: *now})
	if got := bought(t, a, 2); got != 0 {
		t.Fatalf("at pressure 5.01 under a limit of 5.006 sold %d", got)
	}
}
