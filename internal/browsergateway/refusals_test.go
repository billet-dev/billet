package browsergateway

import (
	"context"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A REFUSAL IS JUDGED BY WHAT THE KERNEL ANSWERED, never by a name: a listener reached is open, and
// so is a closed port answered from there; a path not there is refused, and one read is open.
// (The unit's own denials, EPERM and EACCES, are proved under a real unit in the root test.)
func TestARefusalIsJudgedByWhatTheKernelAnswered(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	closed, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	closedAddr := netip.MustParseAddrPort(closed.Addr().String())
	_ = closed.Close()

	dir := t.TempDir()

	got := ProveRefusals(t.Context(), RefusalTargets{
		Dials: []RefusalDial{
			{What: "a listener", Addr: netip.MustParseAddrPort(l.Addr().String())},
			{What: "a closed port", Addr: closedAddr},
		},
		Paths: []string{filepath.Join(dir, "absent"), dir},
	}, 2*time.Second)

	want := []Refusal{
		{What: "a listener", Verdict: RefusalOpen},
		{What: "a closed port", Verdict: RefusalOpen},
		{What: "billet's " + filepath.Join(dir, "absent"), Verdict: RefusalRefused},
		{What: "billet's " + dir, Verdict: RefusalOpen},
	}

	if !slices.Equal(got, want) {
		t.Errorf("the proof answered %+v, want %+v", got, want)
	}

	for _, r := range want {
		if r.Held() != (r.Verdict == RefusalRefused) {
			t.Errorf("%+v held %v", r, r.Held())
		}
	}

	if !(Refusal{Verdict: RefusalUnreachable}).Held() || (Refusal{Verdict: RefusalCouldNotTell}).Held() {
		t.Error("unreachable is held and could-not-tell is not")
	}
}

// A NODE ASKS THE GATEWAY TO PROVE ITS REFUSALS, naming this host's public addresses, which the
// gateway proves among the rest; a request naming more than its bound, or naming addresses on another
// operation, is refused, and an answer with a verdict outside the closed set is refused whole.
func TestTheGatewayProvesItsRefusalsOnItsControlChannel(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)

	var (
		mu    sync.Mutex
		asked []netip.Addr
	)

	r.setRefusals(func(_ context.Context, public []netip.Addr) []Refusal {
		mu.Lock()
		asked = public
		mu.Unlock()

		return []Refusal{{What: "loopback", Verdict: RefusalRefused}, {What: "this host's public address 1",
			Verdict: RefusalRefused}}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	public := netip.MustParseAddr("203.0.113.7")

	got, err := r.client.Refusals(ctx, []netip.Addr{public})

	mu.Lock()
	wasAsked := slices.Clone(asked)
	mu.Unlock()

	if err != nil || len(got) != 2 || !slices.Equal(wasAsked, []netip.Addr{public}) {
		t.Fatalf("refusals: %+v, %v; the gateway was asked %v", got, err, wasAsked)
	}

	many := make([]netip.Addr, maxRefusalAddresses+1)
	for i := range many {
		many[i] = netip.AddrFrom4([4]byte{203, 0, 113, byte(i + 1)})
	}

	if _, err := r.client.Refusals(ctx, many); err == nil {
		t.Error("a request naming more addresses than its bound was answered")
	}

	if ans := (&ControlServer{}).answer("uid:1", controlRequest{Op: opIdentity, Addresses: []string{"203.0.113.7"}}); ans.Error == "" {
		t.Error("addresses on another operation were taken")
	}

	if ans := (&ControlServer{}).answer("uid:1", controlRequest{Op: opRefusals}); ans.Error == "" {
		t.Error("a gateway with no proof answered a refusals request")
	}

	r.setRefusals(func(context.Context, []netip.Addr) []Refusal {
		return []Refusal{{What: "loopback", Verdict: "fine"}}
	})

	if _, err := r.client.Refusals(ctx, nil); err == nil || !strings.Contains(err.Error(), "not one") {
		t.Errorf("an answer with a verdict outside the set: %v, want it refused", err)
	}
}

// A REFUSALS REQUEST'S ADDRESSES ARE TAKEN EXACTLY: a zone, or a form that is not an address's own,
// is refused before anything is dialled; a canonical address is taken.
func TestARefusalsRequestsAddressesAreTakenExactly(t *testing.T) {
	t.Parallel()

	var proved int

	s := &ControlServer{Refusals: func(context.Context, []netip.Addr) []Refusal {
		proved++

		return []Refusal{{What: "loopback", Verdict: RefusalNoAnswer}}
	}}

	for _, tc := range []struct {
		addr  string
		taken bool
	}{
		{"203.0.113.7", true},
		{"2001:db8::7", true},
		{"fe80::1%eth0", false},
		{"203.000.113.7", false},
		{"2001:DB8::7", false},
		{"not an addr", false},
	} {
		ans := s.refusals(t.Context(), controlRequest{Op: opRefusals, Addresses: []string{tc.addr}})
		if got := ans.Error == ""; got != tc.taken {
			t.Errorf("%q: %+v, want taken %v", tc.addr, ans, tc.taken)
		}
	}

	if proved != 2 {
		t.Errorf("the proof was made %d times, want only for the two taken", proved)
	}
}
