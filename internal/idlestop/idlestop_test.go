package idlestop

import (
	"slices"
	"testing"
	"time"
)

const after = 15 * time.Minute

var now = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// idle is a deployment every condition proves idle: started and last asked a window ago,
// nothing under way, one live node with no claim, nothing due.
func idle() Facts {
	return Facts{
		Now: now, StartedAt: now.Add(-after), Ledger: true, Edge: true, LastRequest: now.Add(-after),
		Node: true, Nodes: 1, LiveNode: true, NodeClaimNone: true, NodeInventoryAt: now.Add(-InventoryWithin),
	}
}

// AN IDLE DEPLOYMENT MAY STOP, and with nothing due it is woken MaxSleep on, for what the
// plane does on its own clock.
func TestAnIdleDeploymentMayStop(t *testing.T) {
	t.Parallel()

	if v := Judge(idle(), after); !v.Stop || len(v.Reasons) != 0 || !v.Wake.Equal(now.Add(MaxSleep)) {
		t.Fatalf("an idle deployment: %+v, want a stop woken %s on", v, MaxSleep)
	}

	f := idle()
	f.LastRequest = time.Time{}

	if v := Judge(f, after); !v.Stop {
		t.Errorf("an idle deployment asked nothing since its start: %+v, want a stop", v)
	}
}

// EACH CONDITION ALONE KEEPS THE HOST UP, and says which: the judge stops only on a proof of
// every one.
func TestEachConditionAloneKeepsTheHostUp(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*Facts)
		want   Reason
	}{
		"a start within the window":    {func(f *Facts) { f.StartedAt = now.Add(-after + time.Second) }, ReasonStarted},
		"no start known":               {func(f *Facts) { f.StartedAt = time.Time{} }, ReasonStarted},
		"a request in flight":          {func(f *Facts) { f.InFlight = 1 }, ReasonRequest},
		"a request within the window":  {func(f *Facts) { f.LastRequest = now.Add(-after + time.Second) }, ReasonRequest},
		"an edge unread":               {func(f *Facts) { f.Edge = false }, ReasonUnread},
		"a ledger unread":              {func(f *Facts) { f.Ledger = false }, ReasonUnread},
		"a node unread":                {func(f *Facts) { f.Node = false }, ReasonUnread},
		"a session":                    {func(f *Facts) { f.OpenSessions = 1 }, ReasonSession},
		"a compute":                    {func(f *Facts) { f.OpenComputes = 1 }, ReasonCompute},
		"a golden unsettled":           {func(f *Facts) { f.Unsettled = 1 }, ReasonGolden},
		"a lease":                      {func(f *Facts) { f.OpenLeases = 1 }, ReasonLease},
		"an operator":                  {func(f *Facts) { f.Operator = true }, ReasonOperator},
		"a rollout":                    {func(f *Facts) { f.RolloutOpen = true }, ReasonRollout},
		"no node":                      {func(f *Facts) { f.Nodes = 0 }, ReasonNode},
		"two nodes":                    {func(f *Facts) { f.Nodes = 2 }, ReasonNode},
		"a node out of contact":        {func(f *Facts) { f.LiveNode = false }, ReasonNode},
		"a node's claim not none":      {func(f *Facts) { f.NodeClaimNone = false }, ReasonNode},
		"no inventory reported":        {func(f *Facts) { f.NodeInventoryAt = time.Time{} }, ReasonNode},
		"an inventory gone stale":      {func(f *Facts) { f.NodeInventoryAt = now.Add(-InventoryWithin - time.Second) }, ReasonNode},
		"an inventory from the future": {func(f *Facts) { f.NodeInventoryAt = now.Add(time.Second) }, ReasonNode},
		"a keep-alive due soon":        {func(f *Facts) { f.NextKeepAlive = now.Add(MinWakeLead - time.Second) }, ReasonDueSoon},
		"a webhook due soon":           {func(f *Facts) { f.NextWebhook = now.Add(MinWakeLead - time.Second) }, ReasonDueSoon},
		"an alert due soon":            {func(f *Facts) { f.NextAlert = now.Add(MinWakeLead + StartupLead - time.Second) }, ReasonDueSoon},
		"a keep-alive due in its lead": {func(f *Facts) { f.NextKeepAlive = now.Add(MinWakeLead + time.Minute) }, ReasonDueSoon},
		"a keep-alive past due":        {func(f *Facts) { f.NextKeepAlive = now.Add(-time.Hour) }, ReasonDueSoon},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := idle()
			tc.change(&f)

			v := Judge(f, after)
			if v.Stop || !slices.Equal(v.Reasons, []Reason{tc.want}) {
				t.Errorf("%s: %+v, want the host up for %s alone", name, v, tc.want)
			}
		})
	}
}

