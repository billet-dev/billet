package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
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

// THE MARKS ARE JUDGED ON EC2'S WORD FOR THE DEPLOYMENT'S OWN VOLUMES, through the owner
// and the answer the check is handed: an unmarked volume EC2 lists fails it; with no
// identity minted EC2 is not asked; an identity that could not be read is could-not-tell.
func TestTheMarksAreJudgedOnEC2sWord(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker,
		StateDir: config.FirecrackerEBSS3StateDir, Site: "metal",
		EBSS3: &config.EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a", Bucket: "billet-cache-example"}}}
	host := ebss3.Host{InstanceID: "i-0123456789abcdef0", AvailabilityZone: "us-west-2a"}

	for name, tc := range map[string]struct {
		owner    string
		ownerErr error
		asked    bool
		fails    bool
		says     string
	}{
		"an unmarked volume":  {owner: "example", asked: true, fails: true, says: "vol-0bare"},
		"no identity yet":     {says: "not judged"},
		"an unreadable owner": {ownerErr: errors.New("permission denied"), says: "could not tell"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asked bool
			var askedFor string
			unmarked := func(_ context.Context, _ *config.Config, owner string, _ ebss3.Host) ([]string, error) {
				asked, askedFor = true, owner

				return []string{"vol-0bare"}, nil
			}
			owner := func() (string, error) { return tc.owner, tc.ownerErr }

			var out bytes.Buffer
			env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
			err := checkGuestVolumeMarks(t.Context(), env, cfg, owner, host, unmarked)
			if asked != tc.asked || (tc.asked && askedFor != tc.owner) {
				t.Fatalf("EC2 was asked (%v) for owner %q, want asked: %v", asked, askedFor, tc.asked)
			}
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

// THE METAL NODE'S LOCAL CHECK IS ITS STATE DIRECTORY, which the host's udev rule reads its
// marks beneath (#1719): the default passes, another fails naming it.
func TestTheMetalLocalCheckIsTheStateDir(t *testing.T) {
	t.Parallel()

	for stateDir, fails := range map[string]bool{config.FirecrackerEBSS3StateDir: false, "/srv/billet/node": true} {
		cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker, StateDir: stateDir,
			EBSS3: &config.EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a", Bucket: "b"}}}
		err := checkMetalLocal(cfg)
		if (err != nil) != fails || (fails && !strings.Contains(err.Error(), "node.state_dir")) {
			t.Errorf("state_dir %s answered %v, want a failure: %v", stateDir, err, fails)
		}
	}
}
