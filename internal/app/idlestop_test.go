package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/idlestop"
)

type fakeIdleLedger struct {
	l   alloc.IdleLedger
	err error
}

func (f *fakeIdleLedger) IdleLedger(context.Context) (alloc.IdleLedger, error) { return f.l, f.err }

type fakeActivity struct {
	n    int
	last time.Time
}

func (f fakeActivity) Activity() (int, time.Time) { return f.n, f.last }

var idleNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// idleJudgeOver is a judge over ledger and an edge that served last a window ago, started a
// window ago, logging to log.
func idleJudgeOver(ledger *fakeIdleLedger, log *bytes.Buffer) *idleJudge {
	edge := &edgeActivityRef{}
	edge.store(fakeActivity{last: idleNow.Add(-15 * time.Minute)})

	return &idleJudge{ledger: ledger, edge: edge, after: 15 * time.Minute, now: func() time.Time { return idleNow },
		started: idleNow.Add(-15 * time.Minute), log: slog.New(slog.NewTextHandler(log, nil))}
}

func quietLedger(claim string, current bool) *fakeIdleLedger {
	return &fakeIdleLedger{l: alloc.IdleLedger{Nodes: []alloc.IdleNode{{Name: "host", Live: true, Claim: claim,
		Current: current}}}}
}

// A NODE'S CLAIM IS NONE ONLY AS ITS PRESENT REGISTRATION REPORTED IT (#2256): reported none
// under it, the host may stop; reported under an earlier one, never reported, held, or not a
// claim at all, it stays up for its node.
func TestANodesClaimIsNoneOnlyAsItsRegistrationReportedIt(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	if v := idleJudgeOver(quietLedger(`{"state":"none"}`, true), &log).judge(t.Context()); !v.Stop {
		t.Fatalf("a quiet deployment whose node reported no claim: %+v, want a stop", v)
	}

	for name, ledger := range map[string]*fakeIdleLedger{
		"an earlier registration's": quietLedger(`{"state":"none"}`, false),
		"never reported":            quietLedger("", true),
		"held":                      quietLedger(`{"state":"held","kind":"converge-guard"}`, true),
		"not a claim":               quietLedger(`{"state":`, true),
	} {
		v := idleJudgeOver(ledger, &log).judge(t.Context())
		if v.Stop || len(v.Reasons) != 1 || v.Reasons[0] != idlestop.ReasonNode {
			t.Errorf("a claim %s: %+v, want the host up for its node alone", name, v)
		}
	}
}

// WHAT COULD NOT BE READ KEEPS THE HOST UP: a ledger that failed, or an edge not yet served.
func TestWhatCouldNotBeReadKeepsTheHostUp(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	failed := idleJudgeOver(&fakeIdleLedger{err: errors.New("the disk is gone")}, &log)
	if v := failed.judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonUnread {
		t.Errorf("a ledger that failed: %+v, want the host up, unread", v)
	}

	unserved := idleJudgeOver(quietLedger(`{"state":"none"}`, true), &log)
	unserved.edge = &edgeActivityRef{}

	if v := unserved.judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonUnread {
		t.Errorf("an edge not served: %+v, want the host up, unread", v)
	}
}

// THE LEDGER'S FACTS REACH THE JUDGE WHOLE: a session read there keeps the host up, and the
// due work read there is its wake.
func TestTheLedgersFactsReachTheJudgeWhole(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	busy := quietLedger(`{"state":"none"}`, true)
	busy.l.OpenSessions = 1

	if v := idleJudgeOver(busy, &log).judge(t.Context()); v.Stop || v.Reasons[0] != idlestop.ReasonSession {
		t.Errorf("a session in the ledger: %+v, want the host up for it", v)
	}

	due := quietLedger(`{"state":"none"}`, true)
	due.l.NextWebhook = idleNow.Add(2 * time.Hour)

	if v := idleJudgeOver(due, &log).judge(t.Context()); !v.Stop || !v.Wake.Equal(due.l.NextWebhook) {
		t.Errorf("a webhook owed in two hours: %+v, want a stop woken then", v)
	}
}

// THE VERDICT IS SAID WHEN IT CHANGES, and not again while it stands.
func TestTheVerdictIsSaidWhenItChanges(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	ledger := quietLedger(`{"state":"none"}`, true)
	j := idleJudgeOver(ledger, &log)

	j.judge(t.Context())
	j.judge(t.Context())

	ledger.l.OpenSessions = 1
	j.judge(t.Context())
	j.judge(t.Context())

	if got := strings.Count(log.String(), "may stop"); got != 1 {
		t.Errorf("an idle verdict was said %d times, want once:\n%s", got, log.String())
	}

	if got := strings.Count(log.String(), "stays up"); got != 1 || !strings.Contains(log.String(), "session") {
		t.Errorf("a busy verdict was said %d times, want once naming its session:\n%s", got, log.String())
	}
}
