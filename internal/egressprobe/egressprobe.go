// Package egressprobe presents a browser session's egress probe at its edge (#1565, ADR-062): the
// one request a node, or the gateway a session leaves through, makes so the edge records the
// address a session's traffic leaves from. Where it is dialled from, which address it may reach
// and how names resolve are its caller's; the request is this package's alone. A leaf of the
// standard library.
package egressprobe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/deadline"
)

// Within bounds a probe: it never holds a session's start longer.
const Within = 3 * time.Second

// Path is the edge's probe route: a probe is presented at its edge's origin and this path alone.
const Path = "/browser/egress-probe"

// ErrAnswer is an edge that did not take the probe: it answered something but 204; ErrRefused is
// one that answered 404, a probe it records nothing for (recorded already, too old, never made, or
// seen from an address no session leaves from).
var (
	ErrAnswer  = errors.New("egressprobe: the edge did not record the probe")
	ErrRefused = fmt.Errorf("%w: it records nothing for it", ErrAnswer)
	// ErrMismatch is one that answered 409: a strict context's session (#1565) seen from an address
	// that is not its context's pin.
	ErrMismatch = fmt.Errorf("%w: the address it saw is not its context's pin", ErrAnswer)
)

// The closed kinds of a probe the edge never answered (#2114), each saying nothing the far end
// wrote: ErrUnverified, a certificate that did not verify (whose names x509 would quote);
// ErrUnreached, a dial that failed, its own error kept, whose words are the caller's dialer's;
// ErrUnread, an answer that was not HTTP the client reads (which net/http would quote).
var (
	ErrUnverified = errors.New("egressprobe: the edge's certificate does not verify")
	ErrUnreached  = errors.New("egressprobe: the edge could not be reached")
	ErrUnread     = errors.New("egressprobe: the edge's answer is not one the probe reads")
)

// The closed kinds of a probe never sent (#2113): ErrKept, an edge address its caller keeps sessions
// from, the caller's own error kept; ErrUnresolved, an edge name that did not resolve to an IPv4
// address, the resolver's error kept.
var (
	ErrKept       = errors.New("egressprobe: the edge's address is one the probe may not reach")
	ErrUnresolved = errors.New("egressprobe: the edge's name did not resolve to an IPv4 address")
	// ErrUnusable is a probe Present cannot present: none, or a URL it cannot present at.
	ErrUnusable = errors.New("egressprobe: the probe is no usable one")
)

// A probe's outcome as one closed word (#2113), which a log and the gateway's control channel say in
// place of an error: none of them is anything the edge wrote.
const (
	KindRefused    = "refused"
	KindMismatch   = "mismatch"
	KindAnswer     = "answer"
	KindKept       = "kept"
	KindUnresolved = "unresolved"
	KindUnreached  = "unreached"
	KindUnverified = "unverified"
	KindUnread     = "unread"
	KindBound      = "bound"
	KindEnded      = "ended"
	KindProbe      = "probe"
	KindUnknown    = "unknown"
)

// Kind is err's kind, a probe's outcome Present answered: "" for none; KindBound for its deadline
// and KindEnded for its context's end otherwise, told apart since a stop is no timeout; KindProbe
// for a probe that was no usable one; KindUnknown for anything else (a channel that failed before
// any kind was said).
func Kind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrMismatch):
		return KindMismatch
	case errors.Is(err, ErrRefused):
		return KindRefused
	case errors.Is(err, ErrAnswer):
		return KindAnswer
	case errors.Is(err, ErrKept):
		return KindKept
	case errors.Is(err, ErrUnresolved):
		return KindUnresolved
	case errors.Is(err, ErrUnreached):
		return KindUnreached
	case errors.Is(err, ErrUnverified):
		return KindUnverified
	case errors.Is(err, ErrUnread):
		return KindUnread
	case errors.Is(err, ErrUnusable):
		return KindProbe
	// A CANCELLATION BEFORE A DEADLINE: ended wraps a context's own error beside its cause, and a
	// cancellation's cause may be anything, a deadline among them.
	case errors.Is(err, context.Canceled):
		return KindEnded
	case errors.Is(err, context.DeadlineExceeded):
		return KindBound
	default:
		return KindUnknown
	}
}

// ended is ctx's end, when: its bound passed, or it ended otherwise (a stop, never said as a timeout),
// its cause kept, so the words and the kind agree. end is ctx's end as its caller judged it
// (deadline.Passed), so a deadline that passed before its context was told so is the bound (#2342).
func ended(ctx context.Context, end error, when string) error {
	words := "egressprobe: the probe ended " + when
	if errors.Is(end, context.DeadlineExceeded) {
		words = "egressprobe: the probe's bound passed " + when
	}

	return &endError{words: words, end: end, cause: context.Cause(ctx)}
}

