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

func refScopedTier() config.Tier {
	tier := testTier()
	tier.Trust = config.WorkloadUntrusted
	tier.CacheScope = &config.CacheScope{Owner: "acme", Repository: "api"}
	tier.Cache = &config.TierCache{Publish: config.CachePublishRefScoped}

	return tier
}

// A REF-SCOPED TIER IS NOT SENT TO A NODE THAT DOES NOT KNOW IT (#1720): an older node
// refuses a publish policy it does not know, so the plane refuses it before dispatch, in
// words, on a node one version below; and a node at the version is given the launch with
// the policy.
func TestARefScopedTierIsNotLaunchedOnAnOlderNode(t *testing.T) {
	t.Parallel()

	t.Run("one version below", func(t *testing.T) {
		t.Parallel()

		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
			WithTierCatalog([]config.Tier{refScopedTier()}), WithRegistrar(&recordingRegistrar{}))

		older := releasedNode()
		older.Version = nodeapi.VersionRefQuota - 1
		if _, err := p.Register(t.Context(), older); err != nil {
			t.Fatalf("register: %v", err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		err := p.NewRunner().Launch(ctx, testLease(), dispatch.Job{RequestID: 7})
		if !errors.Is(err, ErrNoNode) || !strings.Contains(err.Error(), "scopes its sticky disks and Go build cache by ref") {
			t.Fatalf("launch = %v, want ErrNoNode naming the ref-scoped caches", err)
		}
	})

	t.Run("at the version", func(t *testing.T) {
		t.Parallel()

		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute,
			WithTierCatalog([]config.Tier{refScopedTier()}), WithCommandTimeout(5*time.Second))

		at := releasedNode()
		at.Version, at.Incarnation = nodeapi.VersionRefQuota, ""
		if _, err := p.Register(t.Context(), at); err != nil {
			t.Fatalf("register: %v", err)
		}

		launched := make(chan error, 1)
		go func() {
			launched <- p.NewRunner().Launch(t.Context(), testLease(), dispatch.Job{RequestID: 7})
		}()

		cmd, took, err := p.Poll(t.Context(), "n1", "")
		if err != nil || !took || cmd.Kind != nodeapi.CommandLaunch {
			t.Fatalf("poll = %+v, %t, %v; want the launch", cmd, took, err)
		}

		if cmd.Tier == nil || cmd.Tier.Cache == nil || cmd.Tier.Cache.Publish != config.CachePublishRefScoped ||
			cmd.Tier.Cache.RefQuota != config.DefaultRefQuota {
			t.Fatalf("the launch's tier = %+v; want its cache ref-scoped, its repository's quota with it", cmd.Tier)
		}

		if err := p.Result("n1", "", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
			t.Fatalf("result: %v", err)
		}

		if err := <-launched; err != nil {
			t.Fatalf("launch: %v", err)
		}
	})
}
