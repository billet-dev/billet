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

// A PROCESS THAT RE-REGISTERS AFTER DISPATCH SAYING ITS GUEST-DISKS RULES DO NOT HOLD DOES NOT TAKE AN
// UNTRUSTED RUNNER QUEUED BEFORE (#1761), as an architecture's launch is held at delivery; one
// saying they hold does.
func TestAProcessThatNowSaysItsGuestDisksDoNotHoldDoesNotTakeAnUntrustedRunner(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		then config.GuestDisks
		took bool
	}{
		"now differs": {config.GuestDisksDiffers, false},
		"still holds": {config.GuestDisksHolds, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tier := testTier()
			tier.Provider = config.ProviderFirecracker
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithTierCatalog([]config.Tier{tier}),
				WithRegistrar(&recordingRegistrar{}), WithCommandTimeout(5*time.Second))

			node := func(incarnation string, said config.GuestDisks) nodeapi.RegisterRequest {
				req := releasedNode()
				req.Version, req.MinVersion = nodeapi.VersionGuestDisks, nodeapi.MinVersion
				req.Provider, req.Architectures = config.ProviderFirecracker, []config.Arch{config.ArchX64}
				req.Incarnation, req.GuestDisks = incarnation, said

				return req
			}
			if _, err := p.Register(t.Context(), node("n1-1", config.GuestDisksHolds)); err != nil {
				t.Fatalf("register: %v", err)
			}

			lease := testLease()
			lease.Providers = []config.ProviderKind{config.ProviderFirecracker}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			launched := make(chan error, 1)
			go func() {
				launched <- p.NewRunner().Launch(ctx, lease, dispatch.Job{RequestID: 7})
			}()
			waitForQueued(t, p, "n1")

			if _, err := p.Register(t.Context(), node("n1-2", tc.then)); err != nil {
				t.Fatalf("re-register: %v", err)
			}

			// THE POLL IS WHAT DELIVERY REFUSES IN, and with nothing left to give it long-polls,
			// so its own deadline ends it.
			pollCtx, pollCancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer pollCancel()

			cmd, took, err := p.Poll(pollCtx, "n1", "n1-2")
			if err != nil && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("poll: %v", err)
			}
			if took != tc.took {
				t.Fatalf("the re-registered process took the launch: %t, want %t (%+v)", took, tc.took, cmd)
			}

			if !tc.took {
				if err := <-launched; err == nil || !strings.Contains(err.Error(), "guest-disks rules hold") {
					t.Fatalf("launch = %v, want the delivery refusal naming the guest-disks rules", err)
				}

				return
			}

			if err := p.Result("n1", "n1-2", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
				t.Fatalf("result: %v", err)
			}
			if err := <-launched; err != nil {
				t.Fatalf("launch: %v", err)
			}
		})
	}
}
