package guest

import (
	"os"
	"path/filepath"
	"testing"
)

// A VALIDATION'S SCRUB EMPTIES THE BROWSER'S DIRECTORY WHOLE, AND REMOVES ONLY THE BROWSER'S OWN
// NAMES FROM A SCRATCH DIRECTORY, A LINK AS ITSELF: with the test's own account as the browser's,
// what an engine killed before it removed its launch left in the browser's directory goes, and so
// does a link in a scratch directory, while the file it leads to, in another directory, is kept.
func TestAValidationsScrubRemovesWhatTheBrowserLeft(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	m := &microvmSession{layout: microvmLayout{
		BrowserDir: filepath.Join(root, "browser"), Scratch: []string{filepath.Join(root, "scratch"), filepath.Join(root, "none")},
	}}

	kept := filepath.Join(t.TempDir(), "kept")

	for _, d := range []string{filepath.Join(m.layout.BrowserDir, "launch-1", "profile"), m.layout.Scratch[0]} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for _, f := range []string{filepath.Join(m.layout.BrowserDir, "launch-1", "profile", "Cookies"),
		filepath.Join(m.layout.Scratch[0], ".org.chromium.Chromium.x"), kept} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(kept, filepath.Join(m.layout.Scratch[0], "link")); err != nil {
		t.Fatal(err)
	}

	// A DIRECTORY OF THE BROWSER'S HOLDING A LINK TO ANOTHER DIRECTORY: removed, and nothing in
	// what the link leads to.
	elsewhere := t.TempDir()
	if err := os.WriteFile(filepath.Join(elsewhere, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(m.layout.Scratch[0], "dir"), 0o755); err != nil ||
		os.Symlink(elsewhere, filepath.Join(m.layout.Scratch[0], "dir", "into")) != nil {
		t.Fatal(err)
	}

	if err := m.scrubBrowser(uint32(os.Getuid())); err != nil {
		t.Fatal(err)
	}

	for dir, want := range map[string]int{m.layout.BrowserDir: 0, m.layout.Scratch[0]: 0} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != want {
			t.Errorf("%s after the scrub: %d entries, %v", dir, len(entries), err)
		}
	}

	if _, err := os.Stat(m.layout.BrowserDir); err != nil {
		t.Errorf("the browser's directory itself was removed: %v", err)
	}

	if _, err := os.Stat(kept); err != nil {
		t.Errorf("what a link led to was removed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(elsewhere, "file")); err != nil {
		t.Errorf("what a link in a directory of the browser's led to was removed: %v", err)
	}

	// ANOTHER ACCOUNT'S NAMES ARE NOT THE BROWSER'S: with the browser's uid another, they are kept.
	other := filepath.Join(m.layout.Scratch[0], "someone-elses")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := m.scrubBrowser(uint32(os.Getuid()) + 1); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(other); err != nil {
		t.Errorf("another account's name was removed: %v", err)
	}
}
