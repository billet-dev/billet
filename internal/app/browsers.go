package app

import (
	"log/slog"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/idlestop"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// newBrowserController is the controller's browser session controller (#1022), over the
// node wire this controller serves. It is built whether or not server.browsers is
// configured: a deployment that stopped configuring it still has sessions charged until
// each one's compute is proved gone, and only this settles them.
func newBrowserController(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane, deployment string,
	steering []browserctl.Option,
) (*browserctl.Controller, error) {
	var block *config.BrowsersConfig
	if cfg.Server != nil {
		block = cfg.Server.Browsers
	}

	// EVERY SESSION IS REFUSED THE OPERATOR'S DENY LIST, as every workspace is (#1469), and a
	// context's profiles are carried where server.browsers.contexts names a store (#1023), both
	// before the harness's own steering, which may replace them.
	opts := append(keepAliveSlots(cfg), browserctl.WithDeny(workspaceDeny(cfg)))

	// EACH SESSION'S EGRESS MEASURED where the operator says the edge sees its peers (#1565).
	if url := egressProbeURL(cfg); url != "" {
		opts = append(opts, browserctl.WithEgressProbe(url))
	}

	if contextsKept(cfg) {
		profiles, err := newBrowserProfiles(cfg, a, plane, deployment, nil)
		if err != nil {
			return nil, err
		}

		opts = append(opts, browserctl.WithProfiles(profiles))
	}

	opts = append(opts, steering...)

	return browserctl.New(a, plane, block, slog.Default(), opts...)
}

// keepAliveSlots has keep-alives share a wake on a deployment whose host stops when idle (#2256):
// their slots fall within idlestop.MinWakeLead of each other, which is as near as due work must be
// to keep the host up, so one wake serves them all. The edge's requests and the controller each
// take it, since the first sets a context's first slot and the second every one after.
func keepAliveSlots(cfg *config.Config) []browserctl.Option {
	if cfg.Server == nil || cfg.Server.IdleStop == nil || cfg.Server.IdleStop.Wake == nil {
		return nil
	}

	return []browserctl.Option{browserctl.WithSharedSlots(idlestop.MinWakeLead)}
}

// egressProbeURL is the edge's probe a session's start carries (#1565): empty where
// server.browsers.egress_probe is off.
func egressProbeURL(cfg *config.Config) string {
	if cfg.Server == nil || cfg.Server.Browsers == nil || !cfg.Server.Browsers.EgressProbe || cfg.Server.Edge == nil {
		return ""
	}

	return cfg.Server.Edge.Origin() + egressProbePath
}

// egressProbePath is the edge's probe route (edge's POST /browser/egress-probe).
const egressProbePath = egressprobe.Path

// workspaceDeny is server.workspaces.network.egress.deny, none where it is not configured.
func workspaceDeny(cfg *config.Config) []string {
	if cfg.Server == nil || cfg.Server.Workspaces == nil || cfg.Server.Workspaces.Network == nil {
		return nil
	}

	return cfg.Server.Workspaces.Network.Deny
}
