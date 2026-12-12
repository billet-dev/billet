package setup

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/github"
)

// PULL REQUESTS READ IS ASKED ONLY WHEN ASKED, AND WHAT IT EXPOSES IS SAID FIRST (#1733): with
// --pull-requests-read the command lists the permission, says the App can then read pull requests'
// changed files' patches, and asks onboarding for it; without it, the code claim stands and nothing
// is asked.
func TestPullRequestsReadIsAskedOnlyWhenAskedAndSaidFirst(t *testing.T) {
	stop := errors.New("stop before GitHub")

	for name, c := range map[string]struct {
		args []string
		want bool
	}{
		"asked":     {args: []string{"--org", "acme", "--no-browser", "--pull-requests-read"}, want: true},
		"not asked": {args: []string{"--org", "acme", "--no-browser"}},
	} {
		t.Run(name, func(t *testing.T) {
			prev := Onboard
			t.Cleanup(func() { Onboard = prev })

			var asked *bool

			Onboard = func(_ context.Context, opts github.OnboardOptions) (*github.Onboarding, error) {
				v := opts.PullRequests
				asked = &v

				return nil, stop
			}

			var out bytes.Buffer

			// A KEY PATH OF THE TEST'S OWN: the default is the person's own directory.
			args := append([]string{"--key-path", filepath.Join(t.TempDir(), "app-private-key.pem")}, c.args...)

			err := GitHubAppCreate(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, args)
			if !errors.Is(err, stop) {
				t.Fatalf("GitHubAppCreate = %v, want it to reach onboarding", err)
			}

			if asked == nil || *asked != c.want {
				t.Fatalf("onboarding was asked for pull requests read: %v, want %t", asked, c.want)
			}

			said := out.String()
			listed := strings.Contains(said, "pull_requests")
			exposed := strings.Contains(said, "Pull requests read lets the App read every") &&
				strings.Contains(said, "patch")
			claim := strings.Contains(said, "billet cannot read your code")

			if c.want && (!listed || !exposed || claim) {
				t.Errorf("asked, the command said:\n%s\nwant the permission listed and its exposure said, and no "+
					"claim that billet cannot read code", said)
			}

			if !c.want && (listed || exposed || !claim) {
				t.Errorf("not asked, the command said:\n%s\nwant no pull_requests and the code claim", said)
			}
		})
	}
}
