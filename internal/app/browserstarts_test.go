package app

import (
	"testing"

	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/config"
)

// A HOST IS ASKED AS MANY SESSIONS' STARTS AT ONCE AS ITS NODE RUNS (#1132): the controller's
// bound is a Firecracker node's launch concurrency, the only provider that runs sessions.
func TestAHostIsAskedTheStartsItsNodeRuns(t *testing.T) {
	t.Parallel()

	if got, want := browserctl.StartsPerHost, nodeLaunchConcurrency(config.ProviderFirecracker); got != want {
		t.Errorf("the controller asks a host %d starts at once, and a Firecracker node runs %d", got, want)
	}
}
