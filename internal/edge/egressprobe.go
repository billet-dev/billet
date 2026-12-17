package edge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"time"
)

// A BROWSER SESSION'S EGRESS PROBE (#1565, server.browsers.egress_probe): POST
// /browser/egress-probe, anonymous, its body a session's probe. As a session starts, its node
// dials this route from the session's own network namespace, before the session's guest
// exists, and the edge records the address the connection came from as that session's
// egress address: billet's measurement of where the session leaves from. The operator's
// setting is their word that the edge terminates its own connections; the ledger takes only a
// public address. Nothing of the probe or the address is answered or logged.

// EgressProbes records a probe's address: ErrEgressProbeRefused for a probe that records
// nothing (unknown, used, too old) or an address no session leaves from, anything else
// could-not-tell.
type EgressProbes interface {
	RecordEgress(ctx context.Context, probe string, seen netip.Addr) error
}

// ErrEgressProbeRefused is a probe the ledger records nothing for.
var ErrEgressProbeRefused = errors.New("edge: the egress probe records nothing")

// ErrEgressProbeMismatch is a strict context's session (#1565) seen from an address that is not its
// context's pin: recorded, and answered 409, which its node refuses its start on.
var ErrEgressProbeMismatch = errors.New("edge: the strict context's session was seen from another address")

// The probe's bounds: its body (a probe is 43 bytes) and how long it may take to arrive, how many
// records anybody may ask for at once, the rest answered at once, and how long one is waited for.
const (
	egressProbeBody     = 64
	egressProbeBodyWait = 2 * time.Second
	egressProbing       = 16
	egressProbeWait     = 5 * time.Second
)

// egressProbe records the address a session's probe came from.
func (s *Server) egressProbe(w http.ResponseWriter, r *http.Request) {
	// THE BODY FIRST, WITHIN ITS OWN SHORT DEADLINE, before a place is taken: a client sending it
	// slowly holds a connection, never one of the places a session's probe needs.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(egressProbeBodyWait)) //nolint:errcheck // a writer without deadlines keeps the server's

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, egressProbeBody))
	if err != nil || len(body) == 0 {
		w.WriteHeader(http.StatusBadRequest)

		return
	}

	select {
	case s.probing <- struct{}{}:
		defer func() { <-s.probing }()
	default:
		w.WriteHeader(http.StatusServiceUnavailable)

		return
	}

	seen, err := netip.ParseAddr(requestAddress(r))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)

		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), egressProbeWait)
	defer cancel()

	switch err := s.opts.EgressProbes.RecordEgress(ctx, string(body), seen); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrEgressProbeRefused):
		w.WriteHeader(http.StatusNotFound)
	case errors.Is(err, ErrEgressProbeMismatch):
		w.WriteHeader(http.StatusConflict)
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}
