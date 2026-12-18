package alloc

import (
	"errors"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// registerBrowserHostAt registers wsHost again at wire with vcpu, its fingerprint recorded again.
func registerBrowserHostAt(t *testing.T, a *Allocator, wire, vcpu int) {
	t.Helper()

	registerBrowserHost(t, a, wsHost, wire, vcpu, true)
}

// registerBrowserHost registers name on wsStore at wire with vcpu, running browser sessions or
// not, its fingerprint recorded.
func registerBrowserHost(t *testing.T, a *Allocator, name string, wire, vcpu int, browsers bool) {
	t.Helper()

	reg := testRegistration(name, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = vcpu, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, browsers

	next, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(t.Context(), name, next, browserImage, wsFingerprint); err != nil {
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

	// A HOST AT THE WIRE THAT RUNS NO BROWSER SESSION enforces nothing for one.
	registerBrowserHost(t, a, "notbrowsing", BrowserHostsWireVersion, 8, false)

	if _, _, err := a.CreateBrowserSession(ctx, listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Fatalf("a listed session with no browser host at wire %d answered %v, want ErrAllowedHostsNotEnforced",
			BrowserHostsWireVersion, err)
	}

	if got, err := a.BrowserSessionsOf(ctx, app.ID, true, 10); err != nil || len(got) != 0 {
		t.Fatalf("a refused listed session was recorded: %d sessions, %v", len(got), err)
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

	// AND A HOST BELOW THE WIRE WITH ROOM, which a listed session is never placed on.
	registerBrowserHost(t, a, "older", BrowserHostsWireVersion-1, 8, true)

	if err := a.MarkGoldenShared(t.Context(), g.ID); err != nil {
		t.Fatal(err)
	}

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com"}

	_, _, err := a.CreateBrowserSession(t.Context(), listed)
	if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrAllowedHostsNotEnforced) ||
		errors.Is(err, ErrNoEnforcingHost) {
		t.Fatalf("a listed session on an enforcing host with no room answered %v, want ErrNoCapacity alone", err)
	}

	// THE OLDER HOST TAKES A SESSION WITH NO LIST, so its room was there to be refused.
	if _, cmp, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); err != nil || cmp.Node != "older" {
		t.Fatalf("a session with no list answered %v on %q, want it placed on the older host", err, cmp.Node)
	}

	// ONCE THE ENFORCING HOST HAS ROOM, the listed session is placed there.
	registerBrowserHostAt(t, a, BrowserHostsWireVersion, 8)

	if _, cmp, err := a.CreateBrowserSession(t.Context(), listed); err != nil || cmp.Node != wsHost {
		t.Errorf("a listed session once its host has room answered %v on %q, want %s", err, cmp.Node, wsHost)
	}
}

// A LISTED SESSION WHOSE ONLY HOST AT THE WIRE COULD NEVER RUN ITS GOLDEN SAYS SO FOR THAT GOLDEN
// (#1031): a host at the wire on another store is no host the golden is restored on, which is no
// room for that golden (so a caller tries an older one) and ErrNoEnforcingHost, never the session's
// own refusal, which only every golden answering so makes.
func TestAListedSessionWhoseOnlyEnforcingHostCannotRunItIsNoRoomForItsGolden(t *testing.T) {
	t.Parallel()

	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	reg := testRegistration("elsewhere", config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = BrowserHostsWireVersion, BrowserHostsWireVersion
	reg.RunsWorkspaces, reg.GoldenStore, reg.RunsBrowsers = true, "ceph:another/pool", true

	if _, err := a.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com"}

	_, _, err := a.CreateBrowserSession(t.Context(), listed)
	if !errors.Is(err, ErrNoCapacity) || !errors.Is(err, ErrNoEnforcingHost) ||
		errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("a listed session whose only host at the wire is on another store answered %v, want no room "+
			"for its golden, with no host enforcing its list", err)
	}
}

// A KIND TOLD IT ENFORCES NO LIST IS PLACED NO LISTED SESSION (#1031): `billet dev browsers` whose
// gateway could not be served. Its host takes a session with no list, so its room was there, and a
// listed one is refused as enforced nowhere.
func TestAKindToldItEnforcesNoListIsPlacedNoListedSession(t *testing.T) {
	t.Parallel()

	a, epoch := newBrowserAllocator(t, nil)
	WithHostsUnenforced(config.ProviderFirecracker)(a)

	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)

	registerBrowserHostAt(t, a, BrowserHostsWireVersion, 8)

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"www.amazon.com"}

	if _, _, err := a.CreateBrowserSession(t.Context(), listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("a listed session on a kind told it enforces none answered %v, want ErrAllowedHostsNotEnforced", err)
	}

	if err := a.JudgeSessionAllowedHosts(t.Context(), listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
		t.Errorf("the read's judgement answered %v, want ErrAllowedHostsNotEnforced", err)
	}

	if _, cmp, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); err != nil || cmp.Node != wsHost {
		t.Errorf("a session with no list answered %v on %q, want it placed on %s", err, cmp.Node, wsHost)
	}
}

