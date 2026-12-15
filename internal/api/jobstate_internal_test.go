package api

import (
	"testing"

	"github.com/billet-dev/billet/internal/prcomment"
)

// A JOB'S STATE IS ONE RULE (#519): a pull request's comment words a job's state as the API does, so
// the two answer alike for every combination of what the ledger recorded.
func TestAPullRequestsCommentWordsAJobsStateAsTheAPIDoes(t *testing.T) {
	t.Parallel()

	for _, result := range []string{"", "succeeded"} {
		for _, concluded := range []bool{false, true} {
			for _, started := range []bool{false, true} {
				if api, comment := string(jobStateOf(result, concluded, started)),
					string(prcomment.StateOf(result, concluded, started)); api != comment {
					t.Errorf("result %q, concluded %v, started %v: the API says %q and a comment %q", result, concluded,
						started, api, comment)
				}
			}
		}
	}
}
