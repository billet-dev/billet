package host

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
)

// AN ATTACHED VOLUME WITHOUT A MARK FAILS THE CHECK ON EC2'S WORD, and an answer that
// could not be read is said as could-not-tell, never passed as none (#1719).
func TestTheCheckFailsOnlyOnAnUnmarkedVolumeEC2Lists(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		owner   string
		volumes []string
		err     error
		fails   bool
		says    string
	}{
		"an unmarked volume":          {owner: "o", volumes: []string{"vol-0a", "vol-0b"}, fails: true, says: "vol-0a, vol-0b"},
		"every volume marked":         {owner: "o", says: "every cache volume attached here is marked"},
		"an answer it could not read": {owner: "o", err: errors.New("UnauthorizedOperation"), says: "could not tell"},
		"no identity yet":             {says: "not judged"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer
			env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
			err := judgeGuestVolumeMarks(env, tc.owner, tc.volumes, tc.err)
			if (err != nil) != tc.fails {
				t.Fatalf("the check answered %v, want a failure: %v", err, tc.fails)
			}
			said := out.String()
			if err != nil {
				said = err.Error()
			}
			if !strings.Contains(said, tc.says) {
				t.Fatalf("the check said %q, want %q", said, tc.says)
			}
			if !tc.fails && strings.Contains(out.String(), "every cache volume") != (tc.err == nil && tc.owner != "") {
				t.Fatalf("the check passed an answer it never had: %q", out.String())
			}
		})
	}
}

// THE MARKS' MOUNT IS JUDGED FROM THE NEAREST DIRECTORY THAT EXISTS, and one on the root's
// own mount is not warned about.
func TestTheMarksOnTheRootsMountAreNotWarnedAbout(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	reportGuestVolumesMount(env, root, filepath.Join(root, "var", "lib", "billet-guest-volumes"))
	if out.Len() != 0 {
		t.Fatalf("a directory on the root's mount was reported: %q", out.String())
	}

	reportGuestVolumesMount(env, filepath.Join(root, "missing-root"), filepath.Join(root, "x"))
	if !strings.Contains(out.String(), "could not tell") {
		t.Fatalf("a mount it could not read was not said: %q", out.String())
	}
}
