package guestmicrovm

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// narrowedStatus is a /proc/<pid>/status as a process narrowed with a Switch reads, with change
// applied to its fields.
func narrowedStatus(change map[string]string) string {
	switchOnly := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_SETUID|1<<unix.CAP_SETGID|1<<unix.CAP_KILL)
	fields := [][2]string{
		{"Name", "billet"}, {"Uid", "65530\t65530\t65530\t65530"}, {"CapInh", "0000000000000000"},
		{"CapPrm", switchOnly}, {"CapEff", switchOnly}, {"CapBnd", switchOnly}, {"CapAmb", "0000000000000000"},
		{"NoNewPrivs", "1"}, {"Seccomp", "2"}, {"Seccomp_filters", "1"},
	}

	var b strings.Builder

	for _, f := range fields {
		v, changed := change[f[0]]
		if !changed {
			v = f[1]
		}

		if v != "-" {
			fmt.Fprintf(&b, "%s:\t%s\n", f[0], v)
		}
	}

	return b.String()
}

// A PROCESS IS NARROWED TO ITS SWITCH ONLY AS ITS STATUS SAYS IT IS: any other capability in any
// set, one to hand a child, privileges it could gain, no filter or more than one, a set it does
// not show, or one shown twice, refuses.
func TestANarrowedProcessIsProvedFromItsStatus(t *testing.T) {
	t.Parallel()

	if err := judgeNarrowed(narrowedStatus(nil)); err != nil {
		t.Fatalf("a process narrowed to its switch: %v", err)
	}

	withAdmin := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_SETUID|1<<unix.CAP_SETGID|1<<unix.CAP_KILL|1<<unix.CAP_NET_ADMIN)
	withoutKill := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_SETUID|1<<unix.CAP_SETGID)

	for why, change := range map[string]map[string]string{
		"NET_ADMIN kept":              {"CapEff": withAdmin},
		"a switch capability gone":    {"CapEff": withoutKill},
		"a bounding set left whole":   {"CapBnd": "000001ffffffffff"},
		"a permitted set past it":     {"CapPrm": withAdmin},
		"a capability to hand on":     {"CapInh": "00000000000000c0"},
		"an ambient one":              {"CapAmb": "0000000000000080"},
		"privileges it could gain":    {"NoNewPrivs": "0"},
		"no filter":                   {"Seccomp": "0"},
		"two filters":                 {"Seccomp_filters": "2"},
		"a set it does not show":      {"CapBnd": "-"},
		"a set that is no set":        {"CapEff": "everything"},
		"no word on new privileges":   {"NoNewPrivs": "-"},
		"a filter in the strict mode": {"Seccomp": "1"},
	} {
		if err := judgeNarrowed(narrowedStatus(change)); !errors.Is(err, ErrNotNarrowed) {
			t.Errorf("%s: %v, want ErrNotNarrowed", why, err)
		}
	}

	// SHOWN TWICE, the same value both times: the status is not one the kernel writes.
	switchOnly := fmt.Sprintf("%016x", uint64(1)<<unix.CAP_SETUID|1<<unix.CAP_SETGID|1<<unix.CAP_KILL)
	if err := judgeNarrowed(narrowedStatus(nil) + "CapEff:\t" + switchOnly + "\n"); !errors.Is(err, ErrNotNarrowed) {
		t.Errorf("a set shown twice: %v, want ErrNotNarrowed", err)
	}

	// NARROWED TO NOTHING, as a process keeping no capability is: the switch's are then too many.
	none := map[string]string{"CapBnd": "0000000000000000", "CapPrm": "0000000000000000", "CapEff": "0000000000000000"}
	if err := judgeNarrowedTo(narrowedStatus(none), nil); err != nil {
		t.Errorf("a process keeping nothing: %v", err)
	}

	if err := judgeNarrowedTo(narrowedStatus(nil), nil); !errors.Is(err, ErrNotNarrowed) {
		t.Errorf("the switch's capabilities where nothing is kept: %v, want ErrNotNarrowed", err)
	}

	// A KERNEL THAT DOES NOT COUNT ITS FILTERS is held to the filter alone.
	if err := judgeNarrowed(narrowedStatus(map[string]string{"Seccomp_filters": "-"})); err != nil {
		t.Errorf("a kernel that does not count filters: %v", err)
	}
}
