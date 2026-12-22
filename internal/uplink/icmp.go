package uplink

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"time"

	"golang.org/x/net/ipv4"
)

// Pinger sends one ICMP echo to each reflector per round over a raw socket,
// which needs CAP_NET_RAW: the shaper runs as root anyway, to change qdiscs.
type Pinger struct {
	conn       net.PacketConn
	id         uint16
	seq        uint16
	reflectors []string
	// gateway is the first hop asked beside the reflectors, empty for none;
	// targets is every address a round asks, each once.
	gateway string
	targets []string
	// ttl is conn's, set for the one probe that is to die at routerHop; router and
	// routerRTT are what answered the last round's, and how fast.
	ttl       *ipv4.PacketConn
	router    string
	routerRTT time.Duration
	routerDue bool
}

// routerHop is the hop past the gateway, the provider's first router on a site whose
// gateway is its only one. FOUND AFRESH EVERY TIME, by the echo that dies there, so
// a router that changes is never looked for: whichever one answers says its address.
//
// EVERY OTHER ROUND, ONCE A SECOND: a Linux router says an echo died there at most once a
// second to one host past a burst of six, so asked twice a second it goes half unheard
// (measured on Linux, 2026-12-22); asked once, a provider's first router answered every
// one of 120.
const (
	routerHop   = 2
	routerEvery = 2
)

// NewPinger opens the socket. Every reflector must be a literal IPv4 address,
// so a round never waits on a resolver that the full queue is also delaying,
// and so must the gateway, which is asked each round beside them when given.
func NewPinger(ctx context.Context, reflectors []string, gateway string) (*Pinger, error) {
	reflectors, gateway, targets, err := probeTargets(reflectors, gateway)
	if err != nil {
		return nil, err
	}

	conn, err := (&net.ListenConfig{}).ListenPacket(ctx, "ip4:icmp", "0.0.0.0")
	if err != nil {
		return nil, fmt.Errorf("open an ICMP socket (the shaper runs as root): %w", err)
	}

	// A RANDOM ECHO ID, so two shapers on one host, or a ping beside this one,
	// never take each other's answers.
	var id [2]byte
	if _, err := cryptorand.Read(id[:]); err != nil {
		conn.Close()

		return nil, fmt.Errorf("choose an echo id: %w", err)
	}

	return &Pinger{conn: conn, id: binary.BigEndian.Uint16(id[:]), reflectors: reflectors, gateway: gateway,
		targets: targets, ttl: ipv4.NewPacketConn(conn)}, nil
}

// reflectorAddrs is each reflector in the one spelling a reply's source takes,
// once. A reply is matched to its probe by that spelling, so a reflector named
// any other way (`::ffff:1.1.1.1` is IPv4 too) would never be answered and a
// reflector named twice would be counted twice.
func reflectorAddrs(reflectors []string) ([]string, error) {
	addrs := make([]string, 0, len(reflectors))

	for _, reflector := range reflectors {
		ip := net.ParseIP(reflector).To4()
		if ip == nil {
			return nil, fmt.Errorf("reflector %q is not an IPv4 address", reflector)
		}

		if !slices.Contains(addrs, ip.String()) {
			addrs = append(addrs, ip.String())
		}
	}

	if len(addrs) == 0 {
		return nil, errors.New("no reflector to measure the line against")
	}

	return addrs, nil
}

// probeTargets is what a round asks: the reflectors and the gateway, each in
// the spelling a reply's source takes, and every address once.
func probeTargets(reflectors []string, gateway string) ([]string, string, []string, error) {
	reflectors, err := reflectorAddrs(reflectors)
	if err != nil {
		return nil, "", nil, err
	}

	if gateway == "" {
		return reflectors, "", reflectors, nil
	}

	addrs, err := reflectorAddrs([]string{gateway})
	if err != nil {
		return nil, "", nil, fmt.Errorf("the gateway: %w", err)
	}

	// A GATEWAY THAT IS ALSO A REFLECTOR IS ASKED ONLY AS A REFLECTOR: in both
	// roles its unanswered probes would reach the reflectors' loss rule, which a
	// gateway's never may.
	if slices.Contains(reflectors, addrs[0]) {
		return reflectors, "", reflectors, nil
	}

	return reflectors, addrs[0], append(slices.Clone(reflectors), addrs[0]), nil
}

// setGateway asks gateway from the next round in place of the one asked now,
// none when empty, and reports whether that changed whom a round asks.
func (p *Pinger) setGateway(gateway string) (bool, error) {
	_, gateway, targets, err := probeTargets(p.reflectors, gateway)
	if err != nil || gateway == p.gateway {
		return false, err
	}

	p.gateway, p.targets = gateway, targets

	return true, nil
}

// Router is the provider's first router as the last Round found it, and whether that
// round asked.
func (p *Pinger) Router() (string, time.Duration, bool) { return p.router, p.routerRTT, p.routerDue }

// Close closes the socket.
func (p *Pinger) Close() error { return p.conn.Close() }

// Reflectors are the far end each round asks.
func (p *Pinger) Reflectors() []string { return p.reflectors }

