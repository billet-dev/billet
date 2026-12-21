package main

import (
	"strings"
	"testing"
)

// A MERGE KEY CANNOT CARRY THE BASE'S IDENTITY INTO A RUN (#2367): the rewrite removes
// server.deployment_id where it is written, and the derived file, decoded, is refused if it
// still names one through `<<:`, which the run's own control plane would refuse to start beside.
func TestTheDerivationRefusesAnIdentityInheritedThroughAMergeKey(t *testing.T) {
	t.Parallel()

	const at = "  state_dir: /var/lib/billet/server\n"
	if !strings.Contains(acceptanceBaseConfig, at) {
		t.Fatalf("the base config has no %q to name a deployment beside", at)
	}

	for name, line := range map[string]string{
		"written": "  deployment_id: 0123456789abcdef0123456789abcdef\n",
		"merged":  "  <<: {deployment_id: 0123456789abcdef0123456789abcdef}\n",
	} {
		base := strings.Replace(acceptanceBaseConfig, at, at+line, 1)

		derived, _, err := deriveAcceptanceConfig("billet.yaml", []byte(base), t.TempDir(), "accept", "127.0.0.1:1234", nil)

		switch name {
		case "written":
			if err != nil || strings.Contains(string(derived), "0123456789abcdef0123456789abcdef") {
				t.Errorf("a written deployment_id derived %q, %v; want it removed", derived, err)
			}
		case "merged":
			if err == nil || !strings.Contains(err.Error(), "server.deployment_id") {
				t.Errorf("a merged deployment_id derived %q, %v; want the refusal", derived, err)
			}
		}
	}
}
