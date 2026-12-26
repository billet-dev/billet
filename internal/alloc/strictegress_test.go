package alloc

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/workspace"
)

// newStrictContext is a strict context of f's application.
func (f keepAliveFixture) newStrictContext(t *testing.T, external string) browser.Context {
	t.Helper()

	c, err := f.a.CreateBrowserContext(t.Context(), BrowserContextRequest{ApplicationID: f.app.ID,
		ExternalID: external, Chosen: chosenIdentity, Strict: true})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	return c
}

// probeOf is session's probe.
func probeOf(t *testing.T, a *Allocator, session string) string {
	t.Helper()

	probe, err := a.SessionEgressProbe(t.Context(), session)
	if err != nil {
		t.Fatalf("SessionEgressProbe: %v", err)
	}

	return probe
}

// egressChanges are the audit's records of context id's strictness or pin changing, oldest first.
func egressChanges(t *testing.T, a *Allocator, app, id string) []AuditRecord {
	t.Helper()

	var out []AuditRecord

	records := recordsOf(auditOf(t, a, app), application.EventContextEgressChanged)
	for i := range records {
		if records[i].Subject == application.Subject(application.SubjectContext, id) {
			out = append(out, records[i])
		}
	}

	return out
}

// A STRICT CONTEXT'S FIRST MEASURED SESSION PINS IT, AND EVERY LATER ONE IS HELD TO THE PIN (#1565):
// two sessions placed before either was measured, the first recorded pins its address, audited as the
// controller's; the second, seen elsewhere, is recorded and answered a mismatch, the pin kept; one at
// the pin matches; a probe presented again answers what its session's address says of the pin; and a
// session of a context that is not strict is held to nothing.
func TestAStrictContextsFirstMeasuredSessionPinsIt(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	pin, other := netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("9.9.9.9")
	c := f.newStrictContext(t, "strict")

	first, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	second, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	// A THIRD, placed before any was measured: a mismatch moves its host's measured address away from
	// the pin, so one placed after it would be refused for want of a host there.
	third, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if !first.Strict || !sessionOf(t, f.a, second.ID).Strict || !third.Strict {
		t.Fatalf("a strict context's sessions were recorded strict %t, %t, %t", first.Strict,
			sessionOf(t, f.a, second.ID).Strict, third.Strict)
	}

	firstProbe, secondProbe := probeOf(t, f.a, first.ID), probeOf(t, f.a, second.ID)

	if err := f.a.RecordSessionEgress(ctx, firstProbe, pin); err != nil {
		t.Fatalf("the first measured session answered %v; want its address to pin its context", err)
	}

	if got := contextOf(t, f.a, c.ID).Context; got.EgressPin != pin.String() || got.EgressPinnedAt.IsZero() {
		t.Fatalf("the context is pinned to %q at %v; want %s", got.EgressPin, got.EgressPinnedAt, pin)
	}

	if changes := egressChanges(t, f.a, f.app.ID, c.ID); len(changes) != 1 ||
		changes[0].Actor != application.ActorController ||
		changes[0].Detail != "strict true pin none -> strict true pin 8.8.8.8" {
		t.Fatalf("the first pin was audited %+v; want once, the controller's, naming none and its pin", changes)
	}

	// THE SECOND, SEEN ELSEWHERE: its address recorded, the pin kept.
	if err := f.a.RecordSessionEgress(ctx, secondProbe, other); !errors.Is(err, ErrEgressMismatch) {
		t.Fatalf("a session seen away from its pin answered %v; want ErrEgressMismatch", err)
	}

	if e, err := f.a.BrowserSessionEgress(ctx, second.ID); err != nil || e.Address != other {
		t.Errorf("the mismatched session's address reads %v, %v; want %s recorded", e.Address, err, other)
	}

	if got := contextOf(t, f.a, c.ID).Context.EgressPin; got != pin.String() {
		t.Errorf("a mismatched session moved the pin to %q", got)
	}

	if changes := egressChanges(t, f.a, f.app.ID, c.ID); len(changes) != 1 {
		t.Errorf("a mismatch was audited as a change: %+v", changes)
	}

	// ONE AT THE PIN MATCHES.
	if err := f.a.RecordSessionEgress(ctx, probeOf(t, f.a, third.ID), pin); err != nil {
		t.Errorf("a session seen at its pin answered %v", err)
	}

	// PRESENTED AGAIN, as a start asked again does.
	if err := f.a.RecordSessionEgress(ctx, firstProbe, pin); err != nil {
		t.Errorf("the first session's probe presented again at its pin answered %v", err)
	}

	if err := f.a.RecordSessionEgress(ctx, secondProbe, other); !errors.Is(err, ErrEgressMismatch) {
		t.Errorf("the second session's probe presented again answered %v; want ErrEgressMismatch", err)
	}

	if err := f.a.RecordSessionEgress(ctx, firstProbe, other); !errors.Is(err, ErrEgressMismatch) {
		t.Errorf("the first session's probe presented again from elsewhere answered %v; want ErrEgressMismatch", err)
	}

	// NOT STRICT, HELD TO NOTHING, its probe presented again recording nothing as before.
	loose := newContext(t, f.a, f.app, "loose")

	s, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, loose.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	looseProbe := probeOf(t, f.a, s.ID)

	if err := f.a.RecordSessionEgress(ctx, looseProbe, other); err != nil || s.Strict {
		t.Errorf("a session of a context that is not strict answered %v (strict %t)", err, s.Strict)
	}

	if err := f.a.RecordSessionEgress(ctx, looseProbe, other); !errors.Is(err, ErrEgressProbeUnknown) {
		t.Errorf("a loose probe presented again answered %v; want ErrEgressProbeUnknown", err)
	}

	if got := contextOf(t, f.a, loose.ID).Context; got.Strict || got.EgressPin != "" {
		t.Errorf("a context that is not strict reads strict %t, pinned %q", got.Strict, got.EgressPin)
	}
}