// Gateway is the first hop each round also asks, empty for none.
func (p *Pinger) Gateway() string { return p.gateway }

// Round asks every reflector and the gateway once and waits up to wait for the
// answers. An answer that arrives later belongs to no round and is ignored.
func (p *Pinger) Round(ctx context.Context, wait time.Duration) (map[string]time.Duration, error) {
	p.seq++

	// THE ROUTER'S FIRST, SO ITS ANSWER IS IN BEFORE THE FURTHER ONES: a round never
	// waits for it alone.
	askedRouter, err := p.askRouter()
	if err != nil {
		return nil, err
	}

	sent := make(map[string]time.Time, len(p.targets))

	for _, target := range p.targets {
		addr := &net.IPAddr{IP: net.ParseIP(target)}
		at := time.Now()

		if _, err := p.conn.WriteTo(echo(p.id, p.seq), addr); err != nil {
			// ONE REFLECTOR UNREACHABLE IS AN UNANSWERED ONE, not a failed round: it
			// is a lost probe, which the loss rule weighs beside the others.
			continue
		}

		sent[target] = at
	}

	answered := make(map[string]time.Duration, len(sent))
	deadline := time.Now().Add(wait)
	buf := make([]byte, 1500)

	for len(answered) < len(sent) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if err := p.conn.SetReadDeadline(deadline); err != nil {
			return nil, fmt.Errorf("bound the ICMP read: %w", err)
		}

		n, from, err := p.conn.ReadFrom(buf)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("read an ICMP answer: %w", err)
		}

		ip, ok := from.(*net.IPAddr)
		if !ok {
			continue
		}

		if p.router == "" && isExpired(buf[:n], p.routerID(), p.seq) {
			p.router, p.routerRTT = ip.IP.String(), time.Since(askedRouter)

			continue
		}

		at, asked := sent[ip.IP.String()]
		if !asked || !isReply(buf[:n], p.id, p.seq) {
			continue
		}

		answered[ip.IP.String()] = time.Since(at)
	}

	return answered, nil
}

// routerID is the router probe's echo id, not the reflectors': both go to the same
// address, and a gateway that translates addresses tells two flows apart by it.
func (p *Pinger) routerID() uint16 { return p.id ^ 0x8000 }

// askRouter sends, in a round that asks, the first reflector an echo that dies at routerHop, and forgets who
// answered the last. A HOP LIMIT NOT PUT BACK fails the round: every reflector's probe
// after it would die on the way and read as a line dropping everything.
func (p *Pinger) askRouter() (time.Time, error) {
	p.router, p.routerRTT, p.routerDue = "", 0, p.seq%routerEvery == 0
	if !p.routerDue {
		return time.Time{}, nil
	}

	usual, err := p.ttl.TTL()
	if err != nil {
		return time.Time{}, fmt.Errorf("read the ICMP socket's hop limit: %w", err)
	}

	if err := p.ttl.SetTTL(routerHop); err != nil {
		return time.Time{}, fmt.Errorf("set the ICMP socket's hop limit: %w", err)
	}

	at := time.Now()
	if _, err := p.conn.WriteTo(echo(p.routerID(), p.seq), &net.IPAddr{IP: net.ParseIP(p.reflectors[0])}); err != nil {
		// UNSENT IS UNANSWERED, as a reflector's is.
		at = time.Time{}
	}

	if err := p.ttl.SetTTL(usual); err != nil {
		return time.Time{}, fmt.Errorf("put back the ICMP socket's hop limit: %w", err)
	}

	return at, nil
}

// isExpired reports whether msg says the echo with this id and sequence died on the
// way: time exceeded in transit, quoting the packet's IP header and its first eight
// bytes.
func isExpired(msg []byte, id, seq uint16) bool {
	const header = 8
	if len(msg) < header+20 || msg[0] != 11 || msg[1] != 0 {
		return false
	}

	quoted := msg[header:]

	size := int(quoted[0]&0x0f) * 4
	if quoted[0]>>4 != 4 || size < 20 || quoted[9] != 1 || len(quoted) < size+8 {
		return false
	}

	sent := quoted[size:]

	return sent[0] == 8 && binary.BigEndian.Uint16(sent[4:]) == id && binary.BigEndian.Uint16(sent[6:]) == seq
}

// echo is an ICMP echo request with this id and sequence and no payload.
func echo(id, seq uint16) []byte {
	msg := make([]byte, 8)
	msg[0] = 8 // echo request
	binary.BigEndian.PutUint16(msg[4:], id)
	binary.BigEndian.PutUint16(msg[6:], seq)
	binary.BigEndian.PutUint16(msg[2:], checksum(msg))

	return msg
}

// isReply reports whether msg is the echo reply to this id and sequence. A raw
// IPv4 socket on Linux hands back the ICMP message without its IP header.
func isReply(msg []byte, id, seq uint16) bool {
	return len(msg) >= 8 && msg[0] == 0 && msg[1] == 0 &&
		binary.BigEndian.Uint16(msg[4:]) == id && binary.BigEndian.Uint16(msg[6:]) == seq
}

func checksum(b []byte) uint16 {
	var sum uint32

	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}

	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}

	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}

	return ^uint16(sum)
}
