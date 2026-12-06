package ws

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A RUN'S PULL REQUEST SAYS WHO OPENED IT, OR WHY BILLET DID NOT (#1321), in the owner's words
// with what they can do: billet's own only on its pr_by, a refusal by its reason, could-not-tell
// as such, and a reason this billet does not know as one.
func TestARunsPullRequestSaysWhoOpenedIt(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		run  apiwire.RunResponse
		says string
	}{
		{run: apiwire.RunResponse{PRURL: "https://github.com/acme/api/pull/7", PRBy: "billet", Publish: "opened"},
			says: "https://github.com/acme/api/pull/7 (opened by billet)"},
		{run: apiwire.RunResponse{PRURL: "https://github.com/acme/api/pull/7", PRBy: "found", Publish: "found"},
			says: "https://github.com/acme/api/pull/7"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "branch_differs", Branch: "billet/fix"},
			says: "not opened: GitHub holds a branch of that name at another commit; have its runs use another " +
				"branch, or delete the stale one"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "golden_too_old"},
			says: "not opened: its golden cannot publish; build the golden again"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "remote_refused"},
			says: "not opened: GitHub refused the push by a rule of its own"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "something newer"},
			says: "not opened: for a reason this billet does not name"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "base_branch"},
			says: "not opened: its branch is the schedule's base or the repository's default branch"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "no_commits"},
			says: "not opened: its branch has nothing its base lacks"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "rejected"},
			says: "not opened: GitHub's branch moved meanwhile, and billet never overwrites it"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "layout"},
			says: "not opened: its repository's own configuration could send the push elsewhere"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "auth"},
			says: "not opened: GitHub refused the workspace's credential"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "node_too_old"},
			says: "not opened: its node is too old to publish"},
		{run: apiwire.RunResponse{Publish: "refused", PublishDetail: "no_write_access"},
			says: "not opened: GitHub no longer lets you write the repository"},
		{run: apiwire.RunResponse{Publish: "unread", Branch: "billet/fix"},
			says: "not opened: GitHub or its guest could not answer in time"},
		{run: apiwire.RunResponse{Branch: "billet/fix", BranchPushed: "pushed"}, says: "none; branch billet/fix pushed"},
	} {
		c.run.Slot, c.run.State, c.run.Outcome = "2026-12-03T09:00:00Z", "ended", "finished"

		var out strings.Builder
		if err := printRuns(&out, []apiwire.RunResponse{c.run}); err != nil {
			t.Fatal(err)
		}

		row := strings.Join(strings.Fields(strings.SplitN(out.String(), "\n", 3)[1]), " ")
		if !strings.Contains(row, c.says) {
			t.Errorf("%+v prints %q, want it to say %q", c.run, row, c.says)
		}

		if c.run.PRBy != "billet" && strings.Contains(row, "opened by billet") {
			t.Errorf("a pull request billet did not open prints %q", row)
		}
	}
}
