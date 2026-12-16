package host

import "testing"

// A CONTROL PLANE IS STARTED ON A VERIFIED APP, OR WHERE ITS CONFIGURATION NAMES NO GITHUB AND SO
// NOTHING WAS VERIFIED (ADR-065); never on an App that was skipped, unverifiable or refused, and never
// on "not configured" when the configuration names an App.
func TestAControlPlaneStartsOnAVerifiedAppOrOnNoGitHubAtAll(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		verdict  githubVerdict
		noGitHub bool
		want     bool
	}{
		{githubVerified, false, true},
		{githubNotConfigured, true, true},
		{githubNotConfigured, false, false},
		{githubVerified, true, false},
		{githubSkipped, true, false},
		{githubSkipped, false, false},
		{githubUnverifiable, false, false},
		{githubUnverifiable, true, false},
		{githubFailed, false, false},
		{githubFailed, true, false},
	} {
		if got := serverMayStart(tc.verdict, tc.noGitHub); got != tc.want {
			t.Errorf("a %s App with no GitHub %t may start a control plane: %t, want %t", tc.verdict, tc.noGitHub,
				got, tc.want)
		}
	}
}
