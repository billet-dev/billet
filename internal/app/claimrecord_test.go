package app

import (
	"errors"
	"io"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// A CONTROLLER RECORDS ITS CLAIM ONCE IT HOLDS IT, with its deployment and the claim's
// epoch, where the sealing key commands look (#1530); a record it cannot write stops
// nothing, since those commands then only cannot tell.
func TestAControllerRecordsItsClaimOnceItHoldsIt(t *testing.T) {
	t.Parallel()
	for _, fails := range []bool{false, true} {
		identity := ledgertest.Dir(t)
		cfg := &config.Config{Server: &config.ServerConfig{
			Listen: "127.0.0.1:0", IdentityDir: identity, MaxVCPU: 8, MaxMemory: 16 * config.GiB,
		}}
		type recorded struct {
			deployment string
			epoch      int64
		}
		var calls []recorded
		host := Host{
			ServerAccess: noIdentityAccess, AuthorityLock: noIdentityAccess,
			Ready: func() error { return nil }, Status: func(string) error { return nil }, Out: io.Discard,
			ClaimRecord: func(deployment string, epoch int64) error {
				calls = append(calls, recorded{deployment, epoch})
				if fails {
					return errors.New("the runtime directory is read-only")
				}

				return nil
			},
		}
		cp, err := OpenControlPlane(t.Context(), cfg, host, nil, ControlPlaneOptions{})
		if err != nil {
			t.Fatalf("OpenControlPlane: %v", err)
		}
		if len(calls) != 0 {
			t.Fatalf("the claim was recorded before it was taken: %+v", calls)
		}
		ctl, err := cp.BecomeController(t.Context(), func() {})
		if err != nil {
			_ = cp.Close()
			t.Fatalf("BecomeController with a record that fails %v: %v", fails, err)
		}
		if len(calls) != 1 || calls[0].deployment != cp.deployment || calls[0].epoch != ctl.claim.Epoch ||
			ctl.claim.Epoch <= 0 {
			t.Errorf("recorded %+v for deployment %s at epoch %d", calls, cp.deployment, ctl.claim.Epoch)
		}
		ctl.Close()
		_ = cp.Close()
	}
}
