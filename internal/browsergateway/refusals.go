package browsergateway

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"
)

// The verdicts a refusal is proved in, each a closed word.
const (
	// RefusalRefused is the kernel refusing it inside the gateway's own unit: a dial refused with
	// EPERM, or a path it cannot read (EACCES, which InaccessiblePaths gives an account without
	// capabilities) or that is not there.
	RefusalRefused = "refused"
	// RefusalNoAnswer is a dial nothing answered within its bound: what a unit's IPAddressDeny gives,
	// dropping the connection's first packet (measured 2026-12-13, systemd 255 on Linux 7.0: a
	// connect to a listening loopback port, a closed one and the metadata service each timed out
	// in a unit denying their addresses, and answered at once outside it). The proof dials only
	// what answers at once when it is reached, so no answer is not reached.
	RefusalNoAnswer = "no answer"
	// RefusalUnreachable is a dial with no route from here: nothing reached, though not by the unit.
	RefusalUnreachable = "unreachable"
	// RefusalOpen is a dial that reached its address (connected, or answered by a refusal from
	// there) or a path that was read: what the gateway must not reach.
	RefusalOpen = "open"
	// RefusalCouldNotTell is a dial or a read that failed otherwise: never counted as held.
	RefusalCouldNotTell = "could-not-tell"
)

// Refusal is one thing the gateway proves it cannot reach, from inside its own unit: what it is,
// in words naming no address of this host's, and its verdict.
type Refusal struct {
	What    string `json:"what"`
	Verdict string `json:"verdict"`
}

// Held says the gateway cannot reach it: refused, answered by nothing, or unreachable.
func (r Refusal) Held() bool {
	return r.Verdict == RefusalRefused || r.Verdict == RefusalNoAnswer || r.Verdict == RefusalUnreachable
}

// RefusalDial is an address the gateway proves it cannot dial.
type RefusalDial struct {
	What string
	Addr netip.AddrPort
}

// RefusalTargets is what a gateway proves it cannot reach: addresses it dials and paths it reads.
type RefusalTargets struct {
	Dials []RefusalDial
	Paths []string
}

// ProveRefusals dials every address and reads every path at once, each dial within wait, and
// answers each verdict in the order asked. A dial that connects is closed at once, having sent
// nothing. Every address dialled must be one that answers at once when it is reached (this host's
// own, loopback, the metadata service), since no answer within wait is read as not reached.
func ProveRefusals(ctx context.Context, t RefusalTargets, wait time.Duration) []Refusal {
	out := make([]Refusal, len(t.Dials)+len(t.Paths))

	var wg sync.WaitGroup

	for i, d := range t.Dials {
		wg.Go(func() {
			dialCtx, cancel := context.WithTimeout(ctx, wait)
			defer cancel()

			c, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", d.Addr.String())
			if err == nil {
				_ = c.Close()
			}

			out[i] = Refusal{What: d.What, Verdict: dialVerdict(err)}
		})
	}

	for i, p := range t.Paths {
		_, err := os.ReadDir(p)
		out[len(t.Dials)+i] = Refusal{What: "billet's " + p, Verdict: pathVerdict(err)}
	}

	wg.Wait()

	return out
}

// dialVerdict is what a dial's answer proves: an answer from there is open, and none within its
// bound is not reached (RefusalNoAnswer).
func dialVerdict(err error) string {
	switch {
	case err == nil:
		return RefusalOpen
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EACCES):
		return RefusalRefused
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return RefusalNoAnswer
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET):
		// ANSWERED FROM THERE, so a packet reached it.
		return RefusalOpen
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH),
		errors.Is(err, syscall.EADDRNOTAVAIL):
		return RefusalUnreachable
	default:
		return RefusalCouldNotTell
	}
}

// pathVerdict is what reading a directory proves: one the unit makes inaccessible answers EACCES,
// and one not there was never the gateway's to read.
func pathVerdict(err error) string {
	switch {
	case err == nil:
		return RefusalOpen
	case errors.Is(err, fs.ErrPermission), errors.Is(err, fs.ErrNotExist):
		return RefusalRefused
	default:
		return RefusalCouldNotTell
	}
}
