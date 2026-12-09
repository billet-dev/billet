package nodeplane

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/nodeapi"
)

// AN UNTRUSTED TIER'S RUNNER IS NOT LAUNCHED ON A FIRECRACKER HOST THAT NOW SAYS ITS GUEST-DISKS
// RULES DO NOT HOLD (#1761), for the architecture's reason: placement read the ledger at escrow,
// and the host may have registered since saying so. A host saying they hold, a trusted tier,
// and a host below the wire that says them are each sent the launch.
func TestAnUntrustedRunnerIsNotLaunchedOnAHostNowSayingItsGuestDisksDoNotHold(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		trust   config.WorkloadTrust
		wire    int
		said    config.GuestDisks
		refused bool
	}{
		"differs":                  {"", nodeapi.VersionGuestDisks, config.GuestDisksDiffers, true},
		"unread":                   {"", nodeapi.VersionGuestDisks, config.GuestDisksUnread, true},
		"not said":                 {"", nodeapi.VersionGuestDisks, "", true},
		"holds":                    {"", nodeapi.VersionGuestDisks, config.GuestDisksHolds, false},
		"a trusted tier":           {config.WorkloadTrusted, nodeapi.VersionGuestDisks, config.GuestDisksDiffers, false},
		"below the wire, unjudged": {"", nodeapi.VersionGuestDisks - 1, config.GuestDisksDiffers, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tier := testTier()
			tier.Provider, tier.Trust = config.ProviderFirecracker, tc.trust
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithTierCatalog([]config.Tier{tier}),
				WithRegistrar(&recordingRegistrar{}), WithCommandTimeout(5*time.Second))

			req := releasedNode()
			req.Version, req.MinVersion = tc.wire, nodeapi.MinVersion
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
