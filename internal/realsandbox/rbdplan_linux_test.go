//go:build linux

package realsandbox

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func endedCall(name string, call rbdCall) recordedCall {
	call.understood = true

	return recordedCall{name: name, done: true, call: call}
}

func runningCall(name string, call rbdCall) recordedCall {
	call.understood = true

	return recordedCall{name: name, ran: true, call: call}
}

func failedCall(name string, call rbdCall) recordedCall {
	call.understood = true

	return recordedCall{name: name, done: true, status: 1, call: call}
}

// ONLY AN IMAGE THE RUNS MADE AND MAPPED IS UNMAPPED, by its spec, on the cluster it was
// made on, as often as any call asked to map it after it was made less the unmaps of it
// by spec that ended well (one by a device's path names nothing), with its last map's
// identity. A snapshot's map, an image no call made before its map or made on another
// cluster, an image made by a call that did not end well, an image any call asked to
// remove or rename away (before or after its map, whatever that call answered), and a
// spec mapped on two clusters are never undone.
func TestOnlyWhatTheRunsMadeAndMappedIsUnmapped(t *testing.T) {
	t.Parallel()

	// THE NAMES ARE THE ORDER: the plan reads them sorted, whatever order they come in.
	plan := planUnmaps([]recordedCall{
		endedCall("call.09", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "last"}}),
		endedCall("call.01", rbdCall{created: "cache/billet-a"}),
		runningCall("call.02", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "first"}}),
		failedCall("call.03", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "failed"}}),
		failedCall("call.10", rbdCall{created: "cache/billet-b"}),
		endedCall("call.11", rbdCall{mapped: "cache/billet-b"}),
		runningCall("call.12", rbdCall{created: "cache/billet-c"}),
		endedCall("call.13", rbdCall{mapped: "cache/billet-c"}),
		endedCall("call.14", rbdCall{mapped: "cache/prod-volume"}),
		endedCall("call.15", rbdCall{mapped: "images/g@1"}),
		endedCall("call.20", rbdCall{created: "cache/billet-d", conf: "/tmp/a.conf"}),
		endedCall("call.21", rbdCall{mapped: "cache/billet-d", conf: "/etc/ceph/ceph.conf"}),
		endedCall("call.30", rbdCall{created: "cache/billet-e"}),
		endedCall("call.31", rbdCall{mapped: "cache/billet-e"}),
		failedCall("call.32", rbdCall{removed: "cache/billet-e", conf: "/elsewhere.conf"}),
		endedCall("call.40", rbdCall{mapped: "cache/billet-f"}),
		endedCall("call.41", rbdCall{created: "cache/billet-f"}),
		endedCall("call.50", rbdCall{created: "cache/billet-g"}),
		endedCall("call.51", rbdCall{removed: "cache/billet-g", renamed: "cache/golden-g"}),
		endedCall("call.52", rbdCall{mapped: "cache/golden-g", identity: []string{"--id", "g"}}),
		endedCall("call.60", rbdCall{removed: "cache/billet-h"}),
		endedCall("call.61", rbdCall{created: "cache/billet-h"}),
		endedCall("call.62", rbdCall{mapped: "cache/billet-h"}),
		endedCall("call.70", rbdCall{created: "cache/billet-i", conf: "/a.conf"}),
		endedCall("call.71", rbdCall{created: "cache/billet-i", conf: "/b.conf"}),
		endedCall("call.72", rbdCall{mapped: "cache/billet-i", conf: "/a.conf"}),
		endedCall("call.73", rbdCall{mapped: "cache/billet-i", conf: "/b.conf"}),
		endedCall("call.75", rbdCall{created: "cache/billet-k", conf: "/a.conf"}),
		endedCall("call.76", rbdCall{mapped: "cache/billet-k", conf: "/a.conf"}),
		endedCall("call.77", rbdCall{mapped: "cache/billet-k", conf: "/b.conf"}),
		endedCall("call.85", rbdCall{created: "cache/billet-m"}),
		endedCall("call.86", rbdCall{mapped: "cache/billet-m", identity: []string{"--id", "m"}}),
		endedCall("call.87", rbdCall{mapped: "cache/billet-m", identity: []string{"--id", "m"}}),
		endedCall("call.88", rbdCall{unmaps: true, unmapped: "cache/billet-m"}),
		failedCall("call.89", rbdCall{unmaps: true, unmapped: "cache/billet-m"}),
		endedCall("call.90", rbdCall{created: "cache/billet-n"}),
		endedCall("call.91", rbdCall{mapped: "cache/billet-n"}),
		endedCall("call.92", rbdCall{unmaps: true, unmapped: "cache/billet-n"}),
		endedCall("call.93", rbdCall{unmaps: true}),
		endedCall("call.94", rbdCall{unmaps: true, unmapped: "cache/golden-g@s"}),
		endedCall("call.95", rbdCall{created: "cache/billet-o"}),
		endedCall("call.96", rbdCall{mapped: "cache/billet-o"}),
		runningCall("call.97", rbdCall{unmaps: true, unmapped: "cache/billet-o"}),
		endedCall("call.A0", rbdCall{created: "cache/billet-p"}),
		endedCall("call.A1", rbdCall{removed: "cache/billet-p"}),
		endedCall("call.A2", rbdCall{removed: "cache/billet-p", renamed: "cache/golden-p"}),
		endedCall("call.A3", rbdCall{mapped: "cache/golden-p"}),
		endedCall("call.B0", rbdCall{created: "cache/billet-q"}),
		endedCall("call.B1", rbdCall{removed: "cache/billet-q", renamed: "cache/golden-q1"}),
		endedCall("call.B2", rbdCall{removed: "cache/billet-q", renamed: "cache/golden-q2"}),
		endedCall("call.B3", rbdCall{mapped: "cache/golden-q2"}),
		endedCall("call.C0", rbdCall{created: "cache/billet-r"}),
		failedCall("call.C1", rbdCall{removed: "cache/billet-r"}),
		endedCall("call.C2", rbdCall{removed: "cache/billet-r", renamed: "cache/golden-r"}),
		endedCall("call.C3", rbdCall{mapped: "cache/golden-r"}),
		endedCall("call.D0", rbdCall{created: "cache/billet-s", conf: "/etc/ceph/ceph.conf"}),
		endedCall("call.D1", rbdCall{removed: "cache/billet-s"}),
		endedCall("call.D2", rbdCall{removed: "cache/billet-s", renamed: "cache/golden-s", conf: "/etc/ceph/ceph.conf"}),
		endedCall("call.D3", rbdCall{mapped: "cache/golden-s", conf: "/etc/ceph/ceph.conf"}),
		failedCall("call.80", rbdCall{created: "cache/billet-j"}),
		failedCall("call.81", rbdCall{removed: "cache/billet-j", renamed: "cache/golden-j"}),
		endedCall("call.82", rbdCall{mapped: "cache/golden-j"}),
	})

	if plan.refused != "" {
		t.Fatalf("a plan of calls all read was refused: %s", plan.refused)
	}

	want := map[string]unmap{
		"cache/billet-a": {identity: []string{"--id", "last"}, maps: 3},
		"cache/golden-g": {identity: []string{"--id", "g"}, maps: 1},
		"cache/billet-m": {identity: []string{"--id", "m"}, maps: 1},
	}

	if len(plan.unmap) != len(want) {
		t.Errorf("unmaps %+v, want %+v", plan.unmap, want)
	}

	for spec, w := range want {
		if got := plan.unmap[spec]; got.maps != w.maps || !slices.Equal(got.identity, w.identity) {
			t.Errorf("unmaps %s as %+v, want %+v", spec, got, w)
		}
	}

	report := strings.Join(plan.report, "\n")
	for _, says := range []string{"call.11: ", "call.13: ", "call.14: ", "call.15: a map of the snapshot",
		"call.21: ", "cache/billet-e: mapped by a run, which also asked to remove it", "call.40: ",
		"cache/billet-h: mapped by a run, which also asked to remove it",
		"cache/billet-i: mapped by the runs on more than one cluster",
		"cache/billet-k: mapped by the runs on more than one cluster", "call.82: ",
		"cache/billet-n: unmapped by the runs as often as they mapped it",
		"cache/billet-o: unmapped by a run whose end was not recorded", "call.A3: ", "call.B3: ", "call.C3: ", "call.D3: "} {
		if !strings.Contains(report, says) {
			t.Errorf("the report does not say %q:\n%s", says, report)
		}
	}
}

