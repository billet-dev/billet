package realsandbox

import (
	"slices"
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
