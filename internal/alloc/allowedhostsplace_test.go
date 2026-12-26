package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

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

// A LISTED SESSION WAITS FOR ITS HOST AFTER A RESTART (#2256): a control plane that has just started has
// heard from no host, so until its host registers again, and while it is held out of placement, a list
// it enforces is a wait, never the 501 a client takes as final. One decommissioned, or that ran no
// session, or that enforces no list, is not waited for.
func TestAListedSessionWaitsForItsHostAfterARestart(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		wire            int
		browsers, waits bool
		leave           func(t *testing.T, a *Allocator)
	}{
		"not heard from yet": {BrowserHostsWireVersion, true, true, func(t *testing.T, a *Allocator) {
			t.Helper()

			if err := a.ForgetEveryNode(t.Context()); err != nil {
				t.Fatalf("ForgetEveryNode: %v", err)
			}
		}},
		"cordoned": {BrowserHostsWireVersion, true, true, func(t *testing.T, a *Allocator) {
			t.Helper()
			execRawNodes(t, a, `UPDATE nodes SET drained = 1, cordoned_at = 'x', cordon_actor = 'ops'`)
		}},
		"decommissioned": {BrowserHostsWireVersion, true, false, func(t *testing.T, a *Allocator) {
			t.Helper()
			execRawNodes(t, a, `UPDATE nodes SET live = 0, drained = 1, decommissioned_at = 'x'`)
		}},
		"below the wire": {BrowserHostsWireVersion - 1, true, false, func(t *testing.T, a *Allocator) {
			t.Helper()
			execRawNodes(t, a, `UPDATE nodes SET live = 0`)
		}},
		"ran no session": {BrowserHostsWireVersion, false, false, func(t *testing.T, a *Allocator) {
			t.Helper()
			execRawNodes(t, a, `UPDATE nodes SET live = 0`)

			// ITS GOLDEN'S BUILD REGISTERED IT AS RUNNING THEM, which is waited for only so long (#2556).
			now := a.now()
			a.now = func() time.Time { return now.Add(restartWithin) }
		}},
	} {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGolden(t, a, epoch)
		app := newApp(t, a)

		registerBrowserHost(t, a, wsHost, tc.wire, 8, tc.browsers)
		tc.leave(t, a)

		listed := aSessionRequest(app, g)
		listed.AllowedHosts = []string{"example.com"}

		_, _, created := a.CreateBrowserSession(t.Context(), listed)

		for what, err := range map[string]error{
			"the read's judgement": a.JudgeSessionAllowedHosts(t.Context(), listed), "the transaction": created,
		} {
			if tc.waits && what == "the read's judgement" {
				// THE GOLDEN'S OWN PLACEMENT ANSWERS, which knows its store.
				if err != nil {
					t.Errorf("%s: %s answered %v, want none", name, what, err)
				}

				continue
			}

			want := ErrAllowedHostsNotEnforced
			if tc.waits {
				want = ErrBrowserHostStarting
			}

			if !errors.Is(err, want) || errors.Is(err, ErrNoCapacity) != tc.waits {
				t.Errorf("%s: %s answered %v, want %v", name, what, err, want)
			}
		}
	}
}

// registerNothingYet registers wsHost as a Firecracker host whose store does not answer as it comes up does:
// it says nothing of goldens, workspaces or browser sessions, and its fingerprint is asked of nobody.
func registerNothingYet(t *testing.T, a *Allocator) {
	t.Helper()
	registerNothingYetAt(t, a, BrowserHostsWireVersion)
}

func registerNothingYetAt(t *testing.T, a *Allocator, wire int) {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire

	if _, err := a.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
}

