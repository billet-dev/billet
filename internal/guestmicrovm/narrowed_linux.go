package guestmicrovm

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ErrNotNarrowed is a process that should run narrowed and does not, as its status reads: some
// other capability in any set, one to hand a child, privileges it could gain, or not exactly the
// one filter NarrowAndExec installs.
var ErrNotNarrowed = errors.New("the process is not narrowed as it must be")

// ProveNarrowedToSwitch proves, from what the kernel says of this process, that it runs as
// NarrowAndExec with a Switch left it and ShedForChildren after: ProveNarrowed of
// SwitchCapabilities.
func ProveNarrowedToSwitch() error { return ProveNarrowed(keepableToSwitch) }

// ProveNarrowed proves, from what the kernel says of this process, that it runs as NarrowAndExec
// left it keeping keep: its bounding, permitted and effective sets exactly keep, its inheritable
// and ambient sets empty (a Switch's after ShedForChildren), no new privileges, and exactly one
// seccomp filter. The program NarrowAndExec execs runs it before it trusts anything, so a start
// that skipped the narrowing serves nothing; could-not-tell refuses.
func ProveNarrowed(keep []uintptr) error {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return fmt.Errorf("%w: its status could not be read: %w", ErrNotNarrowed, err)
	}

	return judgeNarrowedTo(string(status), keep)
}

// judgeNarrowed holds a /proc/<pid>/status to ProveNarrowedToSwitch's rule.
func judgeNarrowed(status string) error { return judgeNarrowedTo(status, keepableToSwitch) }

// judgeNarrowedTo holds a /proc/<pid>/status to ProveNarrowed's rule for keep.
func judgeNarrowedTo(status string, keep []uintptr) error {
	fields := map[string]string{}

	for _, line := range strings.Split(status, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			if _, seen := fields[k]; seen {
				return fmt.Errorf("%w: %s twice in its status", ErrNotNarrowed, k)
			}

			fields[k] = strings.TrimSpace(v)
		}
	}

	var kept uint64
	for _, c := range keep {
		kept |= 1 << c
	}

	for _, set := range []struct {
		name string
		want uint64
	}{{"CapBnd", kept}, {"CapPrm", kept}, {"CapEff", kept}, {"CapInh", 0}, {"CapAmb", 0}} {
		v, ok := fields[set.name]
		if !ok {
			return fmt.Errorf("%w: no %s in its status", ErrNotNarrowed, set.name)
		}

		bits, err := strconv.ParseUint(v, 16, 64)
		if err != nil {
			return fmt.Errorf("%w: its %s is not a capability set", ErrNotNarrowed, set.name)
		}

		if bits != set.want {
			return fmt.Errorf("%w: its %s is %x, want %x", ErrNotNarrowed, set.name, bits, set.want)
		}
	}

	if fields["NoNewPrivs"] != "1" {
		return fmt.Errorf("%w: it may gain privileges", ErrNotNarrowed)
	}

	if fields["Seccomp"] != "2" {
		return fmt.Errorf("%w: no seccomp filter", ErrNotNarrowed)
	}

	// EXACTLY THE ONE FILTER, where the kernel says how many (Linux 5.9 and later; the MicroVM
	// runs 6.1, measured).
	if n, ok := fields["Seccomp_filters"]; ok && n != "1" {
		return fmt.Errorf("%w: %s seccomp filters, want the one it installs", ErrNotNarrowed, n)
	}

	return nil
}
