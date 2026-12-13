// Package microvmbridge is how a node reaches a browser session's engine in a Lambda
// MicroVM (ADR-057, #1031): two WebSocket connections through the MicroVM's endpoint, an
// interactive one for the engine's control calls and CDP and a bulk one for its view and
// input, each carrying its streams under billet's relay multiplexer (ADR-040) and pinging
// well inside the endpoint's idle minute. The guest's half (Bridge) admits a connection
// only once it presents the session's secret, whose SHA-256 the node gave its /run; the
// node's half (Dial) presents it. Both halves and the words they share are here, so they
// cannot disagree.
//
// A LEAF: the standard library, internal/websocket and internal/relay/mux.
package microvmbridge

import (
	"errors"
	"time"

	"github.com/billet-dev/billet/internal/relay/mux"
)

// Path is the one path the bridge answers, and Subprotocol the one subprotocol it speaks.
const (
	Path        = "/billet/bridge"
	Subprotocol = "billet-microvm-bridge.v1"
)

// Class is which of a session's two connections one is.
type Class byte

const (
	// Interactive carries the engine's control calls and CDP.
	Interactive Class = 1
	// Bulk carries the live view and its input, so a screencast never stands in front of
	// CDP.
	Bulk Class = 2
)

func (c Class) String() string {
	switch c {
	case Interactive:
		return "interactive"
	case Bulk:
		return "bulk"
	default:
		return "unknown"
	}
}

// Stream is what an open names: one of the engine's ports, or the agent's own egress stream.
type Stream string

const (
	StreamControl Stream = "control"
	StreamCDP     Stream = "cdp"
	StreamView    Stream = "view"
	StreamInput   Stream = "input"
	// StreamEgress is the agent's own, never the engine's: the node writes the session's egress
	// grant on it once (microvmegress.Grant), and the agent answers one line, "ok" once the
	// forwarder is started, "refused" otherwise.
	StreamEgress Stream = "egress"
	// StreamLog is the agent's own too: it answers the last of its and its engine's output and
	// closes, since a MicroVM's run writes nothing a node can read otherwise. What it carries is
	// the guest's word, which the node never logs or quotes, only hands a reader that asked.
	StreamLog Stream = "log"
)

// MaxLog bounds what a log stream carries: the agent keeps at most this much, and the node reads
// no more.
const MaxLog = 1 << 20

// Carries says class carries stream: each connection a closed set of its own.
func (c Class) Carries(s Stream) bool {
	switch c {
	case Interactive:
		return s == StreamControl || s == StreamCDP || s == StreamEgress || s == StreamLog
	case Bulk:
		return s == StreamView || s == StreamInput
	default:
		return false
	}
}

// The hello a connection opens with, its first message: its version, its class and the
// session's secret, exactly. The secret never rides the URL, a header Lambda's endpoint
// might log, or the subprotocol.
const (
	helloVersion = 1
	helloSize    = 2 + SecretSize
	// SecretSize is the session's secret's size: 256 random bits the node makes.
	SecretSize = 32
	// welcome is the one byte the bridge answers a hello it admitted with, so a dial
	// knows it was admitted before it opens anything.
	welcome = 1
)

// The bounds a connection is held to.
const (
	// HelloWait bounds the hello, and a dial's wait for its welcome.
	HelloWait = 5 * time.Second
	// MaxPending bounds the connections upgraded and not yet proved by their hello: Lambda's
	// quota counts a MicroVM's connections (8 to one vCPU, measured), and a session holds two.
	MaxPending = 2
)

// PingEvery is how often a connection pings, as a multiplexer's own data frame: the
// endpoint closed a WebSocket that carried nothing for 60 s and kept one carrying a
// message every ten seconds for the 52 minutes it was held (measured 2026-12-05). DeadAfter
// is how long a side waits to hear anything before it ends the connection.
const (
	PingEvery = 10 * time.Second
	DeadAfter = 35 * time.Second
)

// The codes a bridge refuses an open with, beside mux's own.
const (
	// RefuseNotCarried is an open its connection's class does not carry.
	RefuseNotCarried = "not-carried"
)

// The closes a bridge answers a hello it did not admit with. A hello that never came is
// closed with no code at all, which a dial takes as could-not-tell.
const (
	// CloseRefused is a hello with a wrong secret.
	CloseRefused = 4403
	// CloseMalformed is a hello the bridge does not read: another version, a class it does
	// not know, or another size.
	CloseMalformed = 4400
)

// ErrRefused is a hello the bridge refused for its secret, and ErrMalformed one it did not
// read, as a bridge of another version would not.
var (
	ErrRefused   = errors.New("microvmbridge: the bridge refused the connection's secret")
	ErrMalformed = errors.New("microvmbridge: the bridge does not read this hello")
)

// Options bounds a connection. Zero fields take PingEvery, DeadAfter and HelloWait.
type Options struct {
	PingEvery, DeadAfter, HelloWait time.Duration
	// MaxStreams bounds the streams a connection holds; zero takes mux's default.
	MaxStreams int
}

func (o Options) mux() mux.Options {
	ping, dead := o.PingEvery, o.DeadAfter

	if ping <= 0 {
		ping = PingEvery
	}

	if dead <= 0 {
		dead = DeadAfter
	}

	return mux.Options{PingEvery: ping, DeadAfter: dead, MaxStreams: o.MaxStreams}
}

func (o Options) helloWait() time.Duration {
	if o.HelloWait <= 0 {
		return HelloWait
	}

	return o.HelloWait
}