// endError is a probe's context's end: its chain is the context's own error alone, which its kind is
// read from, and its cause is matched only for an error other than the context's two, so a cause a
// caller set (a shutdown, even a deadline or a cancellation) never says which of the two the end was.
type endError struct {
	words string
	end   error
	cause error
}

func (e *endError) Error() string {
	if e.cause == nil || errors.Is(e.cause, e.end) {
		return e.words + ": " + e.end.Error()
	}

	return e.words + ": " + e.end.Error() + " (" + e.cause.Error() + ")"
}

func (e *endError) Unwrap() error { return e.end }

// Is matches the cause, but never as either of the context's own ends, nor as any of a probe's own
// kinds: a cause a caller set never says what became of a probe it stopped.
func (e *endError) Is(target error) bool {
	if slices.Contains(outcomes, target) {
		return false
	}

	return e.cause != nil && errors.Is(e.cause, target)
}

// outcomes is every error Kind reads a probe's outcome from.
var outcomes = []error{context.Canceled, context.DeadlineExceeded, ErrAnswer, ErrRefused, ErrMismatch, ErrKept,
	ErrUnresolved, ErrUnreached, ErrUnverified, ErrUnread, ErrUnusable}

// dialFailure is the caller's dial's own error, marked as the transport's dial returned it, so a
// failed request is told a dial's failure whatever type the dialer's error is.
type dialFailure struct{ err error }

func (d dialFailure) Error() string { return d.err.Error() }
func (d dialFailure) Unwrap() error { return d.err }

// unanswered is a request that failed, said by its kind: the context's own end as it is, a failed
// dial with its error, and nothing else of what the far end sent or presented.
//
// THE BOUND BY ITS TIME AS WELL AS BY THE CONTEXT (#2342): a dial failing at the deadline (the
// poller's own, or net's errTimeout) is in hand before the context's timer says it ended, and is the
// bound, never an edge that could not be reached.
func unanswered(ctx context.Context, err error) error {
	if end := deadline.Passed(ctx, time.Now()); end != nil {
		return ended(ctx, end, "before the edge answered")
	}

	if dial, ok := errors.AsType[dialFailure](err); ok {
		return fmt.Errorf("%w: %w", ErrUnreached, dial.err)
	}

	if unverified(err) {
		return ErrUnverified
	}

	return ErrUnread
}

// unverified is whether err is a certificate that did not verify, by any of the types crypto/tls and
// crypto/x509 say one in.
func unverified(err error) bool {
	return is[*tls.CertificateVerificationError](err) || is[x509.HostnameError](err) ||
		is[x509.UnknownAuthorityError](err) || is[x509.CertificateInvalidError](err)
}

// is is whether err's chain holds an error of type T.
func is[T error](err error) bool {
	found, ok := errors.AsType[T](err)

	return ok && error(found) != nil
}

// Probe is where a session's probe is presented: the edge's probe URL and the session's probe.
type Probe struct {
	URL    string
	Secret *Secret
}

// Secret is a session's egress probe: a bearer credential the edge records an address for once,
// redacted on every path fmt, slog and encoding/json take. It is held by pointer wherever it is
// held, since a verb fmt refuses (%p) prints a named string's value as it is.
type Secret string

// NewSecret holds probe, or nil for none.
func NewSecret(probe string) *Secret {
	if probe == "" {
		return nil
	}

	s := Secret(probe)

	return &s
}

// Reveal is the probe, for the one request that presents it.
func (s Secret) Reveal() string { return string(s) }

func (s Secret) redacted() string {
	if s == "" {
		return ""
	}

	return "[redacted]"
}

// String covers %v and %s.
func (s Secret) String() string { return s.redacted() }

// GoString covers %#v.
func (s Secret) GoString() string { return s.redacted() }

// Format catches every other verb fmt consults a method for.
func (s Secret) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, s.redacted()); err != nil {
		return
	}
}

// LogValue is the slog-safe rendering.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.redacted()) }

// MarshalJSON is redacted too: slog's JSON handler encodes a struct holding one with encoding/json,
// and a probe that crosses a wire is sent as its Reveal.
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(s.redacted()) }

