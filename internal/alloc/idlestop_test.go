package alloc

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// THE IDLE STOP READS WHAT IS UNDER WAY AND WHAT IS DUE, from a real ledger (#2256): a quiet
// deployment reads quiet, with its one node and no claim of the node's present registration; a
// running session is a session and a compute; a keep-alive set later and a webhook owed for the
// session are the earliest of each; and a claim the node reported under its present
// registration reads as current.
func TestTheIdleStopReadsWhatIsUnderWayAndWhatIsDue(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)

	quiet, err := f.a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if quiet.OpenSessions != 0 || quiet.OpenComputes != 0 || quiet.Building != 0 || quiet.RolloutOpen ||
		!quiet.NextKeepAlive.IsZero() || !quiet.NextWebhook.IsZero() {
		t.Fatalf("a quiet deployment reads %+v", quiet)
	}

	if len(quiet.Nodes) != 1 || quiet.Nodes[0].Name != wsHost || !quiet.Nodes[0].Live || quiet.Nodes[0].Current {
		t.Fatalf("its node reads %+v, want %s live, no claim of its present registration", quiet.Nodes, wsHost)
	}

	// A KEEP-ALIVE SET LATER IS THE EARLIEST DUE, and a second later still is not.
	c := f.readyContext(t, "user-1")
	later := f.clock.Now().Add(3 * time.Hour)

	for i, at := range []time.Time{later, later.Add(time.Hour)} {
		ctx := c
		if i == 1 {
			ctx = f.readyContext(t, "user-2")
		}

		if _, err := f.a.SetKeepAlive(t.Context(), KeepAliveSet{ApplicationID: f.app.ID, ContextID: ctx.ID,
			Every: 6 * time.Hour, NextAt: at, By: "application",
			Probe: browser.KeepAliveProbe{URL: "https://example.com/account", SignedIn: "#a", SignedOut: "form"}}); err != nil {
			t.Fatalf("SetKeepAlive: %v", err)
		}
	}

	// A RUNNING SESSION IS A SESSION AND A COMPUTE.
	startedSession(t, f.a, f.app, f.g)

	busy, err := f.a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if busy.OpenSessions != 1 || busy.OpenComputes != 1 || !busy.NextKeepAlive.Equal(later) {
		t.Errorf("a running session and two keep-alives read %d sessions, %d computes, next keep-alive %v; "+
			"want 1, 1, %v", busy.OpenSessions, busy.OpenComputes, busy.NextKeepAlive, later)
	}

	// A CLAIM REPORTED UNDER THE NODE'S PRESENT REGISTRATION IS CURRENT.
	if err := f.a.RecordUpgradeClaim(t.Context(), wsHost, f.epoch, `{"state":"none"}`); err != nil {
		t.Fatalf("RecordUpgradeClaim: %v", err)
	}

	claimed, err := f.a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if len(claimed.Nodes) != 1 || !claimed.Nodes[0].Current || claimed.Nodes[0].Claim != `{"state":"none"}` {
		t.Errorf("a reported claim reads %+v", claimed.Nodes)
	}
}

// A BUILD, AN OPEN ROLLOUT AND A DECOMMISSIONED NODE ARE READ AS THEY STAND: a golden whose build
// was asked is a build and its builder a compute, an open rollout is open, and a decommissioned
// host is no node of the deployment's.
func TestTheIdleStopReadsABuildARolloutAndANodeGone(t *testing.T) {
	t.Parallel()

	a, _ := newBrowserAllocator(t, nil)

	if _, _, err := a.RequestGoldenBuild(t.Context(), GoldenBuildRequest{Kind: workspace.GoldenBrowser,
		Image: browserImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"}); err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	building, err := a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if building.Building != 1 || building.OpenComputes != 1 || building.RolloutOpen || len(building.Nodes) != 1 {
		t.Fatalf("a golden building reads %+v, want one build, one compute, no rollout, one node", building)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO rollouts (id, generation, channel, target_version,
			target_digest, policy, controller_phase, prior_version, state, created_by, created_at, finished_at,
			terminal_reason) VALUES ('r1', 1, 'stable', 'v1.0.0', ?, '', '', '', 'open', 'test', '', '', '')`,
			strings.Repeat("a", 64)); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE nodes SET decommissioned_at = '2026-12-19T00:00:00Z'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	after, err := a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if !after.RolloutOpen || len(after.Nodes) != 0 {
		t.Errorf("an open rollout and a decommissioned node read %+v, want the rollout open and no node", after)
	}
}

// AN OWED WEBHOOK DELIVERY IS DUE, its first attempt now, and one delivered is not.
func TestAnOwedWebhookDeliveryIsDue(t *testing.T) {
	t.Parallel()

	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	dk, err := webhookKey(t, a, ring, keyID, app.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.PutApplicationWebhook(t.Context(), SealedWebhook{ApplicationID: app.ID, DataKeyID: dk.ID,
		SealedURL: "sealed-url", SealedSecret: "sealed-1"}, WebhookSet, "operator ops"); err != nil {
		t.Fatal(err)
	}

	before := time.Now().Add(-time.Second)

	startedSession(t, a, app, g)

	l, err := a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if l.NextWebhook.IsZero() || l.NextWebhook.Before(before) || l.NextWebhook.After(time.Now().Add(time.Second)) {
		t.Errorf("a delivery owed now reads due at %v", l.NextWebhook)
	}
}