// TWO FIRST SESSIONS MEASURED AT ONCE, FROM TWO ADDRESSES, PIN ONE AND REFUSE THE OTHER (#1565): the
// pin is written where it is still empty, in the transaction that records the address.
func TestTwoFirstSessionsAtTwoAddressesPinOne(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	c := f.newStrictContext(t, "race")

	addrs := []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("9.9.9.9")}
	probes := make([]string, len(addrs))

	for i := range addrs {
		s, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
		if err != nil {
			t.Fatalf("CreateBrowserSession: %v", err)
		}

		probes[i] = probeOf(t, f.a, s.ID)
	}

	errs := make([]error, len(addrs))

	var (
		start = make(chan struct{})
		wg    sync.WaitGroup
	)

	for i := range addrs {
		wg.Go(func() {
			<-start

			errs[i] = f.a.RecordSessionEgress(ctx, probes[i], addrs[i])
		})
	}

	close(start)
	wg.Wait()

	pin := contextOf(t, f.a, c.ID).Context.EgressPin

	var pinned, refused int

	for i, err := range errs {
		switch {
		case err == nil && addrs[i].String() == pin:
			pinned++
		case errors.Is(err, ErrEgressMismatch) && addrs[i].String() != pin:
			refused++
		default:
			t.Errorf("the session at %s answered %v with the pin %q", addrs[i], err, pin)
		}
	}

	if pinned != 1 || refused != 1 {
		t.Errorf("%d pinned and %d refused; want one of each", pinned, refused)
	}

	if changes := egressChanges(t, f.a, f.app.ID, c.ID); len(changes) != 1 {
		t.Errorf("the pin was audited %d times; want once", len(changes))
	}
}

