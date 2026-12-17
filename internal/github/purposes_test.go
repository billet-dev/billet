package github

import (
	"maps"
	"testing"
)

// A PURPOSE IS A CLOSED SET OF BILLET'S OWN GRANTS (ADR-025's amendment, #2149): each known one carries
// exactly the permissions its mint asks for and belongs to one App, a copy a caller cannot widen,
// and a word billet does not know carries none.
func TestAPurposeCarriesBilletsOwnGrant(t *testing.T) {
	for purpose, tc := range map[TokenPurpose]struct {
		want map[string]string
		kind string
	}{
		PurposeWorkspace:   {mintedPermissions, KindWorkspaces},
		PurposeGoldenBuild: {buildPermissions, KindWorkspaces},
		PurposeBranchRead:  {branchReadToken, KindWorkspaces},
		PurposePullRequest: {pullRequestToken, KindWorkspaces},
		PurposeComment:     {commentToken, KindComments},
	} {
		// A COPY TAKEN FIRST: tc.want is the mint's own map, which a widened copy would widen too.
		want := maps.Clone(tc.want)

		got, ok := purpose.Permissions()
		if !ok || !maps.Equal(got, want) || purpose.Kind() != tc.kind {
			t.Errorf("%s carries %v of %q, want %v of %q", purpose, got, purpose.Kind(), want, tc.kind)
		}

		got["administration"] = "write"

		if again, _ := purpose.Permissions(); !maps.Equal(again, want) || !maps.Equal(tc.want, want) {
			t.Errorf("%s's grant was widened through the copy it handed out: %v", purpose, again)
		}
	}

	if got, ok := TokenPurpose("admin").Permissions(); ok || got != nil || TokenPurpose("admin").Kind() != "" {
		t.Errorf("a purpose billet does not know carries %v (%t)", got, ok)
	}
}