// A LISTED SESSION WAITS FOR A HOST THAT IS STARTING (#2279): a live host whose compute is browser
// sessions alone, at the wire that enforces a list, that has not yet said it runs them answers a
// wait (no room, ErrBrowserHostStarting), before and inside the transaction alike, never the 501 a
// retry would not change; one below that wire, or of a kind that runs other work, is no such wait.
func TestAListedSessionWaitsForAHostThatIsStarting(t *testing.T) {
	t.Parallel()

	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	ctx := t.Context()
	app := newApp(t, a)

	listed := aSessionRequest(app, g)
	listed.AllowedHosts = []string{"example.com"}

	starting := func(name string, wire int) {
		t.Helper()

		reg := testRegistration(name, config.ProviderLambdaMicroVM)
		reg.WireMax, reg.WireVersion = wire, wire

		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}
	}

	// BELOW THE WIRE, and a host of another kind that runs none: no host will enforce it.
	starting("old", BrowserHostsWireVersion-1)
	registerBrowserHost(t, a, "notbrowsing", BrowserHostsWireVersion, 8, false)

	if err := a.JudgeSessionAllowedHosts(ctx, listed); !errors.Is(err, ErrAllowedHostsNotEnforced) ||
		errors.Is(err, ErrBrowserHostStarting) {
		t.Fatalf("with no host that will enforce it: %v, want ErrAllowedHostsNotEnforced", err)
	}

	// AT THE WIRE, its compute browser sessions alone, not yet saying it runs them: a wait.
	starting("starting", BrowserHostsWireVersion)

	_, _, created := a.CreateBrowserSession(ctx, listed)

	for what, err := range map[string]error{
		"the read's judgement": a.JudgeSessionAllowedHosts(ctx, listed),
		"the transaction":      created,
	} {
		if !errors.Is(err, ErrBrowserHostStarting) || !errors.Is(err, ErrNoCapacity) ||
			errors.Is(err, ErrAllowedHostsNotEnforced) {
			t.Errorf("%s with a host starting answered %v, want ErrBrowserHostStarting as no room", what, err)
		}
	}

	if got, err := a.BrowserSessionsOf(ctx, app.ID, true, 10); err != nil || len(got) != 0 {
		t.Fatalf("a listed session that waits was recorded: %d sessions, %v", len(got), err)
	}
}

// A HOST IS WAITED FOR ITS FINGERPRINT ONLY WHERE IT WILL BE ASKED (#2279): an alias golden's is
// asked of a host at GoldenFingerprintWireVersion or newer, so one below it that says it runs
// sessions is no wait (the list is not enforced), and one at it is.
func TestAHostIsWaitedForItsFingerprintOnlyWhereItWillBeAsked(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		wire  int
		waits bool
	}{
		{GoldenFingerprintWireVersion - 1, false},
		{GoldenFingerprintWireVersion, true},
	} {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGoldenOf(t, a, epoch, "browser-image@verified")
		ctx := t.Context()

		listed := aSessionRequest(newApp(t, a), g)
		listed.AllowedHosts = []string{"example.com"}

		reg := testRegistration(wsHost, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = tc.wire, tc.wire
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, true

		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		_, _, err := a.CreateBrowserSession(ctx, listed)
		if waits := errors.Is(err, ErrBrowserHostStarting); waits != tc.waits {
			t.Errorf("an alias golden's host at wire %d, not asked its fingerprint: %v, want a wait %v", tc.wire, err,
				tc.waits)
		}
	}
}