// A STRICT CONTEXT'S SESSION IS PLACED ONLY ON A HOST LAST MEASURED AT ITS PIN (#1565), at the wire
// that refuses its start on its probe: with none known there it is refused at its creation, naming its
// pin and how to clear it, recording nothing; with one too old it is placed nowhere; and once its
// application clears the pin it is placed anywhere.
func TestAStrictContextsSessionIsPlacedOnlyAtItsPin(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	pin := netip.MustParseAddr("8.8.8.8")

	registerBrowserHost(t, f.a, "small", StrictEgressWireVersion, 4, true)
	registerBrowserHost(t, f.a, "old", StrictEgressWireVersion-1, 8, true)

	if err := f.a.MarkGoldenShared(ctx, f.g.ID); err != nil {
		t.Fatal(err)
	}

	c := f.newStrictContext(t, "pinned")

	s, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := f.a.RecordSessionEgress(ctx, probeOf(t, f.a, s.ID), pin); err != nil {
		t.Fatalf("RecordSessionEgress: %v", err)
	}

	endedSession(t, f.a, s)

	// NEVER THE HOST THE PLACER'S OWN RULE WOULD CHOOSE, small, but the one at its pin.
	atEgress(t, f.a, map[string]string{wsHost: pin.String(), "small": "9.9.9.9", "old": "9.9.9.9"})

	at, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil || cmp.Node != wsHost {
		t.Fatalf("the strict session was placed on %q, %v; want %s, at its pin", cmp.Node, err, wsHost)
	}

	endedSession(t, f.a, at)

	atEgress(t, f.a, map[string]string{wsHost: "9.9.9.9", "small": pin.String(), "old": "9.9.9.9"})

	small, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil || cmp.Node != "small" {
		t.Fatalf("the strict session was placed on %q, %v; want small, at its pin", cmp.Node, err)
	}

	endedSession(t, f.a, small)

	// ONLY A HOST TOO OLD AT IT: placed nowhere.
	atEgress(t, f.a, map[string]string{wsHost: "9.9.9.9", "small": "9.9.9.9", "old": pin.String()})

	if _, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID,
		false)); !errors.Is(err, ErrNoCapacity) {
		t.Errorf("with only a host too old at its pin the session answered %v on %q; want ErrNoCapacity", err,
			cmp.Node)
	}

	// NONE KNOWN AT IT: refused at its creation, naming its pin and its clearing, recording nothing.
	atEgress(t, f.a, map[string]string{wsHost: "9.9.9.9", "small": "9.9.9.9"})

	before := len(contextRunsAll(t, f.a, f.app.ID, c.ID))

	_, _, err = f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))

	unavailable, ok := errors.AsType[*EgressUnavailable](err)
	if !ok || unavailable.Pin != pin.String() || !errors.Is(err, ErrEgressUnavailable) ||
		unavailable.ContextID != c.ID ||
		!strings.Contains(err.Error(), "DELETE /api/v1/browser/contexts/"+c.ID+"/egress") {
		t.Fatalf("with no host at its pin the session answered %v; want EgressUnavailable naming %s and its clearing",
			err, pin)
	}

	if after := len(contextRunsAll(t, f.a, f.app.ID, c.ID)); after != before {
		t.Errorf("a refused strict session recorded a run: %d runs, then %d", before, after)
	}

	// ITS PIN CLEARED BY ITS APPLICATION: placed anywhere, and its next measured session pins it anew.
	if _, err := f.a.ClearContextEgressPin(ctx, f.app.ID, c.ID, "application"); err != nil {
		t.Fatalf("ClearContextEgressPin: %v", err)
	}

	if _, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false)); err != nil {
		t.Errorf("with its pin cleared the session answered %v", err)
	}
}

// contextRunsAll is every one of context id's runs.
func contextRunsAll(t *testing.T, a *Allocator, app, id string) []browser.ContextRun {
	t.Helper()

	runs, _ := contextRunsOf(t, a, app, id, MaxContextRuns)

	return runs
}

