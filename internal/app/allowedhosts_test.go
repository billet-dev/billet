package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// A DEPLOYMENT THAT REQUIRES A LIST OF ALLOWED HOSTS HOLDS EVERY ALLOCATOR BUILT FROM IT TO IT
// (server.browsers.require_allowed_hosts, #1031), through NewAllocator as the control plane's
// is: a session with no list is refused as requiring one, and without the key it is judged
// further, here refused for its golden, which a session's list is decided before.
func TestARequiredListReachesTheAllocator(t *testing.T) {
	t.Parallel()

	for _, required := range []bool{true, false} {
		db, err := state.Open(t.Context(), ledgertest.Dir(t))
		if err != nil {
			t.Fatalf("state.Open: %v", err)
		}

		t.Cleanup(func() { _ = db.Close() })

		cfg := &config.Config{Server: &config.ServerConfig{MaxVCPU: 8, MaxMemory: 16 * config.GiB,
			Browsers: &config.BrowsersConfig{RequireAllowedHosts: required}}}

		a, err := NewAllocator(cfg, db)
		if err != nil {
			t.Fatalf("NewAllocator: %v", err)
		}

		quotas := application.Quotas{Contexts: 10, ConcurrentSessions: 5, SessionsPerMinute: 30}

		app, err := a.CreateApplication(t.Context(), alloc.NewApplication{Name: "backend",
			Owner:  alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
			Quotas: quotas, Ceilings: quotas, By: "operator ops"})
		if err != nil {
			t.Fatalf("CreateApplication: %v", err)
		}

		_, _, err = a.CreateBrowserSession(t.Context(), alloc.BrowserSessionRequest{ApplicationID: app.ID,
			GoldenID: "0123456789abcdef0123456789abcdef", Asked: `{"locale":"en-US"}`, Learn: true,
			IdleTimeout: 5 * time.Minute, Lifetime: time.Hour, StartWithin: 2 * time.Minute})

		refusedForAList := errors.Is(err, alloc.ErrAllowedHostsNotEnforced) &&
			strings.Contains(err.Error(), "requires a list")

		switch {
		case required && !refusedForAList:
			t.Errorf("a session with no list under the requirement = %v, want it refused as requiring one", err)
		case !required && (err == nil || refusedForAList):
			t.Errorf("a session with no list and no requirement = %v, want it judged past its list", err)
		}
	}
}
