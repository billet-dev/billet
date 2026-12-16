//go:build linux

package guest

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/guestcgroup"
)

// forkReserveBytes is the memory a Firecracker guest's engine holds back from its launches for the
// rest of its guest (#2156): its systemd, journald, the hold, the agent and the kernel, which no
// cgroup of the engine's counts. Its headroom and the launches' tasks are a MicroVM's.
const forkReserveBytes = 512 << 20

// guestLimits are a session's limits on a guest whose memory meminfo says, every limit within it:
// the engine's headroom and held held back, the launches the rest, a multiple of the kernel's
// page; a guest whose launches would be worth less than their floor starts no session.
func guestLimits(meminfo string, held int64) (guestcgroup.Limits, error) {
	f, err := os.Open(meminfo)
	if err != nil {
		return guestcgroup.Limits{}, fmt.Errorf("billet guest: the guest's memory: %w", err)
	}

	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)

	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:")
		if !ok {
			continue
		}

		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			break
		}

		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kb <= 0 {
			break
		}

		page := int64(os.Getpagesize())

		launches := (kb*1024 - held - agentEngineBytes) / page * page
		if launches < agentLaunchesFloor {
			return guestcgroup.Limits{}, fmt.Errorf("billet guest: %d kB is too little memory for a session", kb)
		}

		return guestcgroup.Limits{Pids: agentLaunchPids, MemoryBytes: launches, EnginePids: agentEnginePids,
			EngineMemoryBytes: agentEngineBytes}, nil
	}

	return guestcgroup.Limits{}, errors.New("billet guest: the guest's memory reads as nothing it can bound")
}

// forkLaunches is a Firecracker guest's engine's launches' subtree (#2156): laid out below its
// unit's cgroup, which systemd delegated with the engine in its own subgroup, with the limits its
// guest's memory leaves, the engine moved into it. It answers "" where systemd delegated
// nothing, which keeps the engine's sweep, and refuses anything else: a delegation it found and
// could not take up, or a cgroup it could not read, so the engine never serves a browser it was
// meant to bound unbounded.
func forkLaunches(mount, selfCgroup, meminfo string) (string, error) {
	raw, err := os.ReadFile(selfCgroup)
	if err != nil {
		return "", fmt.Errorf("billet guest browser serve: the engine's cgroup: %w", err)
	}

	// LIMITS THAT CANNOT BE MADE refuse only a delegation: an engine systemd delegated nothing
	// keeps its sweep whatever its memory reads.
	lim, limErr := guestLimits(meminfo, forkReserveBytes)

	subtree, err := guestcgroup.Adopt(mount, string(raw), lim)

	switch {
	case errors.Is(err, guestcgroup.ErrNotDelegated):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("billet guest browser serve: %w", errors.Join(err, limErr))
	}

	return subtree, nil
}

// serveLaunches is forkLaunches on this guest's own cgroup and memory.
func serveLaunches() (string, error) {
	return forkLaunches("/sys/fs/cgroup", "/proc/self/cgroup", "/proc/meminfo")
}