// AN APPLICATION MAKES ITS CONTEXT STRICT AND CLEARS ITS PIN, EACH AUDITED WITH THE OLD PIN AND THE NEW
// (#1565): made strict, it is pinned to its last address where that was measured; asked again, nothing
// changes and nothing is recorded; cleared, it waits for its next measured session; made loose, it has
// no pin; another application's context is one that does not exist; and one whose last address was
// never measured waits for its next session.
func TestAnApplicationMakesItsContextStrictAndClearsItsPin(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	last := netip.MustParseAddr("8.8.8.8")

	c := newContext(t, f.a, f.app, "made-strict")
	f.measuredVersion(t, c.ID, last)

	v, err := f.a.SetContextStrict(ctx, f.app.ID, c.ID, true, "application")
	if err != nil || !v.Context.Strict || v.Context.EgressPin != last.String() {
		t.Fatalf("SetContextStrict answered %+v, %v; want strict, pinned to its last address", v.Context, err)
	}

	if got := contextOf(t, f.a, c.ID).Context; !got.Strict || got.EgressPin != last.String() {
		t.Fatalf("the ledger reads strict %t, pinned %q", got.Strict, got.EgressPin)
	}

	if _, err := f.a.SetContextStrict(ctx, f.app.ID, c.ID, true, "application"); err != nil {
		t.Fatalf("SetContextStrict again: %v", err)
	}

	// EACH CHANGE A MOMENT APART, so the audit's order of time is the order they were made in.
	f.clock.advance(time.Second)

	if _, err := f.a.ClearContextEgressPin(ctx, f.app.ID, c.ID, "application"); err != nil {
		t.Fatalf("ClearContextEgressPin: %v", err)
	}

	if got := contextOf(t, f.a, c.ID).Context; !got.Strict || got.EgressPin != "" || !got.EgressPinnedAt.IsZero() {
		t.Errorf("cleared, the context reads strict %t, pinned %q at %v", got.Strict, got.EgressPin,
			got.EgressPinnedAt)
	}

	f.clock.advance(time.Second)

	if _, err := f.a.SetContextStrict(ctx, f.app.ID, c.ID, false, "application"); err != nil {
		t.Fatalf("SetContextStrict(false): %v", err)
	}

	var details []string
	changes := egressChanges(t, f.a, f.app.ID, c.ID)
	for i := range changes {
		details = append(details, changes[i].Detail)
	}

	want := []string{"strict false pin none -> strict true pin 8.8.8.8",
		"strict true pin 8.8.8.8 -> strict true pin none", "strict true pin none -> strict false pin none"}
	if strings.Join(details, "|") != strings.Join(want, "|") {
		t.Errorf("the audit says %q; want %q, nothing for the change asked again", details, want)
	}

	// ANOTHER APPLICATION'S IS NONE.
	other, err := f.a.CreateApplication(ctx, NewApplication{Name: "another",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	if _, err := f.a.SetContextStrict(ctx, other.ID, c.ID, true, "application"); !errors.Is(err,
		ErrBrowserContextNotFound) {
		t.Errorf("another application's SetContextStrict answered %v", err)
	}

	if _, err := f.a.ClearContextEgressPin(ctx, other.ID, c.ID, "application"); !errors.Is(err,
		ErrBrowserContextNotFound) {
		t.Errorf("another application's ClearContextEgressPin answered %v", err)
	}

	// SAVED UNMEASURED: strict, and pinned by nothing yet.
	unmeasured := f.readyContext(t, "unmeasured")

	if v, err := f.a.SetContextStrict(ctx, f.app.ID, unmeasured.ID, true, "application"); err != nil ||
		v.Context.EgressPin != "" {
		t.Errorf("a context saved unmeasured made strict answered pin %q, %v; want none", v.Context.EgressPin, err)
	}

	strict, err := f.a.StrictContexts(ctx, f.app.ID)
	if err != nil || len(strict) != 1 || strict[0].ID != unmeasured.ID || strict[0].Pin != "" {
		t.Errorf("StrictContexts answered %+v, %v; want the unmeasured one alone", strict, err)
	}
}

// A STRICT SESSION REFUSED FOR ITS EGRESS ENDS FAILED, SAYING WHY IN BILLET'S CLOSED WORDS (#1565):
// a mismatch and an unmeasured address each by its reason; any other refusal by none of them.
func TestAStrictSessionRefusedForItsEgressSaysWhy(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	c := f.newStrictContext(t, "refused")

	for detail, want := range map[string]browser.ReleaseReason{
		workspace.EgressMismatchDetail:                        browser.ReleaseEgressMismatch,
		workspace.EgressUnmeasuredDetail:                      browser.ReleaseEgressUnmeasured,
		"the node proved nothing started: its restore failed": "",
	} {
		s, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
		if err != nil {
			t.Fatalf("CreateBrowserSession: %v", err)
		}

		if err := f.a.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, detail, false); err != nil {
			t.Fatalf("MarkComputeRefused: %v", err)
		}

		got := sessionOf(t, f.a, s.ID)
		if got.State != browser.StateFailed || got.Reason != want {
			t.Errorf("refused %q, the session ended %s for %q; want failed for %q", detail, got.State, got.Reason,
				want)
		}

		// NO RELEASE WAS ASKED, so its detail says what refused it, its context unpinned or not.
		if !strings.Contains(got.Detail, detail) {
			t.Errorf("refused %q, the session says %q", detail, got.Detail)
		}
	}

	if !browser.ReleaseEgressMismatch.Valid() || !browser.ReleaseEgressUnmeasured.Valid() {
		t.Error("the egress refusals are not among the closed reasons")
	}
}

// A STRICT SESSION'S PROBE PRESENTED AGAIN IS JUDGED AS ITS FIRST PRESENTATION WAS (#1565): once its
// application clears the pin, its recorded address pins the context anew, audited as the controller's,
// and matches; once its context is loose it has nothing to match; and a session placed before its
// context was made strict is held to nothing and pins nothing.
func TestAStrictProbePresentedAgainIsJudgedAsItsFirstWas(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	pin, other := netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("9.9.9.9")
	c := f.newStrictContext(t, "again")

	s, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	probe := probeOf(t, f.a, s.ID)

	if err := f.a.RecordSessionEgress(ctx, probe, pin); err != nil {
		t.Fatalf("RecordSessionEgress: %v", err)
	}

	// CLEARED, PRESENTED AGAIN FROM ELSEWHERE: refused, and pinning nothing.
	f.clock.advance(time.Second)

	if _, err := f.a.ClearContextEgressPin(ctx, f.app.ID, c.ID, "application"); err != nil {
		t.Fatalf("ClearContextEgressPin: %v", err)
	}

	if err := f.a.RecordSessionEgress(ctx, probe, other); !errors.Is(err, ErrEgressMismatch) {
		t.Errorf("a strict probe presented again from elsewhere after its pin was cleared answered %v", err)
	}

	if got := contextOf(t, f.a, c.ID).Context.EgressPin; got != "" {
		t.Errorf("a refused presentation pinned the context to %q", got)
	}

	if changes := egressChanges(t, f.a, f.app.ID, c.ID); len(changes) != 2 {
		t.Errorf("a refused presentation was audited: %d changes, want the first pin and the clearing", len(changes))
	}

	// CLEARED AND PRESENTED AGAIN FROM WHERE IT WAS SEEN: its recorded address pins the context anew, a
	// moment later, so the audit's order of time is the order they were made in.
	f.clock.advance(time.Second)

	if err := f.a.RecordSessionEgress(ctx, probe, pin); err != nil {
		t.Errorf("a strict probe presented again after its pin was cleared answered %v; want it matched", err)
	}

	if got := contextOf(t, f.a, c.ID).Context.EgressPin; got != pin.String() {
		t.Errorf("presented again after its pin was cleared, the context is pinned to %q; want %s", got, pin)
	}

	if changes := egressChanges(t, f.a, f.app.ID, c.ID); len(changes) != 3 ||
		changes[1].Actor != "application" || changes[2].Actor != application.ActorController ||
		changes[2].Detail != "strict true pin none -> strict true pin 8.8.8.8" {
		t.Errorf("the pin again was audited %+v; want the first pin, the clearing and the controller's pin again",
			changes)
	}

	// SEEN ELSEWHERE THE SECOND TIME: a mismatch, whatever was recorded first.
	if err := f.a.RecordSessionEgress(ctx, probe, other); !errors.Is(err, ErrEgressMismatch) {
		t.Errorf("a strict probe presented again from elsewhere answered %v; want ErrEgressMismatch", err)
	}

	// ENDED, ITS PIN CLEARED: presented again from where it was seen, it pins nothing.
	if _, err := f.a.ClearContextEgressPin(ctx, f.app.ID, c.ID, "application"); err != nil {
		t.Fatalf("ClearContextEgressPin: %v", err)
	}

	endedSession(t, f.a, s)

	if err := f.a.RecordSessionEgress(ctx, probe, pin); !errors.Is(err, ErrEgressMismatch) {
		t.Errorf("an ended session's probe presented again answered %v; want ErrEgressMismatch", err)
	}

	if got := contextOf(t, f.a, c.ID).Context.EgressPin; got != "" {
		t.Errorf("an ended session's probe pinned its context to %q", got)
	}

	// LOOSE: nothing to match.
	if _, err := f.a.SetContextStrict(ctx, f.app.ID, c.ID, false, "application"); err != nil {
		t.Fatalf("SetContextStrict(false): %v", err)
	}

	if err := f.a.RecordSessionEgress(ctx, probe, other); err != nil {
		t.Errorf("a strict session's probe presented again once its context is loose answered %v", err)
	}

	// PLACED LOOSE, THEN ITS CONTEXT MADE STRICT: held to nothing, pinning nothing.
	loose := newContext(t, f.a, f.app, "made-strict-later")

	early, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, loose.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if _, err := f.a.SetContextStrict(ctx, f.app.ID, loose.ID, true, "application"); err != nil {
		t.Fatalf("SetContextStrict: %v", err)
	}

	if err := f.a.RecordSessionEgress(ctx, probeOf(t, f.a, early.ID), other); err != nil || early.Strict {
		t.Errorf("a session placed before its context was strict answered %v (strict %t)", err, early.Strict)
	}

	if got := contextOf(t, f.a, loose.ID).Context.EgressPin; got != "" {
		t.Errorf("a session placed loose pinned its context to %q", got)
	}
}

// AN ANONYMOUS PROBE NEVER TAKES THE WRITER UNLESS A PIN IS TO BE WRITTEN (#1565): a probe nobody made,
// a loose session's presented again, a strict one's at its pin, and a strict one's from elsewhere
// after its pin was cleared, are each answered from a read while another holds the writer.
func TestAProbePresentedAgainIsAnsweredFromARead(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	loose := newContext(t, f.a, f.app, "loose")

	s, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, loose.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	probe := probeOf(t, f.a, s.ID)
	seen, pin := netip.MustParseAddr("9.9.9.9"), netip.MustParseAddr("8.8.8.8")

	if err := f.a.RecordSessionEgress(ctx, probe, seen); err != nil {
		t.Fatalf("RecordSessionEgress: %v", err)
	}

	// TWO STRICT SESSIONS SEEN AT THE PIN: one presented again with its pin standing, the other once
	// its context's pin is cleared.
	strictProbe := func(external string) string {
		c := f.newStrictContext(t, external)

		strict, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
		if err != nil {
			t.Fatalf("CreateBrowserSession: %v", err)
		}

		p := probeOf(t, f.a, strict.ID)

		if err := f.a.RecordSessionEgress(ctx, p, pin); err != nil {
			t.Fatalf("RecordSessionEgress: %v", err)
		}

		if external == "cleared" {
			if _, err := f.a.ClearContextEgressPin(ctx, f.app.ID, c.ID, "application"); err != nil {
				t.Fatalf("ClearContextEgressPin: %v", err)
			}
		}

		return p
	}

	standing, cleared := strictProbe("standing"), strictProbe("cleared")

	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- f.a.db.Tx(context.WithoutCancel(ctx), func(*sql.Tx) error {
			close(held)
			<-release

			return nil
		})
	}()

	select {
	case <-held:
	case err := <-done:
		t.Fatalf("hold the writer: %v", err)
	}

	answered := make(chan [4]error, 1)

	go func() {
		answered <- [4]error{f.a.RecordSessionEgress(ctx, strings.Repeat("A", 43), seen),
			f.a.RecordSessionEgress(ctx, probe, seen), f.a.RecordSessionEgress(ctx, standing, pin),
			f.a.RecordSessionEgress(ctx, cleared, seen)}
	}()

	waited := false

	select {
	case got := <-answered:
		if !errors.Is(got[0], ErrEgressProbeUnknown) || !errors.Is(got[1], ErrEgressProbeUnknown) {
			t.Errorf("an unknown probe answered %v and a loose one presented again %v; want ErrEgressProbeUnknown",
				got[0], got[1])
		}

		if got[2] != nil || !errors.Is(got[3], ErrEgressMismatch) {
			t.Errorf("a strict probe at its standing pin answered %v and one from elsewhere after its pin was "+
				"cleared %v; want nil and ErrEgressMismatch", got[2], got[3])
		}
	case <-time.After(10 * time.Second):
		waited = true

		t.Error("a probe presented again waited for the writer")
	}

	close(release)

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if waited {
		<-answered
	}
}

