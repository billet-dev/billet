package app

import (
	"os"
	"strings"
	"testing"
)

// EVERY ACCEPTED REGISTRATION WAKES THE WORKSPACE CONTROLLER (#2279), held structurally: the control
// plane gives its node plane a WithRegistered that wakes the kick it made, and gives the workspace
// controller that same kick, so a host's fingerprints are asked at once. Without either, a cold
// start's first browser session waited for the controller's next pass (#2280's measurement, 5.0 s).
func TestEveryAcceptedRegistrationWakesTheWorkspaceController(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("controlplane.go")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"workspacesKick:     workspacectl.NewKick(),",
		"nodeplane.WithRegistered(func(string) { cp.workspacesKick.Wake() }),",
		"workspacectl.WithKick(cp.workspacesKick)",
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("controlplane.go does not say %q", want)
		}
	}
}
