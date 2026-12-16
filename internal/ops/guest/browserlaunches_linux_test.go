//go:build linux

package guest

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// A FORK'S ENGINE KEEPS ITS SWEEP WHERE NOTHING WAS DELEGATED, AND REFUSES WHAT IT CANNOT READ (#2156):
// no cgroup v2 mount where it looks, or a host on cgroup v1 alone, is no delegation, whatever its
// memory reads; a cgroup it cannot read, or one that is no cgroup path, refuses the engine rather
// than serve it unbounded. A unit's marker, and limits judged only once one is found, are held by
// guestcgroup's root test under systemd.
func TestAForksEngineKeepsItsSweepOnlyWhereNothingWasDelegated(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	file := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	meminfo := file("meminfo", "MemTotal:        4194304 kB\n")
	tiny := file("tiny", "MemTotal:        65536 kB\n")
	engine := file("engine", "0::/system.slice/billet-guest-browser.service/engine\n")

	for name, c := range map[string]struct{ self, meminfo string }{
		"no cgroup v2 mount":                    {engine, meminfo},
		"no cgroup v2 mount, too little memory": {engine, tiny},
		"cgroup v1 alone":                       {file("v1", "12:pids:/x\n"), meminfo},
	} {
		if got, err := forkLaunches(dir, c.self, c.meminfo); got != "" || err != nil {
			t.Errorf("%s: %q, %v; want the sweep kept", name, got, err)
		}
	}

	for name, self := range map[string]string{
		"a cgroup that cannot be read": filepath.Join(dir, "gone"),
		"a cgroup that is no path":     file("relative", "0::system.slice/engine\n"),
	} {
		if got, err := forkLaunches(dir, self, meminfo); got != "" || err == nil {
			t.Errorf("%s: %q, %v; want refused", name, got, err)
		}
	}
}

// A FORK'S LIMITS HOLD BACK ITS GUEST'S RESERVE AND THE ENGINE'S HEADROOM (#2156), every limit
// within its memory and a page multiple, and a guest too small for its launches' floor is refused.
func TestAForksLimitsAreWithinItsMemory(t *testing.T) {
	t.Parallel()

	page := int64(os.Getpagesize())

	for _, kb := range []int64{2097152, 4194304, 8388608, 2000001} {
		path := filepath.Join(t.TempDir(), "meminfo")
		if err := os.WriteFile(path, []byte("MemTotal:        "+strconv.FormatInt(kb, 10)+" kB\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		lim, err := guestLimits(path, forkReserveBytes)
		if err != nil {
			t.Fatalf("%d kB: %v", kb, err)
		}

		if total := lim.MemoryBytes + lim.EngineMemoryBytes + forkReserveBytes; total > kb*1024 ||
			lim.MemoryBytes%page != 0 || lim.MemoryBytes < agentLaunchesFloor {
			t.Errorf("%d kB: %+v, %d bytes of limits", kb, lim, total)
		}
	}

	path := filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(path, []byte("MemTotal:        786432 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := guestLimits(path, forkReserveBytes); err == nil {
		t.Error("a guest of 768 MiB made limits")
	}
}