// A CALL NOT READ REFUSES THE WHOLE PLAN, wherever it sorts: it may have removed any
// image the others made, or made and mapped any. The plan is still made, so what it
// would have unmapped can be named as left.
func TestACallNotReadRefusesEveryUnmap(t *testing.T) {
	t.Parallel()

	for _, unread := range []string{"call.00", "call.05", "call.99", "zz-stray"} {
		plan := planUnmaps([]recordedCall{
			endedCall("call.01", rbdCall{created: "cache/billet-a"}),
			endedCall("call.02", rbdCall{mapped: "cache/billet-a"}),
			{name: unread},
		})

		if !strings.Contains(plan.refused, "1 recorded calls are not read ("+unread+")") {
			t.Errorf("an unread %s, refused %q", unread, plan.refused)
		}

		if _, ok := plan.unmap["cache/billet-a"]; !ok {
			t.Errorf("an unread %s: the refused plan does not name what it leaves: %+v", unread, plan.unmap)
		}
	}
}

// MORE CALLS NOT READ THAN ARE NAMED are counted, and the first named (#1664).
func TestOnlySomeCallsNotReadAreNamed(t *testing.T) {
	t.Parallel()

	var calls []recordedCall
	for i := range 11 {
		args := []string{"sparsify", fmt.Sprintf("cache/v%02d", i)}
		calls = append(calls, recordedCall{name: fmt.Sprintf("call.%02d", i), args: args, call: parseRBDCall(args)})
	}

	refused := planUnmaps(calls).refused

	for _, want := range []string{"11 recorded calls are not read", `call.07: rbd "sparsify" "cache/v07"`, "and 3 more"} {
		if !strings.Contains(refused, want) {
			t.Errorf("refused %q, want it to say %q", refused, want)
		}
	}

	if strings.Contains(refused, "cache/v08") {
		t.Errorf("refused %q names more than %d calls", refused, unreadCalls)
	}
}

