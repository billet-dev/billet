// Package guestcgroup is the cgroup v2 subtree a browser engine starts every process of the browser
// account into, a MicroVM's (ADR-057, #1031) or, adopted by its engine where systemd delegated
// its unit, a Firecracker guest's (Adopt, #2156): the agent's delegation of it, as root, with
// the limits that bound a launch, and the engine's leaf per launch, whose populated flag is the
// proof that nothing of the launch runs, and whose cgroup.kill ends it whole.
//
// The layout under the cgroup v2 mount: <name>/engine, the engine's own leaf, which the agent
// starts it into, and <name>/launches, whose limits are root's, holding a leaf per launch the
// engine makes. The engine owns the subtree's cgroup.procs, so it may clone a child into a
// launch's leaf (the common ancestor's cgroup.procs is what that needs), and the launches
// directory, so it may make leaves there; it owns no limit and no subtree_control above a leaf.
// A Firecracker guest's engine, root, lays the same out itself below its unit's cgroup and moves
// itself into its leaf (Adopt); the ownership above is the agent's delegation's.
//
// A LEAF: the standard library and x/sys/unix.
package guestcgroup

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// The subtree's two children.
const (
	EngineLeaf = "engine"
	Launches   = "launches"
)

// AdoptedSubtree is the subtree a Firecracker guest's engine lays out below its unit's delegated
// cgroup (Adopt, #2156), a level below the unit's own, whose limits systemd owns.
const AdoptedSubtree = "browser"

// Limits bound every launch together: the processes and threads (pids.max; Chrome treats a
// thread it could not create as fatal, so this is set from a measured peak), and the memory;
// and the engine's headroom beside them, which the subtree's own limits add, so nothing the
// engine starts outside a launch, nor the engine, runs unlimited. Memory is in bytes, a multiple
// of the page size; the caller bounds it by what the guest holds, since a limit past its memory
// is no limit.
type Limits struct {
	Pids              int
	MemoryBytes       int64
	EnginePids        int
	EngineMemoryBytes int64
}

// ErrNotDelegable is a subtree the agent could not delegate as asked: no cgroup v2, a
// controller it cannot enable, a subtree already there. The engine never runs the browser's
// account without its limits, so this refuses the session.
var ErrNotDelegable = errors.New("guestcgroup: the browser's cgroup subtree could not be delegated")

// ErrNotDelegated is an engine's cgroup in no subtree systemd delegated (#2156): its unit asks for
// none, so its launches are ended by its sweep of the browser account, as before.
var ErrNotDelegated = errors.New("guestcgroup: the engine's cgroup is in no subtree systemd delegated")

// parseSelfCgroup reads /proc/self/cgroup's text for the process's cgroup v2 path: its one
// "0::" line, an absolute, clean path. A text with no such line, a host on cgroup v1 alone, has
// none and answers "". Anything else that is not the kernel's shape is an error.
func parseSelfCgroup(text string) (string, error) {
	path := ""

	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		rest, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}

		if path != "" {
			return "", errors.New("guestcgroup: /proc/self/cgroup names two cgroup v2 paths")
		}

		if !strings.HasPrefix(rest, "/") || filepath.Clean(rest) != rest {
			return "", fmt.Errorf("guestcgroup: /proc/self/cgroup names %q, which is no cgroup path", rest)
		}

		path = rest
	}

	return path, nil
}

// nameShape is a subtree's or a leaf's name: a fixed vocabulary, never a path.
var nameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func validName(name string) error {
	if !nameShape.MatchString(name) {
		return fmt.Errorf("guestcgroup: %q is not a cgroup name", name)
	}

	return nil
}

// noSwap admits /proc/swaps only as its header alone: a host with no swap area. Anything else,
// an area or a file that is not /proc/swaps' shape, refuses.
func noSwap(procSwaps string) error {
	lines := strings.Split(strings.TrimRight(procSwaps, "\n"), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "Filename") {
		return fmt.Errorf("guestcgroup: no swap accounting, and /proc/swaps does not say the host has no swap: %d lines", len(lines))
	}

	return nil
}

// parsePids reads pids.current: one count in decimal digits as the kernel writes it (no sign, no
// leading zero), with its newline, and nothing else.
func parsePids(data string) (int, error) {
	digits := strings.TrimSuffix(data, "\n")

	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 || strconv.Itoa(n) != digits {
		return 0, fmt.Errorf("guestcgroup: pids.current holds %q", data)
	}

	return n, nil
}

// parsePopulated reads cgroup.events: one "populated 0" or "populated 1" among its lines, each
// "key value", and nothing else read as it.
func parsePopulated(data string) (bool, error) {
	var found, populated bool

	for _, line := range strings.Split(strings.TrimRight(data, "\n"), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			return false, fmt.Errorf("guestcgroup: cgroup.events holds %q", line)
		}

		if key != "populated" {
			continue
		}

		if found || (value != "0" && value != "1") {
			return false, fmt.Errorf("guestcgroup: cgroup.events holds %q", line)
		}

		found, populated = true, value == "1"
	}

	if !found {
		return false, errors.New("guestcgroup: cgroup.events names no populated")
	}

	return populated, nil
}
