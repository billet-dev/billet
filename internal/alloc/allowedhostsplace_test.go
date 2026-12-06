package alloc

import (
	"errors"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// registerBrowserHostAt registers wsHost again at wire with vcpu, its fingerprint recorded again.
func registerBrowserHostAt(t *testing.T, a *Allocator, wire, vcpu int) {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = vcpu, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, true

	next, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, browserImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}
}

// A LISTED SESSION IS PLACED ONLY WHERE ITS LIST IS ENFORCED (BrowserHostsWireVersion, #1031): with
// no host at that wire it is refused as not enforced, before and inside its transaction alike, and
// records nothing; with one it is placed there with its list; and an enforcing host with no room is
// no room, as any session's, which a retry may change.
func TestAListedSessionIsPlacedOnlyWhereItsListIsEnforced(t *testing.T) {
	t.Parallel()

	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com", "amazon.com"}

	if _, _, err := a.CreateBrowserSession(ctx, listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Fatalf("a listed session with no host at wire %d answered %v, want ErrAllowedHostsNotEnforced",
			BrowserHostsWireVersion, err)
	}

	if err := a.JudgeSessionAllowedHosts(ctx, listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("the read's judgement with no host at wire %d answered %v, want ErrAllowedHostsNotEnforced",
			BrowserHostsWireVersion, err)
	}

	registerBrowserHostAt(t, a, BrowserHostsWireVersion, 8)

	if err := a.JudgeSessionAllowedHosts(ctx, listed); err != nil {
		t.Errorf("the read's judgement with a host at wire %d answered %v, want nil", BrowserHostsWireVersion, err)
	}

	s, cmp, err := a.CreateBrowserSession(ctx, listed)
	if err != nil {
		t.Fatalf("a listed session with a host at wire %d answered %v", BrowserHostsWireVersion, err)
	}

	if cmp.Node != wsHost || !slices.Equal(sessionOf(t, a, s.ID).AllowedHosts, []string{"amazon.com", "www.amazon.com"}) {
		t.Errorf("the session was placed on %q with %v, want %s with its list", cmp.Node,
			sessionOf(t, a, s.ID).AllowedHosts, wsHost)
	}
}

// AN ENFORCING HOST WITH NO ROOM IS NO ROOM (#1031), never a list not enforced: the host is
// there, and a retry once it has room is placed.
func TestAListedSessionOnAFullEnforcingHostIsNoRoom(t *testing.T) {
	t.Parallel()

	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	registerBrowserHostAt(t, a, BrowserHostsWireVersion, 1)

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com"}

	_, _, err := a.CreateBrowserSession(t.Context(), listed)
	if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("a listed session on an enforcing host with no room answered %v, want ErrNoCapacity alone", err)
	}
}