// A HOST THAT RAN SESSIONS AND REGISTERS AGAIN SAYING NONE IS STARTING (#2556), for restartWithin from the
// first such registration however often it says so again, in contact, cordoned or gone again; a listed
// session waits for it, and is then refused. One that says it runs them again is placed.
func TestAListedSessionWaitsForAHostThatRanSessionsAndIsStartingAgain(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := at

	a, epoch := newBrowserAllocator(t, nil)
	a.now = func() time.Time { return now }
	g := publishedBrowserGolden(t, a, epoch)
	listed := aSessionRequest(newApp(t, a), g)
	listed.AllowedHosts = []string{"example.com"}

	// judged is the read's judgement, which passes a host held out of placement: the golden's own placement,
	// the transaction's, answers for it.
	answers := func(when string, want, judged error) {
		t.Helper()

		if _, _, err := a.CreateBrowserSession(t.Context(), listed); !errors.Is(err, want) ||
			errors.Is(err, ErrNoCapacity) != errors.Is(want, ErrBrowserHostStarting) {
			t.Errorf("%s: the transaction answered %v, want %v", when, err, want)
		}

		if err := a.JudgeSessionAllowedHosts(t.Context(), listed); !errors.Is(err, judged) {
			t.Errorf("%s: the read's judgement answered %v, want %v", when, err, judged)
		}
	}

	registerBrowserHost(t, a, wsHost, BrowserHostsWireVersion, 8, true)
	registerNothingYet(t, a)
	answers("as it registers again", ErrBrowserHostStarting, ErrBrowserHostStarting)

	execRawNodes(t, a, `UPDATE nodes SET drained = 1, cordoned_at = 'x', cordon_actor = 'ops'`)
	answers("cordoned meanwhile", ErrBrowserHostStarting, nil)

	execRawNodes(t, a, `UPDATE nodes SET drained = 0, cordoned_at = '', cordon_actor = '', live = 0`)
	answers("gone again meanwhile", ErrBrowserHostStarting, nil)

	now = at.Add(restartWithin - time.Second)
	registerNothingYet(t, a)
	answers("just inside the bound, having said so again", ErrBrowserHostStarting, ErrBrowserHostStarting)

	now = at.Add(restartWithin)
	answers("at the bound", ErrAllowedHostsNotEnforced, ErrAllowedHostsNotEnforced)

	registerBrowserHost(t, a, wsHost, BrowserHostsWireVersion, 8, true)

	if _, cmp, err := a.CreateBrowserSession(t.Context(), listed); err != nil || cmp.Node != wsHost {
		t.Errorf("once it says it runs them the session answered %v on %q, want it placed on %s", err, cmp.Node, wsHost)
	}
}

// A HOST THAT SAYS IT RUNS SESSIONS AGAIN IS STILL REMEMBERED: a session judged on the ledger as it was
// just before asks the memory just after, and would otherwise be refused for good as the host became ready.
func TestAHostThatRunsSessionsAgainIsStillRemembered(t *testing.T) {
	t.Parallel()

	a, _ := newBrowserAllocator(t, nil)
	registerBrowserHost(t, a, wsHost, BrowserHostsWireVersion, 8, true)

	if _, before := a.restarted.before(wsHost, a.now()); before {
		t.Fatal("a host that never said it runs none is remembered")
	}

	registerNothingYet(t, a)
	registerBrowserHost(t, a, wsHost, BrowserHostsWireVersion, 8, true)

	if _, before := a.restarted.before(wsHost, a.now()); !before {
		t.Error("a host that runs sessions again was forgotten")
	}
}

// WHAT RAN SESSIONS WAS NOT THIS HOST where its name was taken out of the fleet since, or was on another
// backend or at another site, so a host registering under it saying none is not waited for, remembered
// already or not.
func TestAHostStartingAgainUnderAnothersNameIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	for name, was := range map[string]string{
		"taken out of the fleet": `decommissioned_at = 'x'`,
		"on another backend":     `provider = 'docker'`,
		"at another site":        `site = 'elsewhere'`,
	} {
		for _, remembered := range []bool{true, false} {
			a, epoch := newBrowserAllocator(t, nil)
			listed := aSessionRequest(newApp(t, a), publishedBrowserGolden(t, a, epoch))
			listed.AllowedHosts = []string{"example.com"}

			registerBrowserHost(t, a, wsHost, BrowserHostsWireVersion, 8, true)

			if remembered {
				registerNothingYet(t, a)
			}

			if err := a.JudgeSessionAllowedHosts(t.Context(), listed); errors.Is(err, ErrBrowserHostStarting) != remembered {
				t.Fatalf("%s, before: %v, want a wait %t", name, err, remembered)
			}

			execRawNodes(t, a, `UPDATE nodes SET `+was)
			registerNothingYet(t, a)

			if err := a.JudgeSessionAllowedHosts(t.Context(), listed); !errors.Is(err, ErrAllowedHostsNotEnforced) {
				t.Errorf("%s, remembered %t: %v, want ErrAllowedHostsNotEnforced", name, remembered, err)
			}
		}
	}
}