// NO WINDOW IS NO PROOF: an idle window of zero judges nothing idle.
func TestNoWindowIsNoProof(t *testing.T) {
	t.Parallel()

	if v := Judge(idle(), 0); v.Stop || !slices.Contains(v.Reasons, ReasonUnread) {
		t.Errorf("a zero window: %+v, want the host up, unread", v)
	}

	f := idle()
	f.Now = time.Time{}

	if v := Judge(f, after); v.Stop || !slices.Contains(v.Reasons, ReasonUnread) {
		t.Errorf("no clock: %+v, want the host up, unread", v)
	}
}

// THE WAKE IS STARTUPLEAD BEFORE THE EARLIEST DUE WORK, a keep-alive's, a webhook's or an
// alert's, so its node is up when it comes due, and never later than MaxSleep on.
func TestTheWakeIsTheEarliestDueWork(t *testing.T) {
	t.Parallel()

	keepAlive, near, far := now.Add(3*time.Hour), now.Add(MinWakeLead+StartupLead), now.Add(MaxSleep+time.Hour)

	for _, tc := range []struct {
		k, w, a, due, wake time.Time
	}{
		{keepAlive, near, time.Time{}, near, near.Add(-StartupLead)},
		{near, keepAlive, time.Time{}, near, near.Add(-StartupLead)},
		{keepAlive, time.Time{}, near, near, near.Add(-StartupLead)},
		{keepAlive, time.Time{}, time.Time{}, keepAlive, keepAlive.Add(-StartupLead)},
		{time.Time{}, time.Time{}, keepAlive, keepAlive, keepAlive.Add(-StartupLead)},
		{far, time.Time{}, time.Time{}, far, now.Add(MaxSleep)},
		{time.Time{}, far, time.Time{}, far, now.Add(MaxSleep)},
	} {
		f := idle()
		f.NextKeepAlive, f.NextWebhook, f.NextAlert = tc.k, tc.w, tc.a

		v := Judge(f, after)
		if !v.Stop || !v.Due.Equal(tc.due) || !v.Wake.Equal(tc.wake) {
			t.Errorf("keep-alive %v, webhook %v, alert %v: %+v, want a stop due %v woken at %v", tc.k, tc.w, tc.a,
				v, tc.due, tc.wake)
		}
	}
}

// EVERY REASON IS SAID ONCE, SORTED, whatever many conditions fail.
func TestEveryReasonIsSaidOnceSorted(t *testing.T) {
	t.Parallel()

	f := idle()
	f.Edge, f.Ledger, f.Node, f.OpenSessions = false, false, false, 1

	v := Judge(f, after)
	if v.Stop || !slices.Equal(v.Reasons, []Reason{ReasonUnread}) {
		t.Errorf("three facts unread: %+v, want unread once (a session in an unread ledger is not read)", v)
	}

	f = idle()
	f.OpenSessions, f.InFlight, f.RolloutOpen = 1, 1, true

	v = Judge(f, after)
	if want := []Reason{ReasonRequest, ReasonRollout, ReasonSession}; !slices.Equal(v.Reasons, want) {
		t.Errorf("a session, a request and a rollout: %v, want %v", v.Reasons, want)
	}
}

// A CONTROLLER RUNS MINAWAKE BEFORE ITS HOST MAY STOP, however short its window: its reconciler's
// second sweep, the one that reclaims, comes ten minutes after its first.
func TestAControllerRunsMinAwakeBeforeItsHostMayStop(t *testing.T) {
	t.Parallel()

	f := idle()
	f.StartedAt = now.Add(-MinAwake + time.Second)

	if v := Judge(f, 5*time.Minute); v.Stop || !slices.Equal(v.Reasons, []Reason{ReasonStarted}) {
		t.Errorf("a 5m window, started under MinAwake ago: %+v, want the host up, started recently", v)
	}

	f.StartedAt = now.Add(-MinAwake)

	if v := Judge(f, 5*time.Minute); !v.Stop {
		t.Errorf("a 5m window, started MinAwake ago: %+v, want a stop", v)
	}
}

// THE WINDOW IS THE CONFIGURED ONE where it is longer than MinAwake: an hour's window keeps a host
// up for a start or a request within its hour, and lets it stop past it.
func TestTheWindowIsTheConfiguredOne(t *testing.T) {
	t.Parallel()

	f := idle()
	f.StartedAt, f.LastRequest = now.Add(-2*time.Hour), now.Add(-2*time.Hour)

	if v := Judge(f, time.Hour); !v.Stop {
		t.Fatalf("an hour's window, everything two hours ago: %+v, want a stop", v)
	}

	started := f
	started.StartedAt = now.Add(-30 * time.Minute)

	if v := Judge(started, time.Hour); v.Stop || !slices.Equal(v.Reasons, []Reason{ReasonStarted}) {
		t.Errorf("an hour's window, started half an hour ago: %+v, want the host up, started recently", v)
	}

	asked := f
	asked.LastRequest = now.Add(-30 * time.Minute)

	if v := Judge(asked, time.Hour); v.Stop || !slices.Equal(v.Reasons, []Reason{ReasonRequest}) {
		t.Errorf("an hour's window, asked half an hour ago: %+v, want the host up for the request", v)
	}
}
