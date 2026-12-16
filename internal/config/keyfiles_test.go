package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TWO SPELLINGS OF ONE KEY FILE ARE FOUND ON THE HOST (#2015): through a linked directory, a hard link, a `..`
// after a link (which the kernel reads after the link, and a cleaned path before it), and for a key that is
// missing, through its directory resolved, a missing directory under a link, or a dangling link; distinct
// files are distinct.
func TestTwoSpellingsOfOneKeyFileAreFound(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	realDir := filepath.Join(dir, "realDir")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(dir, "linked")
	if err := os.Symlink(realDir, linked); err != nil {
		t.Fatal(err)
	}
	runner := filepath.Join(realDir, "app.pem")
	other := filepath.Join(realDir, "other.pem")
	for _, p := range []string{runner, other} {
		if err := os.WriteFile(p, []byte("key"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hard := filepath.Join(dir, "hard.pem")
	if err := os.Link(runner, hard); err != nil {
		t.Fatal(err)
	}
	// realDir/sub, and a link to it: link/../app.pem is realDir/app.pem to the kernel, and dir/app.pem cleaned.
	if err := os.Mkdir(filepath.Join(realDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	toSub := filepath.Join(dir, "tosub")
	if err := os.Symlink(filepath.Join(realDir, "sub"), toSub); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "dangling.pem")
	if err := os.Symlink(filepath.Join(realDir, "later.pem"), dangling); err != nil {
		t.Fatal(err)
	}

	kp := func(where, path string) KeyPath { return KeyPath{Where: where, Path: path} }
	for name, tc := range map[string]struct {
		paths []KeyPath
		want  string
	}{
		"a linked directory": {[]KeyPath{kp("github.private_key_path", runner),
			kp("github.comments_app.private_key_path", filepath.Join(linked, "app.pem"))},
			"github.private_key_path and github.comments_app.private_key_path are one file"},
		"a hard link": {[]KeyPath{kp("github.private_key_path", runner),
			kp("github.workspaces_app.private_key_path", hard)},
			"github.private_key_path and github.workspaces_app.private_key_path are one file"},
		"a missing key through a link": {[]KeyPath{kp("github.workspaces_app.private_key_path",
			filepath.Join(realDir, "gone.pem")), kp("github.comments_app.private_key_path", filepath.Join(linked, "gone.pem"))},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are one file"},
		"a dot-dot after a link": {[]KeyPath{kp("github.private_key_path", runner),
			kp("github.comments_app.private_key_path", toSub+"/../app.pem")},
			"github.private_key_path and github.comments_app.private_key_path are one file"},
		"a dot-dot after a link to a missing key": {[]KeyPath{kp("github.workspaces_app.private_key_path",
			filepath.Join(realDir, "absent.pem")), kp("github.comments_app.private_key_path", toSub+"/../absent.pem")},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are one file"},
		"a missing directory through a link": {[]KeyPath{kp("github.workspaces_app.private_key_path",
			filepath.Join(realDir, "missing", "k.pem")), kp("github.comments_app.private_key_path",
			filepath.Join(linked, "missing", "k.pem"))},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are one file"},
		"a dangling link": {[]KeyPath{kp("github.workspaces_app.private_key_path", dangling),
			kp("github.comments_app.private_key_path", filepath.Join(realDir, "later.pem"))},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are one file"},
		"a dot inside a missing directory": {[]KeyPath{kp("github.workspaces_app.private_key_path",
			realDir+"/new/./key.pem"), kp("github.comments_app.private_key_path", realDir+"/new/key.pem")},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are one file"},
		"a doubled separator inside a missing directory": {[]KeyPath{kp("github.workspaces_app.private_key_path",
			realDir+"/fresh//key.pem"), kp("github.comments_app.private_key_path", realDir+"/fresh/key.pem")},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are one file"},
		"a missing key where another's directory would be": {[]KeyPath{kp("github.workspaces_app.private_key_path",
			filepath.Join(realDir, "keys", "app")), kp("github.comments_app.private_key_path",
			filepath.Join(realDir, "keys", "app", "comments.pem"))},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are a file and the " +
				"directory"},
		"two missing keys of one name in two directories": {[]KeyPath{kp("github.workspaces_app.private_key_path",
			filepath.Join(realDir, "k.pem")), kp("github.comments_app.private_key_path", filepath.Join(realDir, "sub", "k.pem"))},
			""},
		"distinct files": {[]KeyPath{kp("github.private_key_path", runner),
			kp("github.comments_app.private_key_path", other), kp("github.workspaces_app.private_key_path",
				filepath.Join(realDir, "gone.pem"))}, ""},
	} {
		shared, unread := SharedKeyFiles(tc.paths)
		got := strings.Join(shared, "; ")
		if len(unread) != 0 || (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: shared %q, unread %v; want %q", name, got, unread, tc.want)
		}
	}

	// COULD-NOT-TELL, NEVER DISTINCT: names under one directory differing only in case (one file on a
	// case-insensitive volume), and a path naming a directory, which no key is created at.
	for name, paths := range map[string][]KeyPath{
		"names differing in case": {kp("github.workspaces_app.private_key_path", filepath.Join(realDir, "Case.pem")),
			kp("github.comments_app.private_key_path", filepath.Join(realDir, "case.pem"))},
		"a case-folded directory of another": {kp("github.workspaces_app.private_key_path",
			filepath.Join(realDir, "keys", "App")), kp("github.comments_app.private_key_path",
			filepath.Join(realDir, "keys", "app", "comments.pem"))},
		"names a volume may normalize as one": {kp("github.workspaces_app.private_key_path",
			realDir+"/caf\u00e9.pem"), kp("github.comments_app.private_key_path",
			realDir+"/cafe\u0301.pem")},
		"a trailing separator": {kp("github.workspaces_app.private_key_path", filepath.Join(realDir, "slash.pem")+"/"),
			kp("github.comments_app.private_key_path", filepath.Join(realDir, "slash.pem"))},
	} {
		// BOTH OF AN AMBIGUOUS PAIR, never one: either could be the other's file. A path naming a directory
		// is could-not-tell alone, its partner a file's path like any other.
		want := []string{"github.comments_app.private_key_path", "github.workspaces_app.private_key_path"}
		if name == "a trailing separator" {
			want = []string{"github.workspaces_app.private_key_path"}
		}

		shared, unread := SharedKeyFiles(paths)
		if len(shared) != 0 || !slices.Equal(unread, want) {
			t.Errorf("%s: shared %q, unread %v; want could-not-tell for exactly %v", name, shared, unread, want)
		}
	}
}

// A RELATIVE KEY PATH IS READ FROM THE WORKING DIRECTORY AS THE KERNEL READS IT, through a link the working
// directory was reached by, so a missing relative key and its physical absolute spelling are one.
func TestARelativeKeyPathIsReadThroughTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "realDir")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(realDir, alias); err != nil {
		t.Fatal(err)
	}
	t.Chdir(alias)

	shared, unread := SharedKeyFiles([]KeyPath{{Where: "github.workspaces_app.private_key_path", Path: "rel.pem"},
		{Where: "github.comments_app.private_key_path", Path: filepath.Join(realDir, "rel.pem")}})
	if len(unread) != 0 || len(shared) != 1 {
		t.Errorf("a relative key under a linked working directory: shared %q, unread %v; want one", shared, unread)
	}

	// A `..` FROM A WORKING DIRECTORY REACHED BY A LINK is the link target's parent, never the link's.
	sub := filepath.Join(realDir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	toSub := filepath.Join(dir, "tosub")
	if err := os.Symlink(sub, toSub); err != nil {
		t.Fatal(err)
	}
	t.Chdir(toSub)

	shared, unread = SharedKeyFiles([]KeyPath{{Where: "github.workspaces_app.private_key_path", Path: "../up.pem"},
		{Where: "github.comments_app.private_key_path", Path: filepath.Join(realDir, "up.pem")}})
	if len(unread) != 0 || len(shared) != 1 {
		t.Errorf("a relative `..` under a linked working directory: shared %q, unread %v; want one", shared, unread)
	}
}

// A KEY PASTED AS ANY APP'S KEY PATH IS FOUND IN THE CONFIG'S NODES, by its field and index, and a config the
// real reader refuses for another reason is left to it.
func TestPeekKeyPathShapesFindsAPastedKeyAnywhere(t *testing.T) {
	t.Parallel()

	pasted := "\"-----BEGIN PRIVATE KEY----- KEYSENTINEL\""
	for name, tc := range map[string]struct{ body, want string }{
		"the runner": {"github:\n  private_key_path: " + pasted + "\n", "github.private_key_path is not a path"},
		"a target's comments App": {"targets:\n  - name: a\n  - name: b\n    comments_app:\n      private_key_path: " +
			pasted + "\n", "targets[1].comments_app.private_key_path is not a path"},
		"a workspaces App through an alias": {"keys: &k " + pasted + "\ngithub:\n  workspaces_app:\n" +
			"    private_key_path: *k\n", "github.workspaces_app.private_key_path is not a path"},
		"a key spelled by an alias": {"k: &kp private_key_path\ngithub:\n  *kp : " + pasted + "\n",
			"github.private_key_path is not a path"},
		"a second private_key_path in one block": {"github:\n  comments_app:\n    private_key_path: /ok.pem\n" +
			"    private_key_path: " + pasted + "\n", "github.comments_app.private_key_path is not a path"},
		"a second document": {"github:\n  org: acme\n---\ngithub:\n  private_key_path: " + pasted + "\n",
			"github.private_key_path is not a path"},
		"a github block of another shape": {"github: [old]\n", ""},
		"not YAML":                        {"github: [\n", ""},
	} {
		err := PeekKeyPathShapes([]byte(tc.body))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v; want it left to the reader", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) ||
			strings.Contains(err.Error(), "KEYSENTINEL")):
			t.Errorf("%s: %v; want %q, the key never quoted", name, err, tc.want)
		}
	}
}

// A RUNNER CREATE'S OWN KEY PATH IS EXEMPTED ONCE, in the first block of its target's name, the one the create
// rewrites; a second block of that name is another App's.
func TestPeekKeyPathsExemptsOnlyTheRewrittenBlock(t *testing.T) {
	t.Parallel()

	got, err := PeekKeyPaths([]byte("targets:\n  - name: a\n    private_key_path: /first.pem\n"+
		"  - name: a\n    private_key_path: /second.pem\n"), "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != (KeyPath{Where: "targets[1].private_key_path", Path: "/second.pem"}) {
		t.Errorf("the peek of two blocks named a: %v; want the second's key alone", got)
	}
}