// BESIDE A HOST THAT ENFORCES LISTS, a session waits for the one starting again only where the golden is that
// host's to run: on its store, though it has not said which yet, and not called stale by the other's
// fingerprint, listed or not.
func TestASessionWaitsForItsGoldensHostStartingAgainBesideAnother(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		store, otherStore string
		how               string
		waits, stale      bool
	}{
		"its own store":                  {wsStore, "third-store", "", true, false},
		"beside another fingerprint":     {wsStore, wsStore, "", true, false},
		"cordoned beside another":        {wsStore, wsStore, "cordoned", true, false},
		"beside another, past the bound": {wsStore, wsStore, "waited for", false, true},
		"below the wire of lists":        {wsStore, wsStore, "below", false, false},
		"another store":                  {"fourth-store", "third-store", "", false, false},
		"another store beside another":   {"fourth-store", wsStore, "", false, true},
	} {
		for _, isListed := range []bool{true, false} {
			a, epoch := newBrowserAllocator(t, nil)
			g := publishedBrowserGolden(t, a, epoch)

			if err := a.MarkGoldenShared(t.Context(), g.ID); err != nil {
				t.Fatalf("MarkGoldenShared: %v", err)
			}

			registerFingerprintedOn(t, a, wsHost, tc.store, browserImage, wsFingerprint, BrowserHostsWireVersion, 8)
			registerFingerprintedOn(t, a, "elsewhere", tc.otherStore, browserImage, "sha256:another",
				BrowserHostsWireVersion, 8)

			if tc.how == "below" {
				registerNothingYetAt(t, a, BrowserHostsWireVersion-1)
			} else {
				registerNothingYet(t, a)
			}

			switch tc.how {
			case "cordoned":
				if err := a.CordonNode(t.Context(), wsHost, "test"); err != nil {
					t.Fatalf("CordonNode: %v", err)
				}
			case "waited for":
				now := a.now()
				a.now = func() time.Time { return now.Add(restartWithin) }
			}

			req := aSessionRequest(newApp(t, a), g)
			if isListed {
				req.AllowedHosts = []string{"example.com"}
			}

			_, _, err := a.CreateBrowserSession(t.Context(), req)
			if !errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrGoldenStale) != tc.stale ||
				errors.Is(err, ErrBrowserHostStarting) != (tc.waits && isListed) {
				t.Errorf("%s, listed %t: %v, want no room, stale %t, a wait for its host %t", name, isListed, err,
					tc.stale, tc.waits)
			}
		}
	}
}

// AND WHERE ANOTHER HOST ENFORCES LISTS BUT CANNOT RUN THE GOLDEN: the golden's own host away is a wait,
// and one away on another store, which will not run it either, is not.
func TestAListedSessionWaitsForItsGoldensHostBesideAnother(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		away  string
		waits bool
	}{{wsStore, true}, {"another-store", false}} {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGolden(t, a, epoch)

		listed := aSessionRequest(newApp(t, a), g)
		listed.AllowedHosts = []string{"example.com"}

		registerBrowserHost(t, a, wsHost, BrowserHostsWireVersion, 8, true)
		execRawNodes(t, a, `UPDATE nodes SET live = 0, golden_store = '`+tc.away+`'`)

		reg := testRegistration("elsewhere", config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = BrowserHostsWireVersion, BrowserHostsWireVersion
		reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, "third-store", true

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}

		if err := a.JudgeSessionAllowedHosts(t.Context(), listed); err != nil {
			t.Fatalf("with a host that enforces lists the read's judgement is %v", err)
		}

		_, _, err := a.CreateBrowserSession(t.Context(), listed)
		if waits := errors.Is(err, ErrBrowserHostStarting); waits != tc.waits || errors.Is(err, ErrNoEnforcingHost) == tc.waits {
			t.Errorf("with a host on %s away: %v, want a wait %v", tc.away, err, tc.waits)
		}
	}
}

