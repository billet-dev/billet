package realsandbox

import (
	"slices"
	"strings"
	"testing"
)

// BILLET'S OWN rbd CALLS ARE READ, AND NOTHING ELSE IS: each shape ceph.Client gives
// (identity first, a pool by -p, a snapshot's spec, the blocklist option's value)
// says what it made, mapped or took away, and on which cluster; a shape it does not
// give, or an argument that could hide a second field, is not read at all, so nothing
// it names is undone.
func TestARecordedRBDCallIsReadOnlyInBilletsGrammar(t *testing.T) {
	t.Parallel()

	id := []string{"--id", "billet", "--conf", "/etc/ceph/ceph.conf", "--keyring", "/etc/ceph/k"}
	conf := "/etc/ceph/ceph.conf"
	with := func(args ...string) []string { return append(slices.Clone(id), args...) }

	for _, tc := range []struct {
		name string
		args []string
		want rbdCall
	}{
		{"clone", with("clone", "images/g@1", "cache/billet-l1"),
			rbdCall{understood: true, created: "cache/billet-l1", conf: conf, identity: id}},
		{"create", with("create", "cache/cache-v-a", "--size", "64M", "--image-feature", "layering"),
			rbdCall{understood: true, created: "cache/cache-v-a", conf: conf, identity: id}},
		{"create by -p", with("-p", "images", "create", "g2", "--size", "1"),
			rbdCall{understood: true, created: "images/g2", conf: conf, identity: id}},
		{"import", with("import", "--image-feature", "layering", "-", "cache/golden-x"),
			rbdCall{understood: true, created: "cache/golden-x", conf: conf, identity: id}},
		{"cp", []string{"cp", "a/b", "a/c"}, rbdCall{understood: true, created: "a/c"}},
		{"map", with("device", "map", "-o", "osd_request_timeout=300", "cache/billet-l1"),
			rbdCall{understood: true, mapped: "cache/billet-l1", conf: conf, identity: id}},
		{"a read-only map of a snapshot", with("device", "map", "-o", "x=1", "--read-only", "images/g@1"),
			rbdCall{understood: true, mapped: "images/g@1", conf: conf, identity: id}},
		{"rm", with("rm", "cache/billet-l1"), rbdCall{understood: true, removed: "cache/billet-l1", conf: conf, identity: id}},
		{"trash mv", with("trash", "mv", "cache/billet-l1"),
			rbdCall{understood: true, removed: "cache/billet-l1", conf: conf, identity: id}},
		{"rename", []string{"rename", "cache/billet-l1", "cache/golden-l1"},
			rbdCall{understood: true, removed: "cache/billet-l1", renamed: "cache/golden-l1"}},
		{"the blocklist option", with("--rbd_blocklist_on_break_lock", "false", "snap", "create", "cache/x@g1"),
			rbdCall{understood: true, conf: conf, identity: id}},
		{"a listing", with("--format", "json", "device", "list"), rbdCall{understood: true, conf: conf, identity: id}},
		{"no pool", []string{"create", "image", "--size", "1"}, rbdCall{}},
		{"a namespace in the spec", []string{"create", "a/ns/c", "--size", "1"}, rbdCall{}},
		{"a namespace option", []string{"--namespace", "ns", "create", "a/b"}, rbdCall{}},
		{"a pool twice", []string{"-p", "a", "create", "a/b"}, rbdCall{}},
		{"a pool for a clone", []string{"-p", "a", "clone", "b@1", "c"}, rbdCall{}},
		{"an unknown option", []string{"--whatever", "create", "a/b"}, rbdCall{}},
		{"an option with =", []string{"--id=x", "device", "map", "a/b"}, rbdCall{}},
		{"an identity twice", []string{"--id", "x", "--id", "y", "device", "map", "a/b"}, rbdCall{}},
		{"an empty identity", []string{"--id", "", "device", "map", "a/b"}, rbdCall{}},
		{"an option for a value", []string{"--id", "--conf", "device", "map", "a/b"}, rbdCall{}},
		{"the blocklist option bare", []string{"--rbd_blocklist_on_break_lock", "map", "a/b"}, rbdCall{}},
		{"an unknown verb that maps", []string{"nbd", "map", "a/b"}, rbdCall{}},
		{"a value hiding a tab", []string{"create", "a/b\tc"}, rbdCall{}},
		{"a value hiding a newline", []string{"device", "map", "a/b\ncache/billet-x"}, rbdCall{}},
		{"a clone with no target", []string{"clone", "a/b@1"}, rbdCall{}},
		{"an import naming no image", []string{"import", "/tmp/f"}, rbdCall{}},
		{"a map of two", []string{"device", "map", "a/b", "a/c"}, rbdCall{}},
		{"a value option at the end", []string{"create", "a/b", "--size"}, rbdCall{}},
		{"a created snapshot", []string{"create", "a/b@s"}, rbdCall{}},
	} {
		got := parseRBDCall(tc.args)
		if got.understood != tc.want.understood || got.created != tc.want.created || got.mapped != tc.want.mapped ||
			got.removed != tc.want.removed || got.renamed != tc.want.renamed || got.conf != tc.want.conf ||
			!slices.Equal(got.identity, tc.want.identity) {
			t.Errorf("%s: %q read as %+v, want %+v", tc.name, tc.args, got, tc.want)
		}
	}
}

