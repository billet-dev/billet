package node

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// A DESTROY OF A REQUEST UNKNOWN BEFORE A RECOVERY SUCCEEDED IS COULD-NOT-TELL (#1172).
//
// A process whose recovery keeps failing serves in draining mode, so the plane's destroys reach
// it. One for a request it has no entry for may be one whose compute an earlier process left
// running here and this one has not adopted: answered success, the plane would release its
// lease with the instance still running. It fails, which keeps the lease, and is no custody
// claim; once a recovery has succeeded, a request nothing was started for is success again.
func TestADestroyOfAnUnknownRequestBeforeARecoveryIsCouldNotTell(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	p.add(&provider.Instance{ID: "left", Name: provider.InstanceName("deadbeef"), Running: true})

	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	err := r.Destroy(t.Context(), 41)
	if err == nil || errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("a destroy of an unknown request before any recovery answered %v, want a failure "+
			"that is no custody claim", err)
	}

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if err := r.Destroy(t.Context(), 41); err != nil {
		t.Fatalf("a destroy of an unknown request once a recovery succeeded answered %v, want success", err)
	}
}
