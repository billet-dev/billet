package browsergateway

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"time"
)

// NodeInterceptor serves a Firecracker node's listed browser guests' intercepted TCP (#1641): each
// guest's under a gateway and a registry of its own, so nothing of one guest's rule or connections
// is ever another's, its names resolved by the resolver the guest's own were answered by, and
// what the guest's own chain refuses refused here too, since the gateway dials from the host.
type NodeInterceptor struct {
	log *slog.Logger
	// public stands in for the public internet's rule in a test, whose origins are on the loopback;
	// a guest's refusals are applied beside it either way.
	public func(netip.Addr) bool
}

// NewNodeInterceptor is a node's interceptor, logging each refusal's kind to log.
func NewNodeInterceptor(log *slog.Logger) *NodeInterceptor {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	return &NodeInterceptor{log: log}
}

// Serve serves l, the guest key's intercept listener, holding its connections to hosts, resolved by
// upstream over IPv4 alone and refusing what refused answers as it is asked (the guest's chain's
// refusals as they hold now), until ctx ends or the func it answers is called, which ends what it
// holds, closes l and returns once nothing of it runs. A guest it cannot serve has l closed at
// once, so its connections are refused.
func (n *NodeInterceptor) Serve(ctx context.Context, key string, hosts []string, upstream netip.AddrPort,
	refused func(netip.Addr) bool, l net.Listener,
) func() {
	reg := NewRegistry()
	d := Digest(sha256.Sum256([]byte("billet-node-guest:" + key)))
	log := n.log.With("guest", key)

	if refused == nil {
		refused = func(netip.Addr) bool { return true }
	}

	// NO LIST IS NO SESSION OF A NODE'S: an empty rule would be every public host.
	if len(hosts) == 0 {
		log.Warn("a browser session's gateway was asked for no list of allowed hosts; its connections are refused")

		_ = l.Close()

		return func() {}
	}

	g, err := New(Config{Registry: reg, Resolver: resolverAt(upstream), Held: refused, IPv4Only: true, Log: log})
	if err == nil {
		err = reg.Register("node", d, Rule{Hosts: hosts})
	}

	if err == nil && n.public != nil {
		g.public = n.public
	}

	if err != nil {
		log.Warn("a browser session's gateway could not be served; its connections are refused", "error", err)

		_ = l.Close()

		return func() {}
	}

	ctx, cancel := context.WithCancel(ctx)
	served := make(chan struct{})

	go func() {
		defer close(served)

		_ = g.ServeIntercepted(ctx, l, d) //nolint:errcheck // it ends when stopped, and its listener's close says nothing more
	}()

	var once atomic.Bool

	return func() {
		if !once.CompareAndSwap(false, true) {
			return
		}

		reg.Forget("node", d)
		cancel()
		<-served
		_ = l.Close()
	}
}

// resolverAt is a resolver asking upstream alone.
func resolverAt(upstream netip.AddrPort) *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, upstream.String())
		},
	}
}
