package alloc

import (
	"database/sql"
	"errors"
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

	if quiet.OpenSessions != 0 || quiet.OpenComputes != 0 || quiet.OpenLeases != 0 || quiet.Unsettled != 0 ||
		quiet.RolloutOpen || quiet.BarrierOpen || len(quiet.Cordons) != 0 || !quiet.AdmissionOpen ||
		!quiet.NextKeepAlive.IsZero() || !quiet.NextWebhook.IsZero() || !quiet.NextAlert.IsZero() {
		t.Fatalf("a quiet deployment reads %+v", quiet)
	}

	if len(quiet.Nodes) != 1 || quiet.Nodes[0].Name != wsHost || !quiet.Nodes[0].Live || quiet.Nodes[0].Current ||
		quiet.Nodes[0].Epoch != f.epoch || quiet.Nodes[0].Provider != string(config.ProviderFirecracker) ||
		quiet.Nodes[0].Inventory {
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

	if building.Unsettled != 1 || building.OpenComputes != 1 || building.RolloutOpen || len(building.Nodes) != 1 {
		t.Fatalf("a golden building reads %+v, want one build, one compute, no rollout, one node", building)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO rollouts (id, generation, channel, target_version,
			target_digest, policy, controller_phase, prior_version, state, created_by, created_at, finished_at,
			terminal_reason) VALUES ('r1', 1, 'stable', 'v1.0.0', $1, '', '', '', 'open', 'test', '', '', '')`,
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

	// A CORDON KEPT ON A DECOMMISSIONED HOST IS STILL AN OPERATOR'S.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE nodes SET cordoned_at = '2026-12-19T00:00:00Z'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if l, err := a.IdleLedger(t.Context()); err != nil || len(l.Cordons) != 1 {
		t.Errorf("a decommissioned host's kept cordon reads %+v, %v; want one cordon", l, err)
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

	// TWO OWED AT DISTINCT RETRY TIMES, NEITHER ITS CREATION: the earliest retry is due, and once
	// it settles the next is.
	sooner, later := time.Now().Add(time.Hour), time.Now().Add(3*time.Hour)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE application_webhook_deliveries SET next_at = $1`,
			ts(later)); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `INSERT INTO application_webhook_deliveries (event_id, application_id,
			event_type, state, attempts, next_at, last_error, created_at, settled_at)
			SELECT event_id || '-2', application_id, event_type, 'pending', 0, $1, '', created_at, ''
			  FROM application_webhook_deliveries`, ts(sooner))

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if l, err := a.IdleLedger(t.Context()); err != nil || !l.NextWebhook.Equal(sooner) {
		t.Errorf("two owed, at %v and %v: the next reads %v, %v; want the sooner", sooner, later, l.NextWebhook, err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE application_webhook_deliveries SET state = 'delivered'
			 WHERE next_at = $1`, ts(sooner))

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if l, err := a.IdleLedger(t.Context()); err != nil || !l.NextWebhook.Equal(later) {
		t.Errorf("with the sooner settled the next reads %v, %v; want %v", l.NextWebhook, err, later)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE application_webhook_deliveries SET state = 'delivered'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if l, err := a.IdleLedger(t.Context()); err != nil || !l.NextWebhook.IsZero() {
		t.Errorf("with every delivery settled the next webhook reads %v, %v; want none", l.NextWebhook, err)
	}
}

// WHAT AN EXCLUDED ROW HOLDS IS NOT DUE, AND AN OPERATOR AT WORK IS READ (#2256): a paused
// keep-alive, earlier than any other, is not the earliest due; a runner lease is counted; a
// re-registration leaves the claim its node reported earlier not current; and a compute barrier
// an operator's drain asked, or a cordon, is read.
func TestTheIdleStopReadsPausedLeasesRegistrationsAndOperators(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)

	soon, later := f.clock.Now().Add(time.Hour), f.clock.Now().Add(5*time.Hour)

	for i, at := range []time.Time{soon, later} {
		c := f.readyContext(t, []string{"user-1", "user-2"}[i])

		if _, err := f.a.SetKeepAlive(t.Context(), KeepAliveSet{ApplicationID: f.app.ID, ContextID: c.ID,
			Every: 6 * time.Hour, NextAt: at, By: "application",
			Probe: browser.KeepAliveProbe{URL: "https://example.com/account", SignedIn: "#a", SignedOut: "form"}}); err != nil {
			t.Fatalf("SetKeepAlive: %v", err)
		}
	}

	if err := f.a.RecordUpgradeClaim(t.Context(), wsHost, f.epoch, `{"state":"none"}`); err != nil {
		t.Fatalf("RecordUpgradeClaim: %v", err)
	}

	if _, err := f.a.Escrow(t.Context(), "small", 1); err != nil {
		t.Fatalf("Escrow: %v", err)
	}

	// THE EARLIER KEEP-ALIVE PAUSED, THE NODE REGISTERED AGAIN.
	if err := f.a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE browser_keepalive_schedules SET paused_reason = 'signed_out'
			 WHERE next_at = $1`, ts(soon)); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE nodes SET epoch = epoch + 1 WHERE name = $1`, wsHost)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	l, err := f.a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if !l.NextKeepAlive.Equal(later) {
		t.Errorf("with the earlier keep-alive paused the next reads %v, want the later %v", l.NextKeepAlive, later)
	}

	if l.OpenLeases != 1 || l.OpenComputes != 0 {
		t.Errorf("one runner lease reads %d leases and %d computes, want 1 and 0", l.OpenLeases, l.OpenComputes)
	}

	if len(l.Nodes) != 1 || l.Nodes[0].Current || l.Nodes[0].Epoch != f.epoch+1 {
		t.Errorf("after a re-registration the node reads %+v, want its earlier claim not current", l.Nodes)
	}

	// AN OPERATOR'S BARRIER AND CORDON.
	if err := f.a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO compute_barrier (id, barrier_id, admission_generation,
			requested_at, requested_by) VALUES (1, 'b1', 0, '', 'operator')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := f.a.CordonNode(t.Context(), wsHost, "operator"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}

	if l, err := f.a.IdleLedger(t.Context()); err != nil || !l.BarrierOpen || len(l.Cordons) != 1 {
		t.Errorf("a barrier and a cordon read %+v, %v; want both", l, err)
	}
}

// A DUE TIME WRITTEN EMPTY IS UNREADABLE, never none: it sorts first, and would hide every real
// one behind it.
func TestADueTimeWrittenEmptyIsUnreadable(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	c := f.readyContext(t, "user-1")
	f.set(t, c)

	if err := f.a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE browser_keepalive_schedules SET next_at = ''`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.a.IdleLedger(t.Context()); !errors.Is(err, ErrIdleUnreadable) {
		t.Errorf("a keep-alive due at an empty time: %v, want %v", err, ErrIdleUnreadable)
	}

	if err := f.a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE browser_keepalive_schedules SET next_at = $1`,
			ts(time.Time{}))

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.a.IdleLedger(t.Context()); !errors.Is(err, ErrIdleUnreadable) {
		t.Errorf("a keep-alive due at the zero time: %v, want %v", err, ErrIdleUnreadable)
	}
}

// A NODE'S INVENTORY, AN OWED ALERT AND A SEALED ADMISSION ARE READ (#2256): an inventory
// reported under the node's present registration is its own, its running count kept; one of an
// earlier registration is not; an alert notice owed later is the earliest owed; and a sealed
// admission is not open.
func TestTheIdleStopReadsInventoryAlertsAndAdmission(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixture(t)
	owed, reported := f.clock.Now().Add(2*time.Hour), f.clock.Now().Add(-time.Minute)

	if err := f.a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO node_inventory (node, node_epoch, received_at, running)
			VALUES ($1, $2, $3, 2)`, wsHost, f.epoch, ts(reported)); err != nil {
			return err
		}

		// A SETTLED NOTICE EARLIEST OF ALL, which is owed nothing.
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO alert_outbox (id, rule_name, destination, lease_id,
			alert_condition, payload, state, next_at, created_at) VALUES ('n0', 'r', 'd', 'l', 'failed', '{}',
			'delivered', $1, '')`, ts(owed.Add(-time.Hour))); err != nil {
			return err
		}

		// TWO OWED, THE EARLIER WRITTEN SECOND: the earliest is the minimum, not the newest row.
		for i, at := range []time.Time{owed.Add(time.Hour), owed} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO alert_outbox (id, rule_name, destination, lease_id,
				alert_condition, payload, state, next_at, created_at) VALUES ($1, 'r', 'd', 'l', 'failed', '{}',
				'pending', $2, '')`, []string{"n1", "n2"}[i], ts(at)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	l, err := f.a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if len(l.Nodes) != 1 || !l.Nodes[0].Inventory || l.Nodes[0].Running != 2 || !l.Nodes[0].InventoryAt.Equal(reported) {
		t.Errorf("a node reporting two instances reads %+v, want its inventory, two running, at %v", l.Nodes, reported)
	}

	if !l.NextAlert.Equal(owed) {
		t.Errorf("an alert owed at %v reads %v", owed, l.NextAlert)
	}

	if err := f.a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE nodes SET epoch = epoch + 1 WHERE name = $1`, wsHost); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE admission SET mode = 'sealed' WHERE id = 1`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	l, err = f.a.IdleLedger(t.Context())
	if err != nil {
		t.Fatalf("IdleLedger: %v", err)
	}

	if len(l.Nodes) != 1 || l.Nodes[0].Inventory || l.AdmissionOpen {
		t.Errorf("after a re-registration and a seal: %+v, admission open %t; want no inventory of the "+
			"present registration and admission not open", l.Nodes, l.AdmissionOpen)
	}
}
