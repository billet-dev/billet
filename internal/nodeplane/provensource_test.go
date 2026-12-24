package nodeplane

import (
	"log/slog"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// A REPOSITORY'S CLOSED PULL REQUESTS ARE ASKED THROUGH ITS REF-SCOPED TIER WHERE IT HAS ONE
// (#1733), whatever the labels' order: two targets' tiers may serve one repository, each with an
// App of its own, and the ref-scoped one's is the App told to hold pull_requests: read. A tier
// that publishes nothing by proof is never asked through.
func TestTheRefScopedTierIsAskedThroughFirst(t *testing.T) {
	t.Parallel()

	tier := func(label string, publish config.CachePublish) config.Tier {
		return config.Tier{Label: label, Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
			Memory: 8 * config.GiB, Image: "ubuntu-2404-x64", Trust: config.WorkloadUntrusted,
			CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"}, Cache: &config.TierCache{Publish: publish}}
	}
	off, first := tier("a", config.CachePublishTrustedOnly), tier("b", config.CachePublishDefaultBranch)
	off.Trust = config.WorkloadTrusted
	second, scoped := tier("c", config.CachePublishDefaultBranch), tier("d", config.CachePublishRefScoped)

	for want, tiers := range map[string][]config.Tier{
		"d": {off, first, second, scoped}, "b": {off, first, second}, "": {off},
	} {
		p := New(slog.New(slog.DiscardHandler), "dep", time.Minute, WithTierCatalog(tiers))

		got, _, ok := p.provenTierFor("acme", "api")
		if got.Label != want || ok != (want != "") {
			t.Errorf("asked through %q (%t), want %q", got.Label, ok, want)
		}
	}
}
