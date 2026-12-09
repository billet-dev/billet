package realsandbox

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/store/ceph"
)

// BILLET'S OWN rbd CALLS ARE READ, AND NOTHING ELSE IS: each shape ceph.Client gives
// (identity first, a pool by -p, a snapshot's spec, the blocklist option's value)
// says what it made, mapped or took away, and on which cluster; a shape it does not
// give, or an argument that could hide a second field, is not read at all, so a plan
// of its calls undoes nothing.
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
		{"the store's generation lock", with("create", "images/.golden-generation-lock", "--size", "1",
			"--image-feature", "layering"),
			rbdCall{understood: true, created: "images/.golden-generation-lock", conf: conf, identity: id}},
		{"the store's publish lock", with("create", "images/.publish-lock", "--size", "1", "--image-feature", "layering"),
			rbdCall{understood: true, created: "images/.publish-lock", conf: conf, identity: id}},
		{"the store's cache index", with("create", "cache/.cache-index", "--size", "1", "--image-feature", "layering"),
			rbdCall{understood: true, created: "cache/.cache-index", conf: conf, identity: id}},
		{"create by -p", with("-p", "images", "create", "g2", "--size", "1", "--object-size", "4M"),
			rbdCall{understood: true, created: "images/g2", conf: conf, identity: id}},
		{"import", with("import", "--image-feature", "layering", "-", "cache/golden-x"),
			rbdCall{understood: true, created: "cache/golden-x", conf: conf, identity: id}},
		{"map", with("device", "map", "-o", "osd_request_timeout=300", "cache/billet-l1"),
			rbdCall{understood: true, mapped: "cache/billet-l1", conf: conf, identity: id}},
		{"a read-only map of a snapshot", with("device", "map", "-o", "x=1", "--read-only", "images/g@1"),
			rbdCall{understood: true, mapped: "images/g@1", conf: conf, identity: id}},
		{"rm", with("rm", "cache/billet-l1"), rbdCall{understood: true, removed: "cache/billet-l1", conf: conf, identity: id}},
		{"trash mv", with("--rbd_blocklist_on_break_lock", "false", "trash", "mv", "cache/billet-l1"),
			rbdCall{understood: true, removed: "cache/billet-l1", conf: conf, identity: id}},
		{"rename", []string{"rename", "cache/billet-l1", "cache/golden-l1"},
			rbdCall{understood: true, removed: "cache/billet-l1", renamed: "cache/golden-l1"}},
		{"a listing", with("--format", "json", "device", "list"), rbdCall{understood: true, conf: conf, identity: id}},
		{"an unmap", with("device", "unmap", "cache/billet-l1"),
			rbdCall{understood: true, unmaps: true, unmapped: "cache/billet-l1", conf: conf, identity: id}},
		{"an unmap by a device", with("device", "unmap", "/dev/rbd3"),
			rbdCall{understood: true, unmaps: true, conf: conf, identity: id}},
		{"an unmap of a spec billet never gives", []string{"device", "unmap", "a/ns/b"}, rbdCall{}},
		{"an unmap by its short verb", []string{"unmap", "cache/billet-l1"},
			rbdCall{understood: true, unmaps: true, unmapped: "cache/billet-l1"}},
		{"an unmap beside an image option", []string{"-p", "cache", "device", "unmap", "--image", "billet-a", "billet-b"},
			rbdCall{}},
		{"an unmap of one spec beside an image option", []string{"device", "unmap", "--image", "billet-a", "cache/other"},
			rbdCall{}},
		{"an unmap of nothing", []string{"device", "unmap"}, rbdCall{}},
		{"an unmap of two", []string{"device", "unmap", "cache/a", "cache/b"}, rbdCall{}},
		{"a bare unmap", []string{"unmap"}, rbdCall{}},
		{"an unmap by a device beside a pool", []string{"-p", "cache", "device", "unmap", "/dev/rbd3"}, rbdCall{}},
		{"a restore makes nothing of the runs'", with("trash", "restore", "-p", "cache", "--image-id", "ab12", "--image", "x"),
			rbdCall{understood: true, conf: conf, identity: id}},
		{"an image named by option, beside a create", []string{"create", "--image", "foo", "cache/bar"}, rbdCall{}},
		{"an image id beside a map", []string{"--image-id", "ab12", "device", "map", "cache/bar"}, rbdCall{}},
		{"a snapshot id beside a removal", []string{"rm", "--snap-id", "4", "cache/bar"}, rbdCall{}},
		{"no pool", []string{"create", "image", "--size", "1"}, rbdCall{}},
		{"a namespace in the spec", []string{"create", "a/ns/c", "--size", "1"}, rbdCall{}},
		{"a namespace option", []string{"--namespace", "ns", "create", "a/b"}, rbdCall{}},
		{"a pool twice", []string{"-p", "a", "create", "a/b"}, rbdCall{}},
		{"-p given twice", []string{"-p", "a", "-p", "b", "create", "c"}, rbdCall{}},
		{"a pool for a clone", []string{"-p", "a", "clone", "b@1", "c"}, rbdCall{}},
		{"a spelling billet never gives", []string{"-c", "/x.conf", "device", "map", "a/b"}, rbdCall{}},
		{"--pool", []string{"--pool", "a", "create", "b"}, rbdCall{}},
		{"an unknown option", []string{"--whatever", "create", "a/b"}, rbdCall{}},
		{"an option with =", []string{"--id=x", "device", "map", "a/b"}, rbdCall{}},
		{"an identity twice", []string{"--id", "x", "--id", "y", "device", "map", "a/b"}, rbdCall{}},
		{"a conf twice", []string{"--conf", "/a", "--conf", "/b", "device", "map", "a/b"}, rbdCall{}},
		{"an empty identity", []string{"--id", "", "device", "map", "a/b"}, rbdCall{}},
		{"an option for a value", []string{"--id", "--conf", "device", "map", "a/b"}, rbdCall{}},
		{"the blocklist option bare", []string{"--rbd_blocklist_on_break_lock", "map", "a/b"}, rbdCall{}},
		{"an unknown verb that maps", []string{"nbd", "map", "a/b"}, rbdCall{}},
		{"an alias billet never gives", []string{"mv", "a/b", "a/c"}, rbdCall{}},
		{"a value hiding a tab", []string{"create", "a/b\tc"}, rbdCall{}},
		{"a value hiding a newline", []string{"device", "map", "a/b\ncache/billet-x"}, rbdCall{}},
		{"a clone with no target", []string{"clone", "a/b@1"}, rbdCall{}},
		{"an import naming no image", []string{"import", "/tmp/f"}, rbdCall{}},
		{"a map of two", []string{"device", "map", "a/b", "a/c"}, rbdCall{}},
		{"a value option at the end", []string{"create", "a/b", "--size"}, rbdCall{}},
		{"a created snapshot", []string{"create", "a/b@s"}, rbdCall{}},
		{"a dot name no lock has", []string{"create", "a/.lock", "--size", "1"}, rbdCall{}},
		{"a lock's name as a pool", []string{"create", ".publish-lock/b", "--size", "1"}, rbdCall{}},
		{"a lock's name with a snapshot", []string{"map", "a/.golden-generation-lock@s"}, rbdCall{}},
		{"a lock's name with more after it", []string{"create", "a/.publish-lock.x", "--size", "1"}, rbdCall{}},
	} {
		got := parseRBDCall(tc.args)
		if got.understood != tc.want.understood || got.created != tc.want.created || got.mapped != tc.want.mapped ||
			got.unmaps != tc.want.unmaps || got.unmapped != tc.want.unmapped ||
			got.removed != tc.want.removed || got.renamed != tc.want.renamed || got.conf != tc.want.conf ||
			!slices.Equal(got.identity, tc.want.identity) {
			t.Errorf("%s: %q read as %+v, want %+v", tc.name, tc.args, got, tc.want)
		}
	}
}