// A CALL NOT READ IS NAMED BY WHAT IT ASKED (#1664): its arguments as recorded, quoted and
// bounded, with a secret's value withheld wherever rbd takes one, so the refusal says which
// shape the grammar lacks.
func TestACallNotReadIsNamedByItsArguments(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 200)

	for _, tc := range []struct {
		name string
		args []string
		want []string
		not  []string
	}{
		{
			name: "an unknown verb",
			args: []string{"--id", "billet", "sparsify", "cache/billet-a"},
			want: []string{`call.07: rbd "--id" "billet" "sparsify" "cache/billet-a"`},
		},
		{
			name: "a secret's option",
			args: []string{"--id", "billet", "--key", "AQSECRET", "--secret=AQOTHER", "ls", "cache"},
			want: []string{`"--key" "<withheld>" "--secret=<withheld>" "ls"`},
			not:  []string{"AQSECRET", "AQOTHER"},
		},
		{
			name: "a kernel map option's secret",
			args: []string{"device", "map", "--exclusive", "-o", "osd_request_timeout=300,secret=AQMAP,key=AQK", "cache/b"},
			want: []string{`"osd_request_timeout=300,secret=<withheld>,key=<withheld>"`},
			not:  []string{"AQMAP", "AQK"},
		},
		{
			name: "a kernel map option's secret, joined to its option",
			args: []string{"device", "map", "--exclusive", "-osecret=AQJOINED", "--options=key=AQEQ,ro", "cache/b"},
			want: []string{`"-osecret=<withheld>"`, `"--options=key=<withheld>,ro"`},
			not:  []string{"AQJOINED", "AQEQ"},
		},
		{
			name: "a kernel map option's secret after --options",
			args: []string{"device", "map", "--exclusive", "--options", "ro,secret=AQLONG", "cache/b"},
			want: []string{`"--options" "ro,secret=<withheld>"`},
			not:  []string{"AQLONG"},
		},
		{
			name: "a joined map option after its own option, and the parser's other spellings",
			args: []string{"device", "map", "--exclusive", "-o", "-osecret=AQA", "--options", "--options=key=AQB",
				"-o=secret=AQC", "-options=secret=AQD", "cache/b"},
			want: []string{`"-osecret=<withheld>"`, `"--options=key=<withheld>"`, `"-o=secret=<withheld>"`,
				`"-options=secret=<withheld>"`},
			not: []string{"AQA", "AQB", "AQC", "AQD"},
		},
		{
			name: "a secret's word outside an option's value, quoted as recorded",
			args: []string{"--unknown", "image-meta", "set", "cache/a", "k", "key=v,secret=w"},
			want: []string{`"key=v,secret=w"`},
		},
		{
			name: "a secret's option joined to its value",
			args: []string{"--key=AQJ", "ls", "cache"},
			want: []string{`"--key=<withheld>"`},
			not:  []string{"AQJ"},
		},
		{
			name: "a long argument",
			args: []string{"--unknown", "image-meta", "set", "cache/a", "k", long},
			want: []string{`"` + strings.Repeat("x", unreadArgLen) + `..."`},
			not:  []string{strings.Repeat("x", unreadArgLen+1)},
		},
		{
			name: "more arguments than are shown",
			args: slices.Repeat([]string{"a"}, unreadArgs+3),
			want: []string{`"a" and 3 more)`, strings.Repeat(`"a" `, unreadArgs) + "and 3 more"},
		},
		{
			name: "a control byte",
			args: []string{"sparsify", "cache\n\x1b[2Jx"},
			want: []string{`"cache\n\x1b[2Jx"`},
			not:  []string{"\n", "\x1b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if parseRBDCall(tc.args).understood {
				t.Fatalf("%q is read, so it says nothing of a call not read", tc.args)
			}

			plan := planUnmaps([]recordedCall{
				endedCall("call.01", rbdCall{created: "cache/billet-a"}),
				{name: "call.07", args: tc.args, call: parseRBDCall(tc.args)},
			})

			for _, w := range tc.want {
				if !strings.Contains(plan.refused, w) {
					t.Errorf("refused %q, want it to say %q", plan.refused, w)
				}
			}

			for _, n := range tc.not {
				if strings.Contains(plan.refused, n) {
					t.Errorf("refused %q quotes %q", plan.refused, n)
				}
			}
		})
	}
}

