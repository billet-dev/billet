package host

import "testing"

// A CONTROL PLANE IS STARTED ON A VERIFIED APP, OR WHERE ITS CONFIGURATION NAMES NO GITHUB AND SO
// NOTHING WAS VERIFIED (ADR-065); never on an App that was skipped, unverifiable or refused, never on
// "not configured" when the configuration names an App, and never on a check maintenance softened,
// whatever its verdict.
func TestAControlPlaneStartsOnAVerifiedAppOrOnNoGitHubAtAll(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		report checkReport
		want   bool
	}{
		{checkReport{github: githubVerified}, true},
		{checkReport{github: githubNotConfigured, noGitHub: true}, true},
		{checkReport{github: githubNotConfigured}, false},
		{checkReport{github: githubVerified, noGitHub: true}, false},
		{checkReport{github: githubSkipped, noGitHub: true}, false},
		{checkReport{github: githubSkipped}, false},
		{checkReport{github: githubUnverifiable}, false},
		{checkReport{github: githubUnverifiable, noGitHub: true}, false},
		{checkReport{github: githubFailed}, false},
		{checkReport{github: githubFailed, noGitHub: true}, false},
		{checkReport{github: githubNotConfigured, noGitHub: true, maintenance: true}, false},
		{checkReport{github: githubVerified, maintenance: true}, false},
	} {
		if got := serverMayStart(tc.report); got != tc.want {
			t.Errorf("%+v may start a control plane: %t, want %t", tc.report, got, tc.want)
		}
	}
}

// ANY TARGET'S VERDICT OUTRANKS "NOT CONFIGURED", so a deployment with a target never reads as one
// with nothing to verify.
func TestAnyTargetsVerdictOutranksNotConfigured(t *testing.T) {
	t.Parallel()

	for _, v := range []githubVerdict{githubSkipped, githubUnverifiable, githubFailed, githubVerified} {
		if got := worseGitHubVerdict(githubNotConfigured, v); got != v {
			t.Errorf("not configured beside a target's %s reads %s", v, got)
		}
	}
}
