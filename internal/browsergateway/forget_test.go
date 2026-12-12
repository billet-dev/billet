package browsergateway

import (
	"net"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/microvmegress"
)

// closeCounted is a connection that counts its closes.
type closeCounted struct {
	net.Conn
	closed atomic.Int32
}

func (c *closeCounted) Close() error {
	c.closed.Add(1)

	return nil
}

// A FORGOTTEN SESSION'S CONNECTIONS ARE CLOSED BEFORE FORGET RETURNS, whatever their own cancel does:
// a close left to the cancel ran after Forget returned, and a tunnel carried meanwhile (CI's -race
// run, 2026-12-12).
func TestAForgottenSessionsConnectionsAreClosedBeforeForgetReturns(t *testing.T) {
	t.Parallel()

	r := NewRegistry()

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	sum, err := cred.Digest()
	if err != nil {
		t.Fatal(err)
	}

	if err := r.Register("node-1", Digest(sum), Rule{}); err != nil {
		t.Fatal(err)
	}

	conns := []*closeCounted{{}, {}}

	for _, c := range conns {
		// ITS CANCEL CLOSES NOTHING, so only Forget's own close can.
		if _, _, err := r.claim(cred, c, func() {}); err != nil {
			t.Fatal(err)
		}
	}

	r.Forget("node-1", Digest(sum))

	for i, c := range conns {
		if c.closed.Load() == 0 {
			t.Errorf("connection %d of a forgotten session was open when Forget returned", i)
		}
	}
}