// ONLY A START PINS A STRICT CONTEXT (#1565): a session whose release was asked, and one that ended,
// before its probe was first presented, is refused at its address, pinning nothing and auditing
// nothing.
func TestOnlyAStartPinsAStrictContext(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	seen := netip.MustParseAddr("8.8.8.8")

	for _, ended := range []bool{false, true} {
		external := "releasing"
		if ended {
			external = "ended"
		}

		c := f.newStrictContext(t, external)

		s, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
		if err != nil {
			t.Fatalf("CreateBrowserSession: %v", err)
		}

		probe := probeOf(t, f.a, s.ID)

		if err := f.a.RequestBrowserRelease(ctx, s.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("RequestBrowserRelease: %v", err)
		}

		if ended {
			endedSession(t, f.a, s)
		}

		if err := f.a.RecordSessionEgress(ctx, probe, seen); !errors.Is(err, ErrEgressMismatch) {
			t.Errorf("ended %t: a session no longer starting answered %v at its first presentation; want "+
				"ErrEgressMismatch", ended, err)
		}

		if got := contextOf(t, f.a, c.ID).Context.EgressPin; got != "" {
			t.Errorf("ended %t: a session no longer starting pinned its context to %q", ended, got)
		}

		if changes := egressChanges(t, f.a, f.app.ID, c.ID); len(changes) != 0 {
			t.Errorf("ended %t: a session no longer starting was audited pinning: %+v", ended, changes)
		}
	}
}