// A RUN THAT TAKES THE STORE'S LOCKS IS READ WHOLE (#1664): the store creates each lock
// image on its first use and answers an error for one already there, so every run on a
// cluster that holds them asks a create no other image is named like, and a plan that
// could not read it refused every unmap. Read through the parser as the records are, the
// run's own clone is unmapped, and a lock image is never, whether its create here was
// refused or made it: every party on its pool shares it by name.
func TestARunThatTakesTheStoresLocksIsReadWhole(t *testing.T) {
	t.Parallel()

	id := []string{"--id", "billet", "--conf", "/var/tmp/test/ceph.conf", "--keyring", "/var/tmp/test/k"}
	call := func(name string, status int, args ...string) recordedCall {
		return recordedCall{name: name, done: true, status: status, call: parseRBDCall(append(slices.Clone(id), args...))}
	}

	plan := planUnmaps([]recordedCall{
		call("call.01", 1, "create", "testimages/.golden-generation-lock", "--size", "1", "--image-feature", "layering"),
		call("call.02", 0, "lock", "add", "testimages/.golden-generation-lock", "cookie"),
		call("call.03", 0, "create", "testimages/.publish-lock", "--size", "1", "--image-feature", "layering"),
		call("call.04", 1, "create", "testcache/.cache-index", "--size", "1", "--image-feature", "layering"),
		call("call.05", 0, "clone", "testimages/g@1", "testcache/billet-l1"),
		call("call.06", 0, "device", "map", "testcache/billet-l1"),
		// A LOCK IMAGE ANOTHER HOLDER MADE, its create here refused, is never the run's: a
		// map of it is reported, never unmapped.
		call("call.07", 0, "device", "map", "testcache/.cache-index"),
		call("call.08", 0, "device", "map", "testimages/.publish-lock"),
	})

	if plan.refused != "" {
		t.Fatalf("a run taking the store's locks was refused: %s", plan.refused)
	}

	if len(plan.unmap) != 1 || plan.unmap["testcache/billet-l1"].maps != 1 {
		t.Fatalf("the plan unmaps %v, want the run's clone once and nothing else", plan.unmap)
	}

	for _, want := range []string{
		"call.07: a map of testcache/.cache-index, which no call recorded before it made on its cluster",
		"call.08: a map of testimages/.publish-lock, which no call recorded before it made on its cluster",
	} {
		if !slices.Contains(plan.report, want) {
			t.Errorf("the plan reports %q, want %q", plan.report, want)
		}
	}
}

