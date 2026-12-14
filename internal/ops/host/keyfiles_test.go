package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// TWO SPELLINGS OF ONE KEY FILE ARE FOUND ON THE HOST (#2015): through a linked directory, through a hard link,
// and for a key that is missing, through its directory resolved; distinct files are distinct.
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

	kp := func(where, path string) config.KeyPath { return config.KeyPath{Where: where, Path: path} }
	for name, tc := range map[string]struct {
		paths []config.KeyPath
		want  string
	}{
		"a linked directory": {[]config.KeyPath{kp("github.private_key_path", runner),
			kp("github.comments_app.private_key_path", filepath.Join(linked, "app.pem"))},
			"github.private_key_path and github.comments_app.private_key_path are one file"},
		"a hard link": {[]config.KeyPath{kp("github.private_key_path", runner),
			kp("github.workspaces_app.private_key_path", hard)},
			"github.private_key_path and github.workspaces_app.private_key_path are one file"},
		"a missing key through a link": {[]config.KeyPath{kp("github.workspaces_app.private_key_path",
			filepath.Join(realDir, "gone.pem")), kp("github.comments_app.private_key_path", filepath.Join(linked, "gone.pem"))},
			"github.workspaces_app.private_key_path and github.comments_app.private_key_path are one file"},
		"distinct files": {[]config.KeyPath{kp("github.private_key_path", runner),
			kp("github.comments_app.private_key_path", other), kp("github.workspaces_app.private_key_path",
				filepath.Join(realDir, "gone.pem"))}, ""},
	} {
		shared, unread := sharedKeyFiles(tc.paths)
		got := strings.Join(shared, "; ")
		if len(unread) != 0 || (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: shared %q, unread %v; want %q", name, got, unread, tc.want)
		}
	}
}