// AN AWAY HOST THAT COULD NEVER RUN THE GOLDEN IS NOT WAITED FOR, though it is the only one: one on another
// store, one below the wire an alias golden's fingerprint is asked at, and one whose backend lets no
// session live as long as this one, whose own reason is said.
func TestAnAwayHostThatCouldNeverRunTheGoldenIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		image, set string
		want       error
		guests     []config.GuestOS
	}{
		"the golden's":             {browserImage, ``, ErrBrowserHostStarting, nil},
		"another kind's":           {browserImage, `, provider = 'lambda-microvm'`, ErrNoEnforcingHost, nil},
		"its own, for macOS alone": {browserImage, ``, ErrNoEnforcingHost, []config.GuestOS{config.GuestMacOS}},
		"another store's":          {browserImage, `, golden_store = 'another-store'`, ErrNoEnforcingHost, nil},
		"an alias golden's, below its wire": {"browser-image@verified",
			fmt.Sprintf(`, wire_version = %d`, GoldenFingerprintWireVersion-1), ErrNoEnforcingHost, nil},
		"an alias golden's, at its wire": {"browser-image@verified",
			fmt.Sprintf(`, wire_version = %d`, GoldenFingerprintWireVersion), ErrBrowserHostStarting, nil},
	} {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGoldenOf(t, a, epoch, tc.image)

		a.limits.Nodes = map[string]config.NodePolicy{wsHost: {Name: wsHost, GuestOS: tc.guests}}

		listed := aSessionRequest(newApp(t, a), g)
		listed.AllowedHosts = []string{"example.com"}

		registerBrowserHost(t, a, wsHost, BrowserHostsWireVersion, 8, true)
		execRawNodes(t, a, `UPDATE nodes SET live = 0`+tc.set)

		if _, _, err := a.CreateBrowserSession(t.Context(), listed); !errors.Is(err, tc.want) {
			t.Errorf("%s host away: %v, want %v", name, err, tc.want)
		}
	}
}

func execRawNodes(t *testing.T, a *Allocator, query string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query)

		return err
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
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

// A SESSION REFUSED WHILE ITS ONE NODE RESTARTS IS A WAIT (#2317), from the withdrawal its process sends as
// it stops until a successor that registers ready can take it: with a list or without one, a start answers
// no room or a host starting, which the API says when to ask again after (TestAStartsRefusalIsTheAPIsWord
// and api's), never the not offered a client takes as final; and then it is placed.
func TestASessionWaitsOutItsNodesRestart(t *testing.T) {
	t.Parallel()

	for name, hosts := range map[string][]string{"no list": nil, "a list": {"example.com"}} {
		a, epoch := newBrowserAllocator(t, nil)
		g := publishedBrowserGoldenOf(t, a, epoch, "browser-image@verified")
		req := aSessionRequest(newApp(t, a), g)
		req.AllowedHosts = hosts

		register := func(process string) int64 {
			t.Helper()

			reg := testRegistration(wsHost, config.ProviderFirecracker)
			reg.VCPU, reg.Memory, reg.Incarnation = 8, 16*config.GiB, process
			reg.WireMax, reg.WireVersion = GoldenFingerprintWireVersion, GoldenFingerprintWireVersion
			reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore, reg.RunsBrowsers = true, true, wsStore, true

			next, err := a.RegisterNode(t.Context(), reg)
			if err != nil {
				t.Fatalf("RegisterNode: %v", err)
			}

			return next
		}

		waits := func(when string) {
			t.Helper()

			_, _, created := a.CreateBrowserSession(t.Context(), req)
			if !errors.Is(created, ErrNoCapacity) || errors.Is(created, ErrAllowedHostsNotEnforced) ||
				errors.Is(created, ErrNoEnforcingHost) || errors.Is(created, ErrGoldenStale) ||
				errors.Is(created, ErrBrowserHostStarting) != (hosts != nil) {
				t.Errorf("%s, %s: a start answered %v, want a wait", name, when, created)
			}

			if err := a.JudgeSessionAllowedHosts(t.Context(), req); err != nil {
				t.Errorf("%s, %s: its list was judged %v, want its placement to answer", name, when, err)
			}
		}

		// AN ORDINARY HOST BEFORE ITS STOP, asked its fingerprint under the registration it then withdraws, so
		// only the withdrawal, and then that registration's end, keeps a session from it.
		stopping := register("before")
		if err := a.RecordNodeFingerprint(t.Context(), wsHost, stopping, g.FingerprintKey(), wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		if err := a.NodeWithdrawn(t.Context(), wsHost, stopping, "before"); err != nil {
			t.Fatalf("NodeWithdrawn: %v", err)
		}

		waits("withdrawn")

		started := register("after")

		waits("registered again, not yet asked its fingerprint")

		if err := a.RecordNodeFingerprint(t.Context(), wsHost, started, g.FingerprintKey(), wsFingerprint); err != nil {
			t.Fatalf("RecordNodeFingerprint: %v", err)
		}

		if _, cmp, err := a.CreateBrowserSession(t.Context(), req); err != nil || cmp.Node != wsHost {
			t.Errorf("%s, once it is back: %v on %q, want it placed", name, err, cmp.Node)
		}
	}
}