// A RUNNING STRICT SESSION PINS NOTHING (#1565): its start was answered, so its probe presented again
// once its context's pin was cleared is refused and pins nothing; and a start refused for its egress
// after its release was asked ends saying its release's reason alone, never that its address missed.
func TestARunningStrictSessionPinsNothing(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()
	seen := netip.MustParseAddr("8.8.8.8")
	c := f.newStrictContext(t, "running")

	s, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	probe := probeOf(t, f.a, s.ID)

	if err := f.a.RecordSessionEgress(ctx, probe, seen); err != nil {
		t.Fatalf("RecordSessionEgress: %v", err)
	}

	launchedAndRunning(t, f.a, cmp.ID, cmp.Epoch)

	if err := f.a.MarkBrowserStarted(ctx, s.ID, s.Epoch, BrowserStarted{Launch: "l1", Product: chrome158,
		Identity: pinnedIdentity}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	if _, err := f.a.ClearContextEgressPin(ctx, f.app.ID, c.ID, "application"); err != nil {
		t.Fatalf("ClearContextEgressPin: %v", err)
	}

	before := len(egressChanges(t, f.a, f.app.ID, c.ID))

	if err := f.a.RecordSessionEgress(ctx, probe, seen); !errors.Is(err, ErrEgressMismatch) {
		t.Errorf("a running strict session's probe presented again answered %v; want ErrEgressMismatch", err)
	}

	if got := contextOf(t, f.a, c.ID).Context.EgressPin; got != "" {
		t.Errorf("a running strict session pinned its context to %q", got)
	}

	if after := len(egressChanges(t, f.a, f.app.ID, c.ID)); after != before {
		t.Errorf("a running strict session's probe was audited pinning: %d changes, then %d", before, after)
	}

	// CUT OFF BY ITS RELEASE, ITS CONTEXT UNPINNED: its probe is refused, pinning nothing, and it says its
	// release alone. A mismatch against a standing pin, and an unmeasured address, say what they were
	// whatever was asked.
	cases := []struct {
		name, detail string
		pinned       bool
		cutOff       bool
	}{
		{"cut off, no pin", workspace.EgressMismatchDetail, false, true},
		{"a real mismatch", workspace.EgressMismatchDetail, true, false},
		{"unmeasured", workspace.EgressUnmeasuredDetail, false, false},
	}

	for i, tc := range cases {
		ctxOf := f.newStrictContext(t, "cut-"+string(rune('a'+i)))

		if tc.pinned {
			first, _, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, ctxOf.ID, false))
			if err != nil {
				t.Fatalf("CreateBrowserSession: %v", err)
			}

			if err := f.a.RecordSessionEgress(ctx, probeOf(t, f.a, first.ID), seen); err != nil {
				t.Fatalf("RecordSessionEgress: %v", err)
			}

			endedSession(t, f.a, first)
		}

		cut, cutCmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, ctxOf.ID, false))
		if err != nil {
			t.Fatalf("%s: CreateBrowserSession: %v", tc.name, err)
		}

		if err := f.a.RequestBrowserRelease(ctx, cut.ID, browser.ReleaseExplicit, "application"); err != nil {
			t.Fatalf("RequestBrowserRelease: %v", err)
		}

		if tc.detail == workspace.EgressMismatchDetail {
			from := seen
			if tc.pinned {
				from = netip.MustParseAddr("9.9.9.9")
			}

			if err := f.a.RecordSessionEgress(ctx, probeOf(t, f.a, cut.ID), from); !errors.Is(err, ErrEgressMismatch) {
				t.Errorf("%s: its probe answered %v; want ErrEgressMismatch", tc.name, err)
			}

			if got := contextOf(t, f.a, ctxOf.ID).Context.EgressPin; tc.pinned != (got != "") {
				t.Errorf("%s: its probe left the pin %q", tc.name, got)
			}
		}

		if err := f.a.MarkComputeRefused(ctx, cutCmp.ID, cutCmp.Epoch, tc.detail, false); err != nil {
			t.Fatalf("MarkComputeRefused: %v", err)
		}

		got := sessionOf(t, f.a, cut.ID)
		said := strings.Contains(got.Detail, strings.SplitN(tc.detail, ":", 2)[0])

		if got.Reason != browser.ReleaseExplicit || said == tc.cutOff {
			t.Errorf("%s: ended for %q saying %q; want its release's reason, its egress said %t", tc.name, got.Reason,
				got.Detail, !tc.cutOff)
		}
	}
}

