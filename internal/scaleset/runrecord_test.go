package scaleset

import (
	"context"
	"errors"
	"testing"

	billetgithub "github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
)

// runRecordPolicy is a policy client whose run-record reads answer err.
type runRecordPolicy struct {
	billetgithub.RunnerGroupPolicyClient

	err error
}

func (r runRecordPolicy) WorkflowRun(context.Context, string, string, int64) (billetgithub.WorkflowRun, error) {
	return billetgithub.WorkflowRun{}, r.err
}

func (r runRecordPolicy) DefaultBranch(context.Context, string, string) (string, error) {
	return "", r.err
}

func (r runRecordPolicy) RunIdentity(context.Context, string, string, int64) (billetgithub.RunIdentity, error) {
	return billetgithub.RunIdentity{}, r.err
}

// A RUN RECORD'S READ GITHUB WILL REFUSE AGAIN IS THE SERVER'S SETTLED NO
// (server.ErrRunRecordRefused), which answers a job's cache authority unproven at
// once; one that may answer next time is not, and holds its node's calls as a
// could-not-tell (#1679). Both reads, the run and the default branch, classify
// alike, and a client with no run evidence is refused too.
func TestARunRecordReadGitHubWillRefuseAgainIsSettled(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		err     error
		refused bool
	}{
		{"no actions: read", &billetgithub.APIError{Status: 403}, true},
		{"credential", &billetgithub.APIError{Status: 401}, true},
		{"run gone", &billetgithub.APIError{Status: 404}, true},
		{"run deleted", &billetgithub.APIError{Status: 410}, true},
		{"repository moved", &billetgithub.APIError{Status: 301}, true},
		{"repository moved, method kept", &billetgithub.APIError{Status: 308}, true},
		{"found elsewhere for now", &billetgithub.APIError{Status: 302}, false},
		{"redirected for now", &billetgithub.APIError{Status: 307}, false},
		{"an App with no run evidence", billetgithub.ErrRunEvidenceUnavailable, true},
		{"primary rate limit", &billetgithub.APIError{Status: 403, RateLimited: true}, false},
		{"secondary rate limit", &billetgithub.APIError{Status: 429, RateLimited: true}, false},
		{"GitHub down", &billetgithub.APIError{Status: 502}, false},
		{"transport", errors.New("connection reset"), false},
		{"timeout", context.DeadlineExceeded, false},
	} {
		c := &Client{policy: runRecordPolicy{err: tc.err}}
		_, runErr := c.WorkflowRun(t.Context(), "acme", "api", 31)
		_, branchErr := c.DefaultBranch(t.Context(), "acme", "api")
		_, identityErr := c.RunIdentity(t.Context(), "acme", "api", 31)

		for read, err := range map[string]error{"the run": runErr, "the default branch": branchErr,
			"the run's identity": identityErr} {
			switch {
			case err == nil:
				t.Errorf("%s, reading %s: no error", tc.name, read)
			case errors.Is(err, server.ErrRunRecordRefused) != tc.refused:
				t.Errorf("%s, reading %s: %v, settled %v; want settled %v", tc.name, read, err,
					errors.Is(err, server.ErrRunRecordRefused), tc.refused)
			case !errors.Is(err, tc.err):
				t.Errorf("%s, reading %s: %v no longer carries GitHub's answer", tc.name, read, err)
			}
			// A RATE LIMIT IS THE INSTALLATION'S (#519), which a background reader pauses whole; nothing
			// else is.
			var answer *billetgithub.APIError
			limited := errors.As(tc.err, &answer) && answer.RateLimited
			// A CREDENTIAL OR PERMISSION REFUSED IS THE INSTALLATION'S TOO (#519), never a rate limit's.
			credential := answer != nil && !answer.RateLimited && (answer.Status == 401 || answer.Status == 403)
			if errors.Is(err, server.ErrRunRecordCredentialRefused) != credential {
				t.Errorf("%s, reading %s: credential refused %v; want %v", tc.name, read,
					errors.Is(err, server.ErrRunRecordCredentialRefused), credential)
			}
			if errors.Is(err, server.ErrRunRecordThrottled) != limited {
				t.Errorf("%s, reading %s: throttled %v; want %v", tc.name, read,
					errors.Is(err, server.ErrRunRecordThrottled), limited)
			}
		}
	}

	for read, err := range map[string]error{
		"the run": func() error {
			_, err := (&Client{}).WorkflowRun(t.Context(), "acme", "api", 31)

			return err
		}(),
		"the default branch": func() error {
			_, err := (&Client{}).DefaultBranch(t.Context(), "acme", "api")

			return err
		}(),
	} {
		if !errors.Is(err, server.ErrRunRecordRefused) || !errors.Is(err, billetgithub.ErrRunEvidenceUnavailable) {
			t.Errorf("a client with no App, reading %s = %v, want settled and ErrRunEvidenceUnavailable", read, err)
		}
	}
}
