package app

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

const meminfo = `MemTotal:       527952156 kB
MemFree:         3260812 kB
MemAvailable:   297828744 kB
Buffers:         1234567 kB
`

const memoryPressure = "some avg10=0.30 avg60=0.10 avg300=0.05 total=10\nfull avg10=0.12 avg60=0.04 avg300=0.01 total=5\n"

func procFiles(t *testing.T, info, pressure string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	infoPath, pressurePath := filepath.Join(dir, "meminfo"), filepath.Join(dir, "memory")
	for path, body := range map[string]string{infoPath: info, pressurePath: pressure} {
		if body == "" {
			continue
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return infoPath, pressurePath
}

// A HOST'S MEMORY IS MEMAVAILABLE IN BYTES AND THE MEMORY FILE'S FULL AVG10, and
// either missing or malformed is could-not-tell, never a reading of zero.
func TestAHostsMemoryIsReadFromTheKernelsFiles(t *testing.T) {
	t.Parallel()

	info, pressure := procFiles(t, meminfo, memoryPressure)
	available, full, ok := readHostMemory(info, pressure)
	if !ok || available != 297828744*1024 || full != 0.12 {
		t.Fatalf("read %d bytes at %v%%, %v; want 297828744 KiB at 0.12%%", available, full, ok)
	}

	for _, tc := range []struct{ name, info, pressure string }{
		{"no meminfo", "", memoryPressure},
		{"no pressure file", meminfo, ""},
		{"no MemAvailable", "MemTotal:       527952156 kB\n", memoryPressure},
		{"another unit", "MemAvailable:   297828744 MB\n", memoryPressure},
		{"not a number", "MemAvailable:   lots kB\n", memoryPressure},
		{"no full line", meminfo, "some avg10=0.30 avg60=0.10 avg300=0.05 total=10\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			info, pressure := procFiles(t, tc.info, tc.pressure)
			if _, _, ok := readHostMemory(info, pressure); ok {
				t.Fatal("an unreadable host read as a reading")
			}
		})
	}
}

// A GUARDED NODE WHOSE HOST CANNOT REPORT ITS MEMORY DOES NOT START: the plane
// would sell it nothing for as long as it ran. An unguarded one is not asked.
func TestAGuardedNodeThatCannotReadItsMemoryDoesNotStart(t *testing.T) {
	t.Parallel()

	guarded := &config.Config{Node: &config.NodeConfig{MemoryGuard: &config.MemoryGuard{}}}
	info, pressure := procFiles(t, meminfo, "")
	if err := checkNodeMemoryGuard(guarded, info, pressure); err == nil ||
		!strings.Contains(err.Error(), "node.memory_guard is set") {
		t.Fatalf("a guarded node with no pressure file started: %v", err)
	}

	info, pressure = procFiles(t, meminfo, memoryPressure)
	if err := checkNodeMemoryGuard(guarded, info, pressure); err != nil {
		t.Fatalf("a guarded node that can read its memory was refused: %v", err)
	}

	unguarded := &config.Config{Node: &config.NodeConfig{}}
	if err := checkNodeMemoryGuard(unguarded, filepath.Join(t.TempDir(), "absent"), "absent"); err != nil {
		t.Fatalf("an unguarded node was asked about its memory: %v", err)
	}
	if NodeMemoryGuard(unguarded) != nil {
		t.Fatal("an unguarded node's registration carried a guard")
	}
	if g := NodeMemoryGuard(guarded); g == nil || g.MinAvailableBytes != int64(config.DefaultMemoryGuardMinAvailable) ||
		g.MaxFullPressure != config.DefaultMemoryGuardMaxFullPressure {
		t.Fatalf("a default guard registered as %+v", g)
	}
}

// BILLET CHECK SAYS WHAT A GUARDED HOST READS AND WOULD SELL, and refuses one that
// cannot read its memory, as the node's start does.
func TestTheCheckSaysWhatTheGuardReads(t *testing.T) {
	t.Parallel()

	guarded := &config.Config{Node: &config.NodeConfig{MemoryGuard: &config.MemoryGuard{MinAvailable: 16 * config.GiB}}}
	info, pressure := procFiles(t, meminfo, memoryPressure)
	line, err := nodeMemoryGuardLine(guarded, info, pressure)
	if err != nil || !strings.Contains(line, "16GiB kept") || !strings.Contains(line, "pressure 0.12%") ||
		!strings.Contains(line, "sells up to") {
		t.Fatalf("check said %q, %v", line, err)
	}

	pressured := "full avg10=7.50 avg60=1.00 avg300=1.00 total=1\n"
	info, pressure = procFiles(t, meminfo, pressured)
	if line, err = nodeMemoryGuardLine(guarded, info, pressure); err != nil ||
		!strings.Contains(line, "sells nothing while the pressure is above its guard") {
		t.Fatalf("under pressure the check said %q, %v", line, err)
	}

	info, pressure = procFiles(t, meminfo, "")
	if _, err := nodeMemoryGuardLine(guarded, info, pressure); err == nil {
		t.Fatal("a host that cannot read its pressure passed the check")
	}

	if line, err := nodeMemoryGuardLine(&config.Config{Node: &config.NodeConfig{}}, "absent", "absent"); line != "" ||
		err != nil {
		t.Fatalf("an unguarded node's check said %q, %v", line, err)
	}
}

type fixedRunning []string

func (f fixedRunning) RunningLeases() []string { return f }

func (f fixedRunning) AdoptedMemory() map[string]int64 { return map[string]int64{"adopted": 3 << 30} }

// changingGuests is a runner whose adopted guests are read differently each time: asked
// is called with how often they were read before, and answers what they hold.
type changingGuests struct {
	fixedRunning
	reads *int
	asked func(read int) map[string]int64
}

func (g changingGuests) AdoptedMemory() map[string]int64 {
	*g.reads++

	return g.asked(*g.reads - 1)
}

// WHAT ADOPTED GUESTS HOLD IS READ ON BOTH SIDES OF MemAvailable (#2564): what one takes
// in between is counted against the reading, and what one gives back, which the host then
// has available, is not taken as held too. A guest not read both times is left out.
func TestAdoptedMemoryIsWhatWasHeldThroughout(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ before, after, want map[string]int64 }{
		"grew":           {map[string]int64{"a": 3}, map[string]int64{"a": 9}, map[string]int64{"a": 3}},
		"gave some back": {map[string]int64{"a": 9}, map[string]int64{"a": 3}, map[string]int64{"a": 3}},
		"ended, and another began": {map[string]int64{"a": 9, "b": 1}, map[string]int64{"b": 1, "c": 4},
			map[string]int64{"b": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			info, pressure := procFiles(t, meminfo, memoryPressure)
			guests := changingGuests{reads: new(int), asked: func(read int) map[string]int64 {
				// THE HOST CHANGES AS EACH READ ENDS, so only a MemAvailable read between the
				// two says 1 MiB.
				if err := os.WriteFile(info, fmt.Appendf(nil, "MemAvailable: %d kB\n", 1024*(read+1)), 0o600); err != nil {
					t.Error(err)
				}
				if read > 0 {
					return tc.after
				}

				return tc.before
			}}
			r, ok := nodeMemoryReading(guests, info, pressure, time.Minute)
			if !ok || r.AvailableBytes != 1<<20 || !maps.Equal(r.AdoptedMemory, tc.want) {
				t.Fatalf("read %+v, %v; want %v held beside 1 MiB available", r, ok, tc.want)
			}
		})
	}
}