// A STRICT CONTEXT'S LISTED SESSION WAITS ONLY FOR A HOST AT ITS PIN (#2256): one away at another address
// will not run it when it is back.
func TestAStrictContextsListedSessionWaitsOnlyForAHostAtItsPin(t *testing.T) {
	t.Parallel()

	f := newKeepAliveFixtureAt(t, StrictEgressWireVersion)
	ctx := t.Context()

	if err := f.a.MarkGoldenShared(ctx, f.g.ID); err != nil {
		t.Fatal(err)
	}

	c := f.newStrictContext(t, "pinned")

	s, cmp, err := f.a.CreateBrowserSession(ctx, contextSessionRequest(t, f.a, f.app, f.g, c.ID, false))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := f.a.RecordSessionEgress(ctx, probeOf(t, f.a, s.ID), netip.MustParseAddr("8.8.8.8")); err != nil {
		t.Fatalf("RecordSessionEgress: %v", err)
	}

	registerBrowserHost(t, f.a, "elsewhere", StrictEgressWireVersion, 8, true)

	req := contextSessionRequest(t, f.a, f.app, f.g, c.ID, false)
	req.AllowedHosts = []string{"example.com"}

	execRawNodes(t, f.a, `UPDATE nodes SET live = 0 WHERE name = 'elsewhere'`)
	execRawNodes(t, f.a, `UPDATE nodes SET golden_store = 'another-store' WHERE name = '`+cmp.Node+`'`)

	if _, _, err := f.a.CreateBrowserSession(ctx, req); !errors.Is(err, ErrNoEnforcingHost) ||
		errors.Is(err, ErrBrowserHostStarting) {
		t.Errorf("with only a host at another address away: %v, want ErrNoEnforcingHost", err)
	}

	execRawNodes(t, f.a, `UPDATE nodes SET live = 0, golden_store = '`+wsStore+`' WHERE name = '`+cmp.Node+`'`)

	if _, _, err := f.a.CreateBrowserSession(ctx, req); !errors.Is(err, ErrBrowserHostStarting) {
		t.Errorf("with the host at its pin away: %v, want ErrBrowserHostStarting", err)
	}
}
