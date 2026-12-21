package deployarchive

import (
	"context"
	"strings"
	"testing"
)

// TestAPlanRefusesAnArchiveOfAnotherDeploymentThanTheConfigNames: restore and recover both
// plan through the one planner, which refuses an archive of another deployment than the
// target's configuration names (server.deployment_id, #2367) by its own words, and raises
// no such refusal for the archive's own or for a configuration naming none.
func TestAPlanRefusesAnArchiveOfAnotherDeploymentThanTheConfigNames(t *testing.T) {
	a := noGitHubArchive(t)
	own := a.Manifest.DeploymentID

	other := strings.Repeat("e", len(own))
	if other == own {
		t.Fatalf("the archive's deployment %s is the stand-in for another", own)
	}

	for name, plan := range map[string]func(context.Context, *Archive, Target) (Plan, error){
		"restore": PlanRestore, "recover": PlanRecover,
	} {
		for _, tc := range []struct {
			configured string
			refused    bool
		}{
			{configured: other, refused: true},
			{configured: own},
			{configured: ""},
		} {
			target := externalTarget(t, true)
			target.GitHub, target.AppKeyPath, target.NoGitHub = GitHubIdentity{}, "", true
			target.DeploymentID = tc.configured

			p, err := plan(t.Context(), a, target)
			if err != nil {
				t.Fatalf("%s configured %q: %v", name, tc.configured, err)
			}

			got := refusalsMentioning(p, "names deployment")
			if tc.refused && (len(got) != 1 || !strings.Contains(got[0], own) || !strings.Contains(got[0], other)) {
				t.Errorf("%s of %s beside a config naming %s was refused for %v; want the refusal naming both",
					name, own, other, p.Refusals)
			}

			if !tc.refused && len(got) != 0 {
				t.Errorf("%s of %s beside a config naming %q was refused for its deployment: %v",
					name, own, tc.configured, got)
			}
		}
	}
}
