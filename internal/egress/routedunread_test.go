package egress

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// AN EVERY-TABLE READ THAT FAILS STOPS ONLY THE GUESTS THAT NEED IT (#2088): one routed by main reaches
// main's networks alone and is attached on them, a nexthop object in a VPN's table among what cannot be
// read; one routed by the host is could-not-tell as before.
func TestAnUnreadTableStopsOnlyTheGuestsThatNeedIt(t *testing.T) {
	t.Parallel()

	unread := errors.New("a route goes through a nexthop object")

	for _, routed := range []bool{true, false} {
		f := newFakeNft()
		h := vpnHost(t, f, provedRules)
		h.routes = func() ([]netip.Prefix, error) { return nil, unread }
		h.SetRoutedByMain(routed)

		err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com"))
		if routed && err != nil {
			t.Errorf("a guest routed by main was refused for another table it does not reach: %v", err)
		}

		if !routed && (err == nil || !strings.Contains(err.Error(), "reaches directly")) {
			t.Errorf("a guest routed by the host attached on every table's networks unread: %v", err)
		}
	}
}
