package alloc

import (
	"errors"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A SESSION'S EGRESS PROBE IS MADE ONCE (#1565): a start asked again sends the probe made first,
// each session's is its own and of the one form, and a session of no session's shape has none.
func TestASessionsEgressProbeIsMadeOnce(t *testing.T) {
	t.Parallel()

	a, _, _, _ := recordingAllocator(t, RecordHostsWireVersion)
	ctx := t.Context()

	one, two := strings.Repeat("a", 32), strings.Repeat("b", 32)

	first, err := a.SessionEgressProbe(ctx, one)
	if err != nil {
		t.Fatal(err)
	}

	again, err := a.SessionEgressProbe(ctx, one)
	if err != nil || again != first {
		t.Errorf("the probe asked again is %q, %v; want the first, %q", again, err, first)
	}

	other, err := a.SessionEgressProbe(ctx, two)
	if err != nil || other == first {
		t.Errorf("another session's probe is %q, %v; want its own", other, err)
	}

	if !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(first) {
		t.Errorf("the probe %q is not 32 bytes of unpadded base64url", first)
	}

	// TWO MAKINGS RACING (two controllers' starts, each past its read): the second answers the first's.
	racing := strings.Repeat("f", 32)

	won, err := a.makeEgressProbe(ctx, racing, strings.Repeat("W", 43))
	if err != nil || won != strings.Repeat("W", 43) {
		t.Fatalf("the first making answered %q, %v", won, err)
	}

	if lost, err := a.makeEgressProbe(ctx, racing, strings.Repeat("L", 43)); err != nil || lost != won {
		t.Errorf("the second making answered %q, %v; want the first's, %q", lost, err, won)
	}

	if _, err := a.SessionEgressProbe(ctx, "not-a-session"); !errors.Is(err, ErrBrowserSessionNotFound) {
		t.Errorf("a session of no session's shape answered %v, want ErrBrowserSessionNotFound", err)
	}
}

// THE EDGE RECORDS A SESSION'S ADDRESS ONCE (#1565): the address its probe came from, when, never
// replaced; no IPv4 address records nothing and leaves the probe to one; and a probe unknown,
// malformed or made more than EgressProbeWithin ago records nothing.
func TestTheEdgeRecordsASessionsPublicAddressOnce(t *testing.T) {
	t.Parallel()

	a, clock, _, _ := recordingAllocator(t, RecordHostsWireVersion)
	ctx := t.Context()
	session := strings.Repeat("c", 32)

	if got, err := a.BrowserSessionEgress(ctx, session); err != nil || got.Address.IsValid() {
		t.Fatalf("a session no probe was made for reads %+v, %v; want unknown", got, err)
	}

	probe, err := a.SessionEgressProbe(ctx, session)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := a.BrowserSessionEgress(ctx, session); err != nil || got.Address.IsValid() {
		t.Fatalf("a session whose probe has not come reads %+v, %v; want unknown", got, err)
	}

	// NO IPv4 ADDRESS records nothing; whether an IPv4 one is public is the edge's caller's to judge.
	for _, raw := range []string{"::1", "fe80::1", "2600::1"} {
		if err := a.RecordSessionEgress(ctx, probe, netip.MustParseAddr(raw)); !errors.Is(err, ErrEgressAddress) {
			t.Errorf("%s answered %v, want ErrEgressAddress", raw, err)
		}
	}

	if err := a.RecordSessionEgress(ctx, probe, netip.Addr{}); !errors.Is(err, ErrEgressAddress) {
		t.Errorf("no address answered %v, want ErrEgressAddress", err)
	}

	clock.Advance(time.Minute)

	public := netip.MustParseAddr("::ffff:9.9.9.9")
	if err := a.RecordSessionEgress(ctx, probe, public); err != nil {
		t.Fatalf("a public address: %v", err)
	}

	got, err := a.BrowserSessionEgress(ctx, session)
	if err != nil || got.Address != netip.MustParseAddr("9.9.9.9") || !got.MeasuredAt.Equal(clock.Now()) {
		t.Errorf("the session reads %+v, %v; want 9.9.9.9, measured now", got, err)
	}

	if err := a.RecordSessionEgress(ctx, probe, netip.MustParseAddr("1.1.1.1")); !errors.Is(err,
		ErrEgressProbeUnknown) {
		t.Errorf("the probe presented again answered %v, want ErrEgressProbeUnknown", err)
	}

	if got, err := a.BrowserSessionEgress(ctx, session); err != nil || got.Address != netip.MustParseAddr("9.9.9.9") {
		t.Errorf("a second record replaced the first: %s, %v", got.Address, err)
	}

	for name, p := range map[string]string{"unknown": strings.Repeat("Z", 43), "malformed": "short",
		"too long": strings.Repeat("Z", 44), "spaced": " " + probe[1:]} {
		if err := a.RecordSessionEgress(ctx, p, public); !errors.Is(err, ErrEgressProbeUnknown) {
			t.Errorf("a probe %s answered %v, want ErrEgressProbeUnknown", name, err)
		}
	}

	// A PROBE MADE TOO LONG AGO records nothing, as late as an hour and a moment.
	late := strings.Repeat("d", 32)

	stale, err := a.SessionEgressProbe(ctx, late)
	if err != nil {
		t.Fatal(err)
	}

	clock.Advance(EgressProbeWithin + time.Second)

	if err := a.RecordSessionEgress(ctx, stale, public); !errors.Is(err, ErrEgressProbeUnknown) {
		t.Errorf("a probe made more than %s ago answered %v, want ErrEgressProbeUnknown", EgressProbeWithin, err)
	}

	if got, err := a.BrowserSessionEgress(ctx, late); err != nil || got.Address.IsValid() {
		t.Errorf("a stale probe recorded %s, %v", got.Address, err)
	}
}

// A SESSION'S MEASURED ADDRESS IS FORGOTTEN AFTER ITS OWN KEEPING (#1565): not with its hosts a
// week on, but thirty days after its session ends, as long as a keep-alive's runs, and never a
// running session's.
func TestASessionsEgressIsForgottenAfterItsKeeping(t *testing.T) {
	t.Parallel()

	a, clock, _, req := recordingAllocator(t, RecordHostsWireVersion)
	ctx := t.Context()

	ended, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	running, _, err := a.CreateBrowserSession(ctx, req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	for _, id := range []string{ended.ID, running.ID} {
		probe, err := a.SessionEgressProbe(ctx, id)
		if err != nil {
			t.Fatal(err)
		}

		if err := a.RecordSessionEgress(ctx, probe, netip.MustParseAddr("9.9.9.9")); err != nil {
			t.Fatal(err)
		}
	}

	endedSession(t, a, ended)

	// A WEEK ON, WITH ITS HOSTS, IT IS STILL KEPT: a context's runs show it as long as its answer.
	clock.Advance(SessionHostsKept + time.Minute)

	if _, err := a.ForgetSessionHostsBefore(ctx, clock.Now().Add(-SessionHostsKept)); err != nil {
		t.Fatal(err)
	}

	if got, err := a.BrowserSessionEgress(ctx, ended.ID); err != nil || !got.Address.IsValid() {
		t.Errorf("the ended session's address was forgotten with its hosts: %+v, %v", got, err)
	}

	if _, err := a.ForgetSessionEgressBefore(ctx, clock.Now()); err == nil {
		t.Error("an address younger than its keeping was forgotten")
	}

	clock.Advance(SessionEgressKept - SessionHostsKept)

	if n, err := a.ForgetSessionEgressBefore(ctx, clock.Now().Add(-SessionEgressKept)); err != nil || n != 1 {
		t.Errorf("past its keeping forgot %d rows, %v; want the ended session's address", n, err)
	}

	if got, err := a.BrowserSessionEgress(ctx, ended.ID); err != nil || got.Address.IsValid() {
		t.Errorf("the ended session's address outlived its keeping: %+v, %v", got, err)
	}

	if got, err := a.BrowserSessionEgress(ctx, running.ID); err != nil || !got.Address.IsValid() {
		t.Errorf("the running session's address was forgotten: %+v, %v", got, err)
	}
}
