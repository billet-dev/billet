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
	"github.com/junioryono/billet/internal/store/ebss3"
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
	reportGuestVolumesMount(env, root, filepath.Join(root, "var", "lib", "billet", "node", "guest-volumes"))
	if out.Len() != 0 {
		t.Fatalf("a directory on the root's mount was reported: %q", out.String())
	}

	reportGuestVolumesMount(env, filepath.Join(root, "missing-root"), filepath.Join(root, "x"))
	if !strings.Contains(out.String(), "could not tell") {
		t.Fatalf("a mount it could not read was not said: %q", out.String())
	}
}

// THE RULE UDEV READS MUST NAME THE MARKS (#1719): the /etc file overrides the package's of
// the same name, so one there without the EBS line fails even beside a package's that has
// it; no rule at all fails; one that could not be read is could-not-tell.
func TestTheCheckFailsWithoutTheRuleThatReadsTheMarks(t *testing.T) {
	t.Parallel()

	line := "PROGRAM==\"/bin/sh -c 'test -e " + ebss3.GuestVolumesDir + "/$$1' billet-guest-disks $attr{serial}\"\n"
	for name, tc := range map[string]struct {
		etc, lib string
		fails    bool
		says     string
	}{
		"the package's rule":         {lib: line, says: "keeps the cache volumes"},
		"the role's rule":            {etc: line, lib: "", says: "keeps the cache volumes"},
		"an older rule in /etc":      {etc: "KERNEL==\"rbd*\"\n", lib: line, fails: true, says: "a rollout alone"},
		"no rule":                    {fails: true, says: "no udev rule"},
		"a rule that cannot be read": {etc: "\x00dir", says: "could not tell"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			etc, lib := filepath.Join(dir, "etc.rules"), filepath.Join(dir, "lib.rules")
			for path, body := range map[string]string{etc: tc.etc, lib: tc.lib} {
				switch body {
				case "":
				case "\x00dir":
					if err := os.Mkdir(path, 0o755); err != nil {
						t.Fatal(err)
					}
				default:
					if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}

			var out bytes.Buffer
			env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
			err := checkGuestDisksRule(env, []string{etc, lib})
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
		})
	}
}