// EVERY SHAPE BILLET'S CEPH STORE GIVES rbd IS READ, as it gives it (internal/store/ceph's
// rbdCmd, rbdCmdWithin, rbdMap and streamWithin, with ceph.Client.identity first and
// --format json where it asks for JSON): one it is not would refuse every teardown's
// plan of a run that gave it, and the teardown would unmap nothing.
func TestEveryShapeTheStoreGivesIsRead(t *testing.T) {
	t.Parallel()

	const h = "0123456789abcdef"

	for _, shape := range []string{
		"-p images image-meta get g key",
		"-p images image-meta list g",
		"image-meta get cache/i key",
		"--rbd_blocklist_on_break_lock false image-meta set cache/i key value",
		"--rbd_blocklist_on_break_lock false image-meta remove cache/i key",
		"image-meta remove cache/i key",
		"create cache/i --size 64M --image-feature layering,exclusive-lock,object-map,fast-diff",
		"create cache/lock --size 1",
		"create images/.publish-lock --size 1 --image-feature layering",
		"create cache/.cache-index --size 1 --image-feature layering",
		"create images/.golden-generation-lock --size 1 --image-feature layering",
		"lock add images/.golden-generation-lock cookie",
		"-p images create g --size 100M --object-size 4M",
		"info cache/i",
		"info cache/i@gen",
		"-p images info g",
		"-p cache --image-id " + h + " info",
		"--rbd_blocklist_on_break_lock false snap create cache/i@gen",
		"-p images snap create g@gen",
		"--rbd_blocklist_on_break_lock false snap rm cache/i@gen",
		"-p images snap rm g@gen",
		"snap rm images/g@gen",
		"--rbd_blocklist_on_break_lock false snap purge cache/i",
		"snap ls cache/i",
		"-p images snap ls g",
		"snap ls --all cache/i",
		"snap ls --all -p cache --image-id " + h,
		"snap unprotect cache/i@s",
		"clone cache/i@s cache/j --image-feature layering",
		"clone images/g@1 cache/billet-l1",
		"--rbd_blocklist_on_break_lock false flatten cache/i",
		"--rbd_blocklist_on_break_lock false rm cache/i",
		"rm cache/i",
		"--rbd_blocklist_on_break_lock false trash mv cache/i",
		"trash list cache",
		"--rbd_blocklist_on_break_lock false trash rm cache/" + h,
		"trash restore -p cache --image-id " + h + " --image claim",
		"-p cache ls",
		"resize --size 100M cache/billet-l1",
		"-p images resize --size 100M g",
		"device map -o osd_request_timeout=300 cache/i",
		"device map -o osd_request_timeout=300 --read-only images/g@1",
		"device unmap /dev/rbd3",
		"device unmap cache/i",
		"device list",
		"--rbd_blocklist_on_break_lock false rename cache/a cache/b",
		"children cache/i",
		"children -p cache --image-id " + h,
		"children --all cache/i --snap-id 4",
		"children --all cache/i@s",
		"status cache/i",
		"diff --from-snap s cache/i",
		"--rbd_blocklist_on_break_lock false lock rm cache/i client.4 locker",
		"lock add cache/i cookie",
		"lock ls cache/i",
		"import --image-feature layering - cache/golden-x",
		"export cache/golden-x -",
		"--format json config pool list cache",
		// THE REAL TESTS' OWN CALLS, beside the store's (internal/e2e's real*_linux_test.go and
		// the firecracker provider's realfirecracker_test.go).
		"trash ls --format json cache",
		"--format json trash ls --all cache",
		"--rbd_blocklist_on_break_lock false rm cache/v",
		"--rbd_blocklist_on_break_lock false trash rm cache/" + h,
		"--rbd_blocklist_on_break_lock false snap purge cache/g",
		"--format json ls cache",
		"--format json info images/g",
		"--rbd_blocklist_on_break_lock false snap rm cache/g@1",
	} {
		for _, prefix := range [][]string{
			{"--id", "billet"},
			{"--id", "billet", "--conf", "/etc/ceph/ceph.conf", "--keyring", "/etc/ceph/k", "--format", "json"},
			{"--keyring", "/etc/ceph/k", "--id", "billet"},
		} {
			// --format ONCE, as every caller gives it.
			if slices.Contains(prefix, "--format") && strings.Contains(shape, "--format") {
				continue
			}

			args := append(slices.Clone(prefix), strings.Fields(shape)...)
			if !parseRBDCall(args).understood {
				t.Errorf("the store's %q is not read", args)
			}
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

// THE LOCK IMAGES READ ARE THE STORE'S, EVERY ONE: each constant internal/store/ceph's own
// source declares whose value begins with a dot is a lock image's name, and the list is
// exactly those, so a lock the store adds or renames fails here rather than refusing every
// teardown of a run that takes it (#1664, where .cache-index was first left out).
func TestTheLockImagesReadAreTheStores(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob(filepath.Join("..", "store", "ceph", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("list the store's source: %d files, %v", len(files), err)
	}

	var declared []string

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}

			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}

				for _, value := range vs.Values {
					lit, ok := value.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}

					if v, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(v, ".") {
						declared = append(declared, v)
					}
				}
			}
		}
	}

	slices.Sort(declared)

	// THE STORE'S EXPORTED NAMES TOO, which keep this test an importer of the store, so a
	// change to its source selects it (scripts/verify_readers_test.go's notReads).
	read := slices.Sorted(slices.Values(rbdLockImages))
	if !slices.Equal(read, declared) || !slices.Contains(declared, ceph.LockImageName) ||
		!slices.Contains(declared, ceph.GenerationLockName) {
		t.Fatalf("realsandbox reads the lock images %q, and the store declares %q", read, declared)
	}
}
