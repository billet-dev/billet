package guestcgroup

import "testing"

// A KERNEL THAT ACCOUNTS NO SWAP IS ADMITTED ONLY ON A HOST WITH NONE: /proc/swaps' header
// alone, never an area, an empty file or anything else.
func TestSwapItCannotChargeIsRefused(t *testing.T) {
	t.Parallel()

	header := "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"

	for in, want := range map[string]bool{
		header: true,
		header + "/swap.img                               file\t\t4194300\t\t0\t\t-2\n": false,
		"":          false,
		"nothing\n": false,
	} {
		if got := noSwap(in) == nil; got != want {
			t.Errorf("%q: admitted %v, want %v", in, got, want)
		}
	}
}

// CGROUP.EVENTS IS READ STRICTLY: one populated, 0 or 1, among lines of a key and a value; a
// missing, repeated or other value is an error, never empty.
func TestCgroupEventsIsReadStrictly(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]bool{
		"populated 0\nfrozen 0\n": false,
		"populated 1\nfrozen 0\n": true,
		"frozen 0\npopulated 1":   true,
	} {
		got, err := parsePopulated(raw)
		if err != nil || got != want {
			t.Errorf("%q: %v, %v; want %v", raw, got, err, want)
		}
	}

	for _, raw := range []string{"", "frozen 0\n", "populated 2\n", "populated 1\npopulated 0\n", "populated\n",
		"populated 1 0\n", "populated  1\n"} {
		if got, err := parsePopulated(raw); err == nil {
			t.Errorf("%q read as %v", raw, got)
		}
	}
}

// A CGROUP'S NAME IS ONE OF A FIXED SHAPE, never a path.
func TestACgroupNameIsNeverAPath(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"billet-browser", "launch-1", "a"} {
		if err := validName(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}

	for _, bad := range []string{"", "../x", "a/b", ".", "..", "-a", "A", "a b", "a\nb"} {
		if err := validName(bad); err == nil {
			t.Errorf("%q was taken as a name", bad)
		}
	}
}

// PIDS.CURRENT IS READ STRICTLY: one non-negative count and its newline, nothing else read as
// one.
func TestPidsCurrentIsReadStrictly(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]int{"0\n": 0, "17\n": 17, "3": 3} {
		if got, err := parsePids(in); err != nil || got != want {
			t.Errorf("%q: %d, %v, want %d", in, got, err, want)
		}
	}

	for _, in := range []string{"", "\n", "-1\n", "max\n", "1 2\n", " 1\n", "1\n\n", "+1\n", "01\n", "-0\n"} {
		if got, err := parsePids(in); err == nil {
			t.Errorf("%q read as %d", in, got)
		}
	}
}
