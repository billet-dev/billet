package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/deploy"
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

// THE RULE UDEV READS MUST READ THE MARKS (#1719): /etc's file overrides /run's, which
// overrides the package's of the same name, so one earlier without the EBS line fails even
// beside a later one that has it; a line commented out reads nothing; a mask reads nothing;
// no rule at all fails; one that could not be read is could-not-tell; and a state_dir the
// rule reads no marks beneath fails first.
func TestTheLocalCheckFailsWithoutTheRuleThatReadsTheMarks(t *testing.T) {
	t.Parallel()

	line := deploy.GuestDisksRules
	var older []string
	for l := range strings.Lines(line) {
		if !strings.HasPrefix(l, `KERNEL=="nvme*"`) {
			older = append(older, l)
		}
	}
	commented := strings.Replace(line, `KERNEL=="nvme*"`, `# KERNEL=="nvme*"`, 1)
	for name, tc := range map[string]struct {
		etc, run, lib string
		stateDir      string
		fails         bool
		says          string
	}{
		"the package's rule":         {lib: line, says: "keeps the cache volumes"},
		"the role's rule":            {etc: line, says: "keeps the cache volumes"},
		"an older rule in /etc":      {etc: strings.Join(older, ""), lib: line, fails: true, says: "a rollout alone"},
		"an older rule in /run":      {run: strings.Join(older, ""), lib: line, fails: true, says: "a rollout alone"},
		"the line commented out":     {lib: commented, fails: true, says: "a rollout alone"},
		"a rule masked":              {etc: "\x00mask", lib: line, fails: true, says: "a rollout alone"},
		"no rule":                    {fails: true, says: "no udev rule"},
		"a rule that cannot be read": {etc: "\x00dir", lib: line, says: "could not tell"},
		"another state_dir":          {lib: line, stateDir: "/srv/billet/node", fails: true, says: "node.state_dir"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			paths := []string{filepath.Join(dir, "etc.rules"), filepath.Join(dir, "run.rules"), filepath.Join(dir, "lib.rules")}
			for i, body := range []string{tc.etc, tc.run, tc.lib} {
				switch body {
				case "":
				case "\x00dir":
					if err := os.Mkdir(paths[i], 0o755); err != nil {
						t.Fatal(err)
					}
				case "\x00mask":
					if err := os.Symlink(os.DevNull, paths[i]); err != nil {
						t.Fatal(err)
					}
				default:
					if err := os.WriteFile(paths[i], []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}

			stateDir := config.FirecrackerEBSS3StateDir
			if tc.stateDir != "" {
				stateDir = tc.stateDir
			}
			cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker, StateDir: stateDir,
				EBSS3: &config.EBSS3Config{Region: "us-west-2", AvailabilityZone: "us-west-2a", Bucket: "b"}}}

			var out bytes.Buffer
			env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
			err := checkMetalLocal(env, cfg, paths)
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

// THE STORE'S RULE PATHS ARE WHERE THE PACKAGE AND THE ROLE INSTALL IT, in udev's order.
func TestTheRulePathsAreWhereTheRuleIsInstalled(t *testing.T) {
	t.Parallel()

	want := []string{deploy.GuestDisksRulesRolePath, "/run/udev/rules.d/59-billet-guest-disks.rules",
		deploy.GuestDisksRulesPath}
	if !slices.Equal(ebss3.GuestDisksRulePaths, want) {
		t.Fatalf("the store reads the rule at %v, want %v", ebss3.GuestDisksRulePaths, want)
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
