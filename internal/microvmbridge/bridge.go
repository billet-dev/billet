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

	"github.com/junioryono/billet/internal/relay/mux"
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

// Stream is what an open names: one of the engine's ports.
type Stream string

const (
	StreamControl Stream = "control"
	StreamCDP     Stream = "cdp"
	StreamView    Stream = "view"
	StreamInput   Stream = "input"
)

// Carries says class carries stream: each connection a closed set of its own.
func (c Class) Carries(s Stream) bool {
	switch c {
	case Interactive:
		return s == StreamControl || s == StreamCDP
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
	// MaxPending bounds the connections upgraded and not yet admitted: Lambda's quota
	// counts a MicroVM's connections (8 to one vCPU, measured), and a session holds two.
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

// CloseRefused is the close a bridge answers a hello it did not admit with.
const CloseRefused = 4403

// ErrRefused is a hello the bridge did not admit: a wrong secret, version or class.
var ErrRefused = errors.New("microvmbridge: the bridge refused the connection")

// Options bounds a connection. Zero fields take PingEvery, DeadAfter and HelloWait.
type Options struct {
	PingEvery, DeadAfter, HelloWait time.Duration
	// MaxStreams bounds the streams a connection holds; zero takes mux's default.
	MaxStreams int
}

func (o Options) mux() mux.Options {
	if o.PingEvery <= 0 {
		o.PingEvery = PingEvery
	}

	if o.DeadAfter <= 0 {
		o.DeadAfter = DeadAfter
	}

	return mux.Options{PingEvery: o.PingEvery, DeadAfter: o.DeadAfter, MaxStreams: o.MaxStreams}
}

func (o Options) helloWait() time.Duration {
	if o.HelloWait <= 0 {
		return HelloWait
	}

	return o.HelloWait
}
