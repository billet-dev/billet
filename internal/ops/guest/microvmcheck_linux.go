package guest

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// checkMicroVM is `billet guest microvm check`, a MicroVM image's build's last step, as root: the
// image's own paths are proved as a session's start will prove them (guestbrowser.ProveRootPaths:
// Chrome's path taken, Chrome, Xvfb and the fonts root's alone; and the directories the session
// makes under, as far as the image has them), so an image that would refuse every session fails
// to build instead. It changes the modes harden changes, as whoever runs it, so it is run in an
// image's build and nowhere else.
func checkMicroVM(env cli.Env) error {
	l := defaultMicroVMLayout

	if err := guestbrowser.ProveRootDirs(l.rootDirs()...); err != nil {
		return err
	}

	// THE PROOF'S DIRECTORY, root's, as the session's layout makes it at a start.
	if err := os.MkdirAll(filepath.Dir(l.Marker), 0o755); err != nil {
		return fmt.Errorf("billet guest microvm check: the proof's directory: %w", err)
	}

	if err := guestbrowser.ProveRootPaths(l.Chrome, l.Xvfb, l.Marker, l.Fonts); err != nil {
		return err
	}

	// NO PROOF IN THE IMAGE: a session's start takes the path, and writes its own, again.
	if err := os.Remove(l.Marker); err != nil {
		return fmt.Errorf("billet guest microvm check: remove the build's proof: %w", err)
	}

	fmt.Fprintln(env.Stdout, "billet guest microvm check: the image's own paths are root's")

	return nil
}