// AN INTENT IS READ ONLY WHOLE: at least one argument, every one NUL-terminated, nothing
// after the last.
func TestARecordedIntentIsReadOnlyWhole(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string][]string{
		"device\x00map\x00": {"device", "map"},
		"a\x00\x00":         {"a", ""},
	} {
		got, ok := splitIntent([]byte(raw))
		if !ok || !slices.Equal(got, want) {
			t.Errorf("%q split as %q, %v; want %q", raw, got, ok, want)
		}
	}

	for _, raw := range []string{"", "device\x00map", "a"} {
		if got, ok := splitIntent([]byte(raw)); ok {
			t.Errorf("%q, cut short, was read as %q", raw, got)
		}
	}
}

// ONLY AN IMAGE THE RUNS MADE AND MAPPED IS UNMAPPED, in the order the calls were made:
// by its spec, on the cluster it was made on, as often as it was mapped, with its last
// map's identity. A snapshot's map, an image no call made or made on another cluster,
// an image made by a call that did not end well, an image taken from its name after
// its map, a map that failed, and a call not read are never undone.
func TestOnlyWhatTheRunsMadeAndMappedIsUnmapped(t *testing.T) {
	t.Parallel()

	ended := func(name string, call rbdCall) recordedCall {
		call.understood = true

		return recordedCall{name: name, done: true, call: call}
	}
	running := func(name string, call rbdCall) recordedCall {
		call.understood = true

		return recordedCall{name: name, ran: true, call: call}
	}
	failed := func(name string, call rbdCall) recordedCall {
		call.understood = true

		return recordedCall{name: name, done: true, status: 1, call: call}
	}

	// THE NAMES ARE THE ORDER: the plan reads them sorted, whatever order they come in.
	plan := planUnmaps([]recordedCall{
		ended("call.09", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "last"}}),
		ended("call.01", rbdCall{created: "cache/billet-a"}),
		running("call.02", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "first"}}),
		failed("call.03", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "failed"}}),
		failed("call.10", rbdCall{created: "cache/billet-b"}),
		ended("call.11", rbdCall{mapped: "cache/billet-b"}),
		running("call.12", rbdCall{created: "cache/billet-c"}),
		ended("call.13", rbdCall{mapped: "cache/billet-c"}),
		ended("call.14", rbdCall{mapped: "cache/prod-volume"}),
		ended("call.15", rbdCall{mapped: "images/g@1"}),
		{name: "call.16"},
		ended("call.20", rbdCall{created: "cache/billet-d", conf: "/tmp/a.conf"}),
		ended("call.21", rbdCall{mapped: "cache/billet-d", conf: "/etc/ceph/ceph.conf"}),
		ended("call.30", rbdCall{created: "cache/billet-e"}),
		ended("call.31", rbdCall{mapped: "cache/billet-e"}),
		ended("call.32", rbdCall{removed: "cache/billet-e"}),
		ended("call.40", rbdCall{mapped: "cache/billet-f"}),
		ended("call.41", rbdCall{created: "cache/billet-f"}),
		ended("call.50", rbdCall{created: "cache/billet-g"}),
		ended("call.51", rbdCall{removed: "cache/billet-g", renamed: "cache/golden-g"}),
		ended("call.52", rbdCall{mapped: "cache/golden-g", identity: []string{"--id", "g"}}),
	})

	want := map[string]unmap{
		"cache/billet-a": {identity: []string{"--id", "last"}, maps: 2},
		"cache/golden-g": {identity: []string{"--id", "g"}, maps: 1},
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
		"call.16: a call this teardown does not read", "call.21: ", "cache/billet-e: mapped by a run and then taken",
		"call.40: "} {
		if !strings.Contains(report, says) {
			t.Errorf("the report does not say %q:\n%s", says, report)
		}
	}
}
