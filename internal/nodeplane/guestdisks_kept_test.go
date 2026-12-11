package nodeplane

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// keptDisksRegistrar is a registrar whose ledger kept kept of a node's guest-disks rules, or could
// not say when err is set.
type keptDisksRegistrar struct {
	recordingRegistrar

	kept config.GuestDisks
	err  error
}

func (r *keptDisksRegistrar) NodeGuestDisks(context.Context, string) (config.GuestDisks, error) {
	return r.kept, r.err
}

// A LAUNCH IS HELD TO WHAT THE LEDGER KEPT OF A NODE'S GUEST-DISKS RULES, NOT ONLY TO WHAT ITS LATEST
// REGISTRATION SAID (#1761): a plane restarted under a process hears nothing from its first
// registration, and the ledger keeps what that process said before, which placement reads; a ledger
// that cannot say leaves what the node said, and a node that said nothing is refused.
func TestALaunchIsHeldToWhatTheLedgerKeptOfAHostsGuestDisks(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		said    config.GuestDisks
		kept    config.GuestDisks
		err     error
		refused bool
	}{
		"said nothing, the ledger kept holds": {"", config.GuestDisksHolds, nil, false},
		"said holds, the ledger kept differs": {config.GuestDisksHolds, config.GuestDisksDiffers, nil, true},
		"said nothing, the ledger cannot say": {"", "", errors.New("the ledger is away"), true},
		"said holds, the ledger cannot say":   {config.GuestDisksHolds, "", errors.New("the ledger is away"), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tier := testTier()
			tier.Provider = config.ProviderFirecracker
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithTierCatalog([]config.Tier{tier}),
				WithRegistrar(&keptDisksRegistrar{kept: tc.kept, err: tc.err}), WithCommandTimeout(5*time.Second))

			req := releasedNode()
			req.Version, req.MinVersion = nodeapi.VersionGuestDisks, nodeapi.MinVersion
			req.Provider, req.Architectures = config.ProviderFirecracker, []config.Arch{config.ArchX64}
			req.GuestDisks = tc.said
			if _, err := p.Register(t.Context(), req); err != nil {
				t.Fatalf("register: %v", err)
			}

			lease := testLease()
			lease.Providers = []config.ProviderKind{config.ProviderFirecracker}

			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()

			err := p.NewRunner().Launch(ctx, lease, dispatch.Job{RequestID: 7})
			refused := errors.Is(err, ErrNoNode) && strings.Contains(err.Error(), "guest-disks rules")
			if refused != tc.refused {
				t.Fatalf("launch = %v; refused for its guest-disks rules %t, want %t", err, refused, tc.refused)
			}
		})
	}
}
