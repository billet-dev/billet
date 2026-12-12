package guest

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
)

// A PROCESS'S STATE AND PARENT ARE READ PAST ITS COMMAND, whatever the command holds: spaces,
// parentheses, a closing one among them.
func TestAProcessStateIsReadPastItsCommand(t *testing.T) {
	t.Parallel()

	for stat, want := range map[string]struct {
		state byte
		ppid  int
		ok    bool
	}{
		"42 (sh) Z 1 42 42 0 -1":      {'Z', 1, true},
		"43 (a (b) c) S 7 43 43 0 -1": {'S', 7, true},
		"44 (x) y) Z) R 1 44 44 0 -1": {'R', 1, true},
		"45 (sh)":                     {0, 0, false},
		"46 sh Z 1":                   {0, 0, false},
		"47 (sh) ZZ 1 47":             {0, 0, false},
		"48 (sh) Z one 48":            {0, 0, false},
	} {
		state, ppid, ok := parseStat([]byte(stat))
		if state != want.state || ppid != want.ppid || ok != want.ok {
			t.Errorf("%q: %c %d %v, want %c %d %v", stat, state, ppid, ok, want.state, want.ppid, want.ok)
		}
	}
}

// A SESSION'S LIMITS ARE THE GUEST'S MEMORY'S: the launches three quarters of it, a page multiple,
// the engine its own headroom; a guest with too little memory, or one whose memory reads as
// nothing, starts no session.
func TestASessionsLimitsAreTheGuestsMemorys(t *testing.T) {
	t.Parallel()

	meminfo := func(text string) string {
		p := filepath.Join(t.TempDir(), "meminfo")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}

		return p
	}

	page := int64(os.Getpagesize())

	// EVERY LIMIT WITHIN THE GUEST'S MEMORY, at what a guest of ADR-057's baselines reads (four
	// times its baseline: 2, 4 and 8 GiB), the small guests a floor is held at, and an odd size: the
	// launches, the engine's headroom, the forwarder's leaf and the agent's reserve never past it.
	for _, kb := range []int64{2097152, 4194304, 8388608, 1048576, 2000001} {
		lim, err := agentLimits(meminfo(fmt.Sprintf("MemTotal:        %d kB\nMemFree:  1 kB\n", kb)))
		if err != nil {
			t.Fatalf("%d kB: %v", kb, err)
		}

		total := lim.MemoryBytes + lim.EngineMemoryBytes + forwarderMemoryBytes + agentReserveBytes
		if total > kb*1024 || lim.MemoryBytes%page != 0 || lim.MemoryBytes < agentLaunchesFloor ||
			lim.Pids != agentLaunchPids || lim.EnginePids != agentEnginePids || lim.EngineMemoryBytes != agentEngineBytes {
			t.Errorf("%d kB: %+v, %d bytes of limits", kb, lim, total)
		}
	}

	for why, text := range map[string]string{
		"too little memory": "MemTotal:     786432 kB\n",
		"no MemTotal":       "MemFree:  1 kB\n",
		"another unit":      "MemTotal:  2 GB\n",
		"not a number":      "MemTotal:  two kB\n",
		"nothing":           "",
	} {
		if _, err := agentLimits(meminfo(text)); err == nil {
			t.Errorf("%s: limits were made", why)
		}
	}

	if _, err := agentLimits(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a meminfo that is not there made limits")
	}
}

// THE AGENT RUNS ONLY AS PID 1, its MicroVM's init: anywhere else it serves nothing.
func TestTheAgentRunsOnlyAsPID1(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	env := cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

	if err := agentMicroVM(t.Context(), env, "127.0.0.1:0", "127.0.0.1:0", t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "PID 1") {
		t.Errorf("the agent outside PID 1: %v, want it refused", err)
	}
}
