package tfpolicy

import (
	"os"
	"strings"
	"testing"
)

// THE DEPLOYMENT'S IDENTITY IS FIXED AT ITS FIRST APPLY (#2367): the module's terraform_data ignores
// every later change to its input, and the identity it would choose is no resource that a pin can
// destroy. A plan cannot see either (its overrides stand in for the state), so the module's own text
// is held to them.
func TestTheBrowserDeploymentKeepsTheIdentityItWasGiven(t *testing.T) {
	raw, err := os.ReadFile("../../terraform/modules/browser-deployment/iam.tf")
	if err != nil {
		t.Fatal(err)
	}

	main := string(raw)

	block := func(header string) string {
		start := strings.Index(main, header)
		if start < 0 {
			t.Fatalf("iam.tf declares no %s", header)
		}

		end := strings.Index(main[start:], "\n}\n")
		if end < 0 {
			t.Fatalf("iam.tf's %s does not end", header)
		}

		return main[start : start+end]
	}

	data := block(`resource "terraform_data" "deployment_id" {`)
	if !strings.Contains(data, "ignore_changes = [input]") {
		t.Errorf("the deployment's identity follows a change to its input, so dropping or moving a pin changes "+
			"an identity billet holds:\n%s", data)
	}

	if chosen := block(`resource "random_id" "deployment" {`); strings.Contains(chosen, "count") {
		t.Errorf("the identity the module chooses is counted, so pinning the input destroys it:\n%s", chosen)
	}
}