// Present presents p at its URL: the name resolved by resolve, its IPv4 address held to admit and
// dialled by dial, over TLS verified by roots (nil, the system's), and answered 204. It follows no
// redirect, reads nothing of the answer but its status, and is bounded by ctx alone: an answer
// read once ctx has ended is never taken, whatever it says.
func Present(ctx context.Context, p Probe,
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error),
	admit func(netip.Addr) error,
	dial func(ctx context.Context, to netip.AddrPort) (net.Conn, error), roots *x509.CertPool,
) error {
	if p.Secret == nil || *p.Secret == "" {
		return fmt.Errorf("%w: none", ErrUnusable)
	}

	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("%w: its URL is not an https URL to a host", ErrUnusable)
	}

	port := uint16(443)
	if u.Port() != "" {
		n, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("%w: its URL names port %q", ErrUnusable, u.Port())
		}

		port = uint16(n)
	}

	addr, err := address(ctx, u.Hostname(), resolve)
	if err != nil {
		return err
	}

	if err := admit(addr); err != nil {
		return fmt.Errorf("%w: %w", ErrKept, err)
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			c, err := dial(ctx, netip.AddrPortFrom(addr, port))
			if err != nil {
				return nil, dialFailure{err}
			}

			return c, nil
		},
		TLSClientConfig:   &tls.Config{ServerName: u.Hostname(), RootCAs: roots, MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
		ForceAttemptHTTP2: false,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(p.Secret.Reveal()))
	if err != nil {
		return fmt.Errorf("egressprobe: make the probe's request: %w", err)
	}

	req.Header.Set("Content-Type", "text/plain")

	// NOTHING OF A FAILED REQUEST IS QUOTED but its kind (#2114): crypto/x509 names a certificate's
	// own names, and net/http a malformed answer's bytes, both the far end's words.
	resp, err := client.Do(req)
	if err != nil {
		return unanswered(ctx, err)
	}
	defer resp.Body.Close()

	// JUDGED AS ITS STATUS ARRIVES, before its body is drained: a body that outlasts the bound does
	// not turn an answer given within it into none.
	verdict := judge(ctx, time.Now(), resp.StatusCode)

	// NOTHING OF THE ANSWER IS READ OR QUOTED but its status.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)) //nolint:errcheck // drained for the close alone

	return verdict
}

// judge is what an answer of status, read at now, says of a probe bounded by ctx.
func judge(ctx context.Context, now time.Time, status int) error {
	// AN ANSWER PAST THE BOUND IS NONE: net/http hands back a response that raced its context's end
	// (measured: Go 1.26's persistConn.roundTrip, #2281), and a deadline's context is told it ended
	// on a goroutine of its own. So a deadline is judged by the time the answer was read, and any
	// other end of the context by the context: a probe is recorded only where the edge answered
	// within its bound.
	// A CANCELLATION THE CONTEXT ALREADY SAYS comes first: a stop is never said as the bound, even
	// where its answer was read past the deadline.
	if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return ended(ctx, err, "as the edge answered")
	}

	// BY THE TIME ALONE, not deadline.Passed: an answer read before the deadline stands though its
	// context was told it passed by the time it is judged.
	bound, hasDeadline := ctx.Deadline()
	if hasDeadline && !now.Before(bound) {
		return fmt.Errorf("egressprobe: the probe's bound passed as the edge answered: %w", context.DeadlineExceeded)
	}

	switch status {
	case http.StatusNoContent:
		return nil
	case http.StatusNotFound:
		return ErrRefused
	case http.StatusConflict:
		return ErrMismatch
	default:
		return fmt.Errorf("%w: it answered %d", ErrAnswer, status)
	}
}

// address is host's IPv4 address, a literal as it is: a session's traffic is IPv4.
func address(ctx context.Context, host string,
	resolve func(ctx context.Context, network, host string) ([]netip.Addr, error),
) (netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		if !a.Unmap().Is4() {
			return netip.Addr{}, fmt.Errorf("%w: it is an address of another family", ErrUnresolved)
		}

		return a.Unmap(), nil
	}

	addrs, err := resolve(ctx, "ip4", host)

	switch end := deadline.Passed(ctx, time.Now()); {
	case end != nil:
		// THE BOUND, never a name that did not resolve: a resolver cut short says nothing of the name,
		// whether or not its context has been told yet (#2342).
		return netip.Addr{}, ended(ctx, end, "as its edge's name resolved")
	case err != nil:
		return netip.Addr{}, fmt.Errorf("%w: %w", ErrUnresolved, err)
	}

	for _, a := range addrs {
		if a.Unmap().Is4() {
			return a.Unmap(), nil
		}
	}

	return netip.Addr{}, fmt.Errorf("%w: it has none", ErrUnresolved)
}