// A PIN DECIDES A CALL'S CLUSTER (#2369): an image made under one is unmapped where it was mapped under
// that one, by an unmap under it too, and never where it was mapped under another through the same conf.
func TestAPinnedRunsMapIsUndoneOnlyUnderItsOwnPin(t *testing.T) {
	t.Parallel()

	call := func(name, monitors string, args ...string) recordedCall {
		pinned := append([]string{"-m", monitors, "--id", "billet", "--conf", "/var/tmp/test/ceph.conf"}, args...)

		return recordedCall{name: name, done: true, call: parseRBDCall(pinned)}
	}

	plan := planUnmaps([]recordedCall{
		call("call.01", "a:3300", "clone", "testimages/g@1", "testcache/billet-l1"),
		call("call.02", "a:3300", "device", "map", "testcache/billet-l1"),
		call("call.03", "a:3300", "clone", "testimages/g@1", "testcache/billet-l2"),
		call("call.04", "b:3300", "device", "map", "testcache/billet-l2"),
	})

	if plan.refused != "" {
		t.Fatalf("a pinned run was refused: %s", plan.refused)
	}

	own, other := plan.unmap["testcache/billet-l1"], plan.unmap["testcache/billet-l2"]
	if own.maps != 1 || !slices.Equal(own.identity[:2], []string{"-m", "a:3300"}) || other.maps != 0 {
		t.Errorf("the plan unmaps %+v, want only the map under the pin its image was made under, by that pin", plan.unmap)
	}
}

// ONE NAME MAPPED UNDER TWO PINS, OR PINNED AND NOT, IS LEFT: an unmap by its spec takes whichever device the
// kernel lists first, and the kernel's table does not say which cluster a device is of.
func TestAnImageMappedUnderTwoPinsIsLeft(t *testing.T) {
	t.Parallel()

	const spec = "testcache/billet-l1"

	call := func(name, monitors string, args ...string) recordedCall {
		id := []string{"--id", "billet", "--conf", "/var/tmp/test/ceph.conf"}
		if monitors != "" {
			id = append([]string{"-m", monitors}, id...)
		}

		return recordedCall{name: name, done: true, call: parseRBDCall(append(id, args...))}
	}

	for name, pins := range map[string][2]string{
		"another pin":                {"a:3300", "b:3300"},
		"made pinned, then not":      {"a:3300", ""},
		"made unpinned, then pinned": {"", "a:3300"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			plan := planUnmaps([]recordedCall{
				call("call.01", pins[0], "clone", "testimages/g@1", spec),
				call("call.02", pins[0], "device", "map", spec),
				call("call.03", pins[1], "device", "map", spec),
			})

			if plan.refused != "" || len(plan.unmap) != 0 {
				t.Fatalf("the plan unmaps %+v (refused %q), want nothing of a name mapped on two clusters",
					plan.unmap, plan.refused)
			}

			if want := spec + ": mapped by the runs on more than one cluster"; !slices.Contains(plan.report, want) {
				t.Errorf("the plan reports %q, want %q", plan.report, want)
			}
		})
	}
}
