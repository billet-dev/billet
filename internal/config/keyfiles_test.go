package config

import (
	"os"
	"path/filepath"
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
}
