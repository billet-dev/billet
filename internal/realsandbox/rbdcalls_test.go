package realsandbox

import (
	"slices"
	"strings"
	"testing"
)

// BILLET'S OWN rbd CALLS ARE READ, AND NOTHING ELSE IS: each shape ceph.Client gives
// (identity first, a pool by -p, a snapshot's spec, the blocklist option's value)
// says what it made or mapped, and a shape it does not give, or an argument that
// could hide a second field, is not read at all, so nothing it names is undone.
func TestARecordedRBDCallIsReadOnlyInBilletsGrammar(t *testing.T) {
	t.Parallel()

	id := []string{"--id", "billet", "--conf", "/etc/ceph/ceph.conf", "--keyring", "/etc/ceph/k"}

	for _, tc := range []struct {
		name            string
		args            []string
		understood      bool
		created, mapped string
		identity        []string
	}{
		{"clone", append(slices.Clone(id), "clone", "images/g@1", "cache/billet-l1"), true, "cache/billet-l1", "", id},
		{"create", append(slices.Clone(id), "create", "cache/cache-v-a", "--size", "64M", "--image-feature", "layering"),
			true, "cache/cache-v-a", "", id},
		{"create by -p", append(slices.Clone(id), "-p", "images", "create", "g2", "--size", "1"), true, "images/g2", "", id},
		{"import", append(slices.Clone(id), "import", "--image-feature", "layering", "-", "cache/golden-x"),
			true, "cache/golden-x", "", id},
		{"cp", []string{"cp", "a/b", "a/c"}, true, "a/c", "", nil},
		{"a namespace", []string{"create", "a/ns/c", "--size", "1"}, true, "a/ns/c", "", nil},
		{"map", append(slices.Clone(id), "device", "map", "-o", "osd_request_timeout=300", "cache/billet-l1"),
			true, "", "cache/billet-l1", id},
		{"a read-only map of a snapshot", append(slices.Clone(id), "device", "map", "-o", "x=1", "--read-only",
			"images/g@1"), true, "", "images/g@1", id},
		{"the blocklist option", append(slices.Clone(id), "--rbd_blocklist_on_break_lock", "false", "snap", "create",
			"cache/x@g1"), true, "", "", id},
		{"a listing", append(slices.Clone(id), "--format", "json", "device", "list"), true, "", "", id},
		{"no pool", []string{"create", "image", "--size", "1"}, false, "", "", nil},
		{"an unknown option", []string{"--whatever", "create", "a/b"}, false, "", "", nil},
		{"an option with =", []string{"--id=x", "device", "map", "a/b"}, false, "", "", nil},
		{"a value hiding a tab", []string{"create", "a/b\tc"}, false, "", "", nil},
		{"a value hiding a newline", []string{"device", "map", "a/b\ncache/billet-x"}, false, "", "", nil},
		{"a clone with no target", []string{"clone", "a/b@1"}, false, "", "", nil},
		{"an import naming no image", []string{"import", "/tmp/f"}, false, "", "", nil},
		{"a map of two", []string{"device", "map", "a/b", "a/c"}, false, "", "", nil},
		{"a value option at the end", []string{"create", "a/b", "--size"}, false, "", "", nil},
		{"a created snapshot", []string{"create", "a/b@s"}, false, "", "", nil},
	} {
		got := parseRBDCall(tc.args)
		if got.understood != tc.understood || got.created != tc.created || got.mapped != tc.mapped ||
			!slices.Equal(got.identity, tc.identity) {
			t.Errorf("%s: %q read as %+v, want understood=%v created=%q mapped=%q identity=%q", tc.name, tc.args, got,
				tc.understood, tc.created, tc.mapped, tc.identity)
		}
	}
}

// AN INTENT IS READ ONLY WHOLE: every argument NUL-terminated, nothing after the last.
func TestARecordedIntentIsReadOnlyWhole(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string][]string{
		"":                  nil,
		"device\x00map\x00": {"device", "map"},
		"a\x00\x00":         {"a", ""},
	} {
		got, ok := splitIntent([]byte(raw))
		if !ok || !slices.Equal(got, want) {
			t.Errorf("%q split as %q, %v; want %q", raw, got, ok, want)
		}
	}

	for _, raw := range []string{"device\x00map", "a"} {
		if got, ok := splitIntent([]byte(raw)); ok {
			t.Errorf("%q, cut short, was read as %q", raw, got)
		}
	}
}

// ONLY AN IMAGE THE RUNS MADE AND MAPPED IS UNMAPPED, by its spec with its map's
// identity; a snapshot's map, an image no call made, an image made by a call that did
// not end well, and a call not read are reported and never undone.
func TestOnlyWhatTheRunsMadeAndMappedIsUnmapped(t *testing.T) {
	t.Parallel()

	made := func(name, spec string, done bool, status int) recordedCall {
		return recordedCall{name: name, done: done, status: status,
			call: rbdCall{understood: true, created: spec}}
	}
	mapped := func(name, spec string, identity ...string) recordedCall {
		return recordedCall{name: name, call: rbdCall{understood: true, mapped: spec, identity: identity}}
	}

	plan := planUnmaps([]recordedCall{
		made("c1", "cache/billet-a", true, 0),
		mapped("m1", "cache/billet-a", "--id", "billet"),
		mapped("m2", "cache/billet-a", "--id", "other"),
		made("c2", "cache/billet-b", true, 1),
		mapped("m3", "cache/billet-b"),
		made("c3", "cache/billet-c", false, 0),
		mapped("m4", "cache/billet-c"),
		mapped("m5", "cache/prod-volume"),
		mapped("m6", "images/g@1"),
		{name: "x1", call: rbdCall{}},
	})

	if len(plan.unmap) != 1 || !slices.Equal(plan.unmap["cache/billet-a"], []string{"--id", "billet"}) {
		t.Errorf("unmaps %v, want cache/billet-a alone with its first map's identity", plan.unmap)
	}

	report := strings.Join(plan.report, "\n")
	for _, want := range []string{"m3: ", "m4: ", "m5: ", "m6: a map of the snapshot", "x1: a call this teardown does not read"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not say %q:\n%s", want, report)
		}
	}
}