// READING THE GUESTS COUNTS AGAINST THE BOUND, the first time and the second.
func TestASlowReadOfAdoptedGuestsIsNotSent(t *testing.T) {
	t.Parallel()

	for slow := range 2 {
		info, pressure := procFiles(t, meminfo, memoryPressure)
		guests := changingGuests{reads: new(int), asked: func(read int) map[string]int64 {
			if read == slow {
				time.Sleep(20 * time.Millisecond)
			}

			return map[string]int64{"adopted": 1}
		}}
		if _, ok := nodeMemoryReading(guests, info, pressure, 10*time.Millisecond); ok {
			t.Errorf("a sampling whose read %d took twice its bound was sent", slow)
		}
	}
}

// NOTHING IS READ AGAIN WHERE THE FIRST READ FOUND NOTHING, which every node with no
// adopted guest does every five seconds.
func TestAReadingWithNothingHeldReadsOnce(t *testing.T) {
	t.Parallel()

	info, pressure := procFiles(t, meminfo, memoryPressure)
	asked := 0
	guests := changingGuests{reads: new(int), asked: func(int) map[string]int64 {
		asked++

		return nil
	}}
	if r, ok := nodeMemoryReading(guests, info, pressure, time.Minute); !ok || len(r.AdoptedMemory) != 0 || asked != 1 {
		t.Errorf("read %+v, %v after %d reads of the guests; want one read and nothing held", r, ok, asked)
	}
}

// A NODE'S READING NAMES THE LEASES WHOSE GUESTS IT HAS RUNNING, beside MemAvailable
// and pressure, and none when it cannot read its memory or took too long to.
func TestANodesReadingNamesItsRunningGuests(t *testing.T) {
	t.Parallel()

	info, pressure := procFiles(t, meminfo, memoryPressure)
	r, ok := nodeMemoryReading(fixedRunning{"l1", "l2"}, info, pressure, time.Minute)
	if !ok || len(r.RunningLeases) != 2 || r.AvailableBytes != 297828744*1024 || r.FullPressure != 0.12 ||
		r.AdoptedMemory["adopted"] != 3<<30 {
		t.Fatalf("read %+v, %v", r, ok)
	}

	if _, ok := nodeMemoryReading(fixedRunning{}, info, pressure, -time.Nanosecond); ok {
		t.Fatal("a sampling past its bound was sent")
	}

	info, pressure = procFiles(t, meminfo, "")
	if _, ok := nodeMemoryReading(fixedRunning{}, info, pressure, time.Minute); ok {
		t.Fatal("a host that cannot read its pressure sent a reading")
	}
}
