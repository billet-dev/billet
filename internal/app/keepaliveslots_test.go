package app

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/idlestop"
)

// KEEP-ALIVES SHARE A WAKE ONLY WHERE A HOST STOPS WHEN IDLE (#2256): there a first slot falls at the
// next multiple of its interval, near enough the others to keep the host up; anywhere else, one that
// only judges included, it is an interval on.
func TestKeepAliveSlotsAreSharedWhereTheHostStops(t *testing.T) {
	a, cfg, _ := secretsLedger(t)

	app, err := a.CreateApplication(t.Context(), alloc.NewApplication{Name: "backend",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 10, ConcurrentSessions: 5, SessionsPerMinute: 30},
		Ceilings: application.Quotas{Contexts: 100, ConcurrentSessions: 10, SessionsPerMinute: 60}, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	cfg.Server.Browsers = &config.BrowsersConfig{Contexts: &config.BrowserContextsConfig{
		KeepAlive: &config.BrowserKeepAliveConfig{}}}

	at := time.Date(2026, 12, 23, 3, 17, 5, 0, time.UTC)
	boundary := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		idle     *config.IdleStopConfig
		from, to time.Time
	}{
		"never stops":       {nil, at.Add(6 * time.Hour), at.Add(7 * time.Hour)},
		"judged, not stops": {&config.IdleStopConfig{}, at.Add(6 * time.Hour), at.Add(7 * time.Hour)},
		"stops": {&config.IdleStopConfig{Wake: &config.IdleStopWakeConfig{}}, boundary,
			boundary.Add(idlestop.MinWakeLead)},
	} {
		cfg.Server.IdleStop = tc.idle

		c, err := a.CreateBrowserContext(t.Context(), alloc.BrowserContextRequest{ApplicationID: app.ID,
			ExternalID: name, Chosen: `{"locale":"en-US"}`})
		if err != nil {
			t.Fatalf("CreateBrowserContext: %v", err)
		}

		edge, err := newEdgeBrowsers(cfg.Server.Browsers, a, append(keepAliveSlots(cfg),
			browserctl.WithClock(func() time.Time { return at })))
		if err != nil {
			t.Fatalf("newEdgeBrowsers: %v", err)
		}

		k, err := edge.requests.SetKeepAlive(t.Context(), browserctl.KeepAliveRequest{ApplicationID: app.ID,
			ContextID: c.ID, Every: 6 * time.Hour, By: "application test",
			Probe: browser.KeepAliveProbe{URL: "https://app.example/account", SignedIn: "#in", SignedOut: "#out"}})
		if err != nil {
			t.Fatalf("SetKeepAlive: %v", err)
		}

		if k.NextAt.Before(tc.from) || !k.NextAt.Before(tc.to) {
			t.Errorf("%s: the first slot is %s, want one from %s to before %s", name, k.NextAt, tc.from, tc.to)
		}
	}

	// AND ON BOTH SIDES THAT CHOOSE ONE: the edge's requests a first slot, the controller every one after.
	for file, fn := range map[string]string{"edge.go": "func edgeOptions(", "browsers.go": "func newBrowserController("} {
		if !strings.Contains(bodyOfFunc(t, file, fn), "keepAliveSlots(cfg)") {
			t.Errorf("%s's %s does not share keep-alive slots", file, fn)
		}
	}
}
