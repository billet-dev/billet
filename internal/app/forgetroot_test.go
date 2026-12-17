package app

import (
	"testing"

	"github.com/billet-dev/billet/internal/thinroot"
)

// A POOL NODE'S OWN VOLUME IS ALWAYS ITS TO DISCARD (#1383): the judge a forget asks without opening the
// pool answers a root recorded in the pool held, asking no store, as the pool's disk does; a forget then
// refuses it. The client is nil, so a judge that asked the store would panic.
func TestAPoolNodesOwnVolumeIsNeverForgotten(t *testing.T) {
	t.Parallel()

	if err := (poolStoreJudge{}).RootStoreHolds(t.Context(), "billet-0123456789abcdef", thinroot.RootStore); err != nil {
		t.Fatalf("a root recorded in the pool = %v, want it held", err)
	}
}
