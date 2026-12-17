package github

import (
	"maps"
	"testing"
)

// A PURPOSE IS A CLOSED SET OF BILLET'S OWN GRANTS (ADR-025's amendment, #2149): each known one carries
// exactly the permissions the amendment's table says, which are its mint's, and belongs to one App, a
// copy a caller cannot widen; a word billet does not know carries none.
func TestAPurposeCarriesBilletsOwnGrant(t *testing.T) {
	t.Parallel()

	for purpose, tc := range map[TokenPurpose]struct {
		table map[string]string
		mint  map[string]string
		kind  string
	}{
		PurposeWorkspace: {map[string]string{"contents": "write", "pull_requests": "write"}, mintedPermissions,
			KindWorkspaces},
		PurposeGoldenBuild: {map[string]string{"contents": "read"}, buildPermissions, KindWorkspaces},
		PurposeBranchRead: {map[string]string{"contents": "read", "pull_requests": "read"}, branchReadToken,
			KindWorkspaces},
		PurposePullRequest: {map[string]string{"pull_requests": "write", "contents": "read"}, pullRequestToken,
			KindWorkspaces},
		PurposeComment: {map[string]string{"pull_requests": "write"}, commentToken, KindComments},
	} {
		got, ok := purpose.Permissions()
		if !ok || !maps.Equal(got, tc.table) || !maps.Equal(tc.mint, tc.table) || purpose.Kind() != tc.kind {
			t.Errorf("%s carries %v of %q (its mint %v), want %v of %q", purpose, got, purpose.Kind(), tc.mint,
				tc.table, tc.kind)
		}

		got["administration"] = "write"

		if again, _ := purpose.Permissions(); !maps.Equal(again, tc.table) {
			t.Errorf("%s's grant was widened through the copy it handed out: %v", purpose, again)
		}
	}

	if got, ok := TokenPurpose("admin").Permissions(); ok || got != nil || TokenPurpose("admin").Kind() != "" {
		t.Errorf("a purpose billet does not know carries %v (%t)", got, ok)
	}
}
