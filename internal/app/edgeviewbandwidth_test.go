package app

import (
	"log/slog"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/edge"
)

// THE EDGE PACES EACH LIVE VIEW, AND EVERY VIEW TOGETHER, TO THE CONFIGURED BUDGETS (#1026, #1346), or to the defaults
// where none is configured; an edge that serves no browser sessions is given no views.
func TestTheEdgePacesViewsToTheConfiguredBandwidth(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	log := slog.New(slog.DiscardHandler)

	served := func(b *config.BrowsersConfig) *config.Config {
		return &config.Config{Server: &config.ServerConfig{
			Edge:     &config.EdgeConfig{Applications: &config.EdgeApplicationsConfig{}},
			Browsers: b,
		}}
	}

	configured, together := config.ByteSize(1<<20), config.ByteSize(64<<20)

	for name, tc := range map[string]struct {
		cfg                *config.Config
		want, wantTogether int64
	}{
		"a configured budget": {cfg: served(&config.BrowsersConfig{ViewBandwidth: &configured,
			EdgeViewBandwidth: &together}), want: 1 << 20, wantTogether: 64 << 20},
		"no budget configured": {cfg: served(&config.BrowsersConfig{}),
			want: int64(config.DefaultViewBandwidth), wantTogether: int64(config.DefaultEdgeViewBandwidth)},
	} {
		var opts edge.Options
		if edgeBrowserOptions(&opts, tc.cfg, a, nil, log) == nil || opts.Views == nil {
			t.Fatalf("%s: the edge was given no live views", name)
		}

		if opts.ViewBandwidth != tc.want {
			t.Errorf("%s: views paced to %d bytes a second, want %d", name, opts.ViewBandwidth, tc.want)
		}

		if opts.EdgeViewBandwidth != tc.wantTogether {
			t.Errorf("%s: every view together paced to %d bytes a second, want %d", name, opts.EdgeViewBandwidth,
				tc.wantTogether)
		}
	}

	var none edge.Options
	if edgeBrowserOptions(&none, served(nil), a, nil, log) != nil || none.Views != nil || none.ViewBandwidth != 0 {
		t.Error("an edge serving no browser sessions was given live views")
	}

	// AN EDGE TAKING NO APPLICATION'S KEY, browsers configured or not, is given none.
	noKeys := served(&config.BrowsersConfig{})
	noKeys.Server.Edge.Applications = nil

	var keyless edge.Options
	if edgeBrowserOptions(&keyless, noKeys, a, nil, log) != nil || keyless.Views != nil {
		t.Error("an edge taking no application's key was given live views")
	}
}
