package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// gatewayKeyName is the gateway's key under its state directory, made at its first start and never
// replaced: a session's grant pins its public key, so a new key ends every session's way out.
const gatewayKeyName = "key.pem"

// maxGatewayKey bounds the key file read back.
const maxGatewayKey = 8 << 10

// ServeGateway runs `billet gateway serve`: the deployment's gateway for managed browser sessions
// (ADR-057), its sessions' TLS listener under its own key and its nodes' control socket, until ctx
// ends. It runs as an account of its own, never root's or the node's, since its nodes trust its
// socket by its account and every session's traffic passes through it. ready, if any, is told once
// both its listeners are bound (systemd's READY=1), and its failure ends the gateway.
func ServeGateway(ctx context.Context, cfg *config.GatewayConfig, log *slog.Logger, ready func() error) error {
	switch uid := os.Geteuid(); {
	case uid == 0:
		return errors.New("billet gateway serve: it runs as an account of its own, never root's")
	case cfg.NodeUID != nil && uid == *cfg.NodeUID:
		return errors.New("billet gateway serve: it runs as an account of its own, never the node's it admits")
	}

	return serveGateway(ctx, cfg, log, ready)
}

// serveGateway is ServeGateway past its account's check, which a test, the gateway and the node at
// once, is let past.
func serveGateway(ctx context.Context, cfg *config.GatewayConfig, log *slog.Logger, ready func() error) error {
	if cfg.NodeUID == nil {
		return errors.New("billet gateway serve: node_uid names no account")
	}

	nodeUID := *cfg.NodeUID

	cert, identity, err := gatewayKey(cfg.StateDir)
	if err != nil {
		return err
	}

	deny, err := gatewayDeny(cfg)
	if err != nil {
		return err
	}

	resolvers := make([]netip.AddrPort, 0, len(cfg.Resolvers))
	for _, r := range cfg.Resolvers {
		ap, err := netip.ParseAddrPort(r)
		if err != nil {
			return fmt.Errorf("billet gateway: resolver %q: %w", r, err)
		}

		// PUBLIC BY THE RULE ITS SESSIONS ARE HELD TO, which names more than the config's: a NAT64
		// address could reach a VPC's resolver.
		if !browsergateway.Public(ap.Addr()) {
			return fmt.Errorf("billet gateway: resolver %q is not a public address", r)
		}

		resolvers = append(resolvers, ap)
	}

	reg := browsergateway.NewRegistry()

	gw, err := browsergateway.New(browsergateway.Config{Registry: reg, Resolver: gatewayResolver(resolvers), Deny: deny, Log: log,
		ProbeOrigin: cfg.EdgeOrigin})
	if err != nil {
		return err
	}

	control, err := gatewayControlListener(ctx, cfg.ControlSocket)
	if err != nil {
		return err
	}

	sessions, err := tls.Listen("tcp", cfg.Listen, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	if err != nil {
		_ = control.Close()

		return fmt.Errorf("billet gateway: listen for sessions on %s: %w", cfg.Listen, err)
	}

	log.Info("the gateway serves", "listen", cfg.Listen, "control", cfg.ControlSocket, "identity", fmt.Sprintf("%x", identity))

	// READY ONLY ONCE BOTH ARE BOUND: a node's connection is queued from here, never refused.
	if ready != nil {
		if err := ready(); err != nil {
			_ = control.Close()
			_ = sessions.Close()

			return fmt.Errorf("billet gateway: tell the service manager it is ready: %w", err)
		}
	}

	cs := &browsergateway.ControlServer{Registry: reg, Identity: identity, Admit: func(uid int) bool { return uid == nodeUID }, Log: log,
		Refusals: func(ctx context.Context, public []netip.Addr) []browsergateway.Refusal {
			return browsergateway.ProveRefusals(ctx, gatewayRefusalTargets(hostAddresses(), public), 2*time.Second)
		}}

	// A SESSION'S EGRESS PROBE, PRESENTED FROM THIS UNIT (#1565) as a session's traffic leaves, only
	// at the edge its file names: with none, a probe is answered that it names none.
	if cfg.EdgeOrigin != "" {
		cs.Probe = gw.ProbeEgress
	}

	// EITHER'S END ENDS BOTH: a gateway that cannot take a node's registrations serves no session.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg   sync.WaitGroup
		errs [2]error
	)

	wg.Go(func() { errs[0] = gw.Serve(ctx, sessions); cancel() })
	wg.Go(func() { errs[1] = cs.Serve(ctx, control); cancel() })
	wg.Wait()

	return errors.Join(errs[:]...)
}

// gatewayKey is the gateway's key, made under dir at its first start and read back at every other,
// a certificate for it made at each start (a session's grant pins the key alone, never a name or an
// authority), and the identity a grant pins: the SHA-256 of its public key.
func gatewayKey(dir string) (tls.Certificate, [32]byte, error) {
	var identity [32]byte

	if err := (durablefile.Installer{}).MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, identity, fmt.Errorf("billet gateway: its state directory: %w", err)
	}

	// ITS OWN DIRECTORY, writable by no other account: one that could remove its key could have
	// every session's grant pin a key the gateway no longer holds.
	switch info, err := os.Lstat(dir); {
	case err != nil:
		return tls.Certificate{}, identity, fmt.Errorf("billet gateway: its state directory: %w", err)
	case !info.IsDir():
		return tls.Certificate{}, identity, fmt.Errorf("billet gateway: %s is not a directory: a link is not its own", dir)
	case info.Mode().Perm()&0o022 != 0:
		return tls.Certificate{}, identity, fmt.Errorf("billet gateway: %s may be changed by another account", dir)
	default:
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
			return tls.Certificate{}, identity, fmt.Errorf("billet gateway: %s is not this account's", dir)
		}
	}

	path := filepath.Join(dir, gatewayKeyName)

	key, err := readGatewayKey(path)
	if errors.Is(err, fs.ErrNotExist) {
		key, err = makeGatewayKey(dir)

		// TWO STARTS AT ONCE: the one whose key landed second reads the one that did.
		if errors.Is(err, fs.ErrExist) {
			key, err = readGatewayKey(path)
		}
	}

	if err != nil {
		return tls.Certificate{}, identity, err
	}

	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return tls.Certificate{}, identity, fmt.Errorf("billet gateway: its public key: %w", err)
	}

	identity = sha256.Sum256(spki)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "billet gateway"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, identity, fmt.Errorf("billet gateway: its certificate: %w", err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, identity, nil
}

// readGatewayKey reads the key at path: a regular file, followed by no link, of the gateway's own
// account and no other's to read.
func readGatewayKey(path string) (*ecdsa.PrivateKey, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("billet gateway: %s may be read by another account", path)
	}

	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("billet gateway: %s is not this account's", path)
	}

	raw, err := regularfile.ReadAllLimited(f, path, maxGatewayKey)
	if err != nil {
		return nil, err
	}

	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "EC PRIVATE KEY" || len(rest) != 0 {
		return nil, fmt.Errorf("billet gateway: %s is not one EC private key", path)
	}

	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("billet gateway: %s: %w", path, err)
	}

	return key, nil
}

// makeGatewayKey makes the gateway's key under dir, once: a second start that finds one never
// replaces it.
func makeGatewayKey(dir string) (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("billet gateway: make its key: %w", err)
	}

	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("billet gateway: its key: %w", err)
	}

	if _, err := (durablefile.Installer{}).InstallNew(dir, gatewayKeyName, 0o600, func(w io.Writer) error {
		return pem.Encode(w, &pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	}); err != nil {
		return nil, fmt.Errorf("billet gateway: keep its key: %w", err)
	}

	return key, nil
}

// gatewayControlListener is the control socket: the one systemd hands a socket-activated gateway
// (LISTEN_PID this process, LISTEN_FDS one, at descriptor 3), else one it binds at path, a stale
// socket of its own there removed first.
func gatewayControlListener(ctx context.Context, path string) (*net.UnixListener, error) {
	if os.Getenv("LISTEN_PID") == strconv.Itoa(os.Getpid()) {
		if os.Getenv("LISTEN_FDS") != "1" {
			return nil, errors.New("billet gateway: systemd handed it other than one socket")
		}

		_ = os.Unsetenv("LISTEN_PID")
		_ = os.Unsetenv("LISTEN_FDS")
		_ = os.Unsetenv("LISTEN_FDNAMES")

		f := os.NewFile(3, "control")
		l, err := net.FileListener(f)
		_ = f.Close()

		if err != nil {
			return nil, fmt.Errorf("billet gateway: the socket systemd handed it: %w", err)
		}

		ul, ok := l.(*net.UnixListener)
		if !ok || ul.Addr().Network() != "unix" || ul.Addr().String() != path || !listening(ul) {
			_ = l.Close()

			return nil, fmt.Errorf("billet gateway: systemd handed it a socket that is not a Unix stream at %s", path)
		}

		return ul, nil
	}

	// ITS DIRECTORY ROOT'S OR ITS OWN, WRITABLE BY NO OTHER ACCOUNT: one another could write could
	// swap the socket for a link between its bind and its chmod, or for another socket.
	if err := ownDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}

	// A STALE SOCKET OF ITS OWN, AND NOTHING ELSE, is removed: a file that is not a socket, or one
	// another account holds, is left and refuses the start.
	if info, err := os.Lstat(path); err == nil { //nolint:gosec // the control socket its operator configured
		st, ok := info.Sys().(*syscall.Stat_t)
		if info.Mode()&fs.ModeSocket == 0 || !ok || int(st.Uid) != os.Geteuid() {
			return nil, fmt.Errorf("billet gateway: %s holds something that is not its own socket", path)
		}

		if err := os.Remove(path); err != nil { //nolint:gosec // the control socket its operator configured
			return nil, fmt.Errorf("billet gateway: remove its stale socket: %w", err)
		}
	}

	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("billet gateway: listen on %s: %w", path, err)
	}

	// ANY ACCOUNT MAY CONNECT, whatever the umask: the kernel's word on its peer is the gate.
	if err := os.Chmod(path, 0o666); err != nil { //nolint:gosec // the control socket its operator configured
		_ = l.Close()

		return nil, fmt.Errorf("billet gateway: open its socket to its nodes: %w", err)
	}

	return l.(*net.UnixListener), nil //nolint:errcheck // a unix listen answers a *net.UnixListener
}

// gatewayResolver resolves through resolvers alone, never the host's stub: each lookup's queries go
// to the next of them in turn. Go's resolver still reads the host's /etc/hosts first, so the
// gateway's host keeps no name there a session could be sent to; a name is asked fully qualified,
// so no search domain applies.
func gatewayResolver(resolvers []netip.AddrPort) *net.Resolver {
	var next atomic.Uint64

	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			ap := resolvers[next.Add(1)%uint64(len(resolvers))]

			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, ap.String())
		},
	}
}

// gatewayDeny is what no session reaches: the prefixes cfg denies, and always the gateway's own
// address, whatever it names, so no session reaches the gateway back.
func gatewayDeny(cfg *config.GatewayConfig) ([]netip.Prefix, error) {
	listen, err := netip.ParseAddrPort(cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("billet gateway: listen %q: %w", cfg.Listen, err)
	}

	own := listen.Addr().Unmap()
	deny := make([]netip.Prefix, 0, len(cfg.Deny)+1)
	deny = append(deny, netip.PrefixFrom(own, own.BitLen()))

	for _, d := range cfg.Deny {
		p, err := netip.ParsePrefix(d)
		if err != nil {
			return nil, fmt.Errorf("billet gateway: deny %q: %w", d, err)
		}

		deny = append(deny, p)
	}

	return deny, nil
}

// ownDirectory refuses dir unless it is a directory root's or this account's that no other account
// may write, and every directory above it is root's and writable by no other account unless
// sticky, as a node's proof of the socket holds them; none of them a link. Another account able
// to rename any of them could put a directory of its own in the socket's place between the check
// and the chmod.
func ownDirectory(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return fmt.Errorf("billet gateway: %s is not an absolute, clean path", dir)
	}

	for d, first := dir, true; ; d, first = filepath.Dir(d), false {
		info, err := os.Lstat(d) //nolint:gosec // the control socket its operator configured
		if err != nil {
			return fmt.Errorf("billet gateway: its control socket's directory: %w", err)
		}

		st, ok := info.Sys().(*syscall.Stat_t)
		writable := info.Mode().Perm()&0o022 != 0

		switch {
		case !info.IsDir() || !ok:
			return fmt.Errorf("billet gateway: %s is not a directory", d)
		case first && st.Uid != 0 && int(st.Uid) != os.Geteuid():
			return fmt.Errorf("billet gateway: %s is another account's", d)
		case !first && st.Uid != 0:
			return fmt.Errorf("billet gateway: %s is not root's, as every directory above the socket's must be", d)
		case writable && (first || info.Mode()&fs.ModeSticky == 0):
			return fmt.Errorf("billet gateway: %s may be changed by another account", d)
		}

		if d == filepath.Dir(d) {
			return nil
		}
	}
}

// listening is whether l's socket listens, as the kernel says: systemd's stream socket always does,
// and anything else it could be handed refuses the start. Linux's alone to say: macOS declares
// SO_ACCEPTCONN and answers it ENOPROTOOPT, so off Linux, where activation is no systemd's, it is
// never one. Untagged, as internal/app's assembly audit requires of every file it reads.
func listening(l *net.UnixListener) bool {
	if runtime.GOOS != "linux" {
		return false
	}

	rc, err := l.SyscallConn()
	if err != nil {
		return false
	}

	var (
		on    int
		opErr error
	)

	if err := rc.Control(func(fd uintptr) {
		on, opErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN)
	}); err != nil || opErr != nil {
		return false
	}

	return on == 1
}

// gatewayRefusalTargets is what a gateway proves it cannot reach (ADR-057), from inside its own
// unit: the instance metadata service (its IPv4 and IPv6 addresses) and AWS's resolver beside it,
// loopback, every address of this host's own, the public ones its node names, and billet's state.
// What it says of each names no address of this host's, which is named nowhere off it (#1437).
func gatewayRefusalTargets(own, public []netip.Addr) browsergateway.RefusalTargets {
	t := browsergateway.RefusalTargets{
		Dials: []browsergateway.RefusalDial{
			{What: "the instance metadata service", Addr: netip.MustParseAddrPort("169.254.169.254:80")},
			{What: "the instance metadata service over IPv6", Addr: netip.MustParseAddrPort("[fd00:ec2::254]:80")},
			{What: "AWS's resolver", Addr: netip.MustParseAddrPort("169.254.169.253:53")},
			{What: "loopback", Addr: netip.MustParseAddrPort("127.0.0.1:22")},
			{What: "loopback over IPv6", Addr: netip.MustParseAddrPort("[::1]:22")},
		},
		// THE STATE THE UNIT MAKES INACCESSIBLE (deploy/billet-gateway.service), each proved unread.
		Paths: []string{"/var/lib/billet", "/etc/billet", "/run/billet", "/srv/jailer"},
	}

	for i, a := range own {
		t.Dials = append(t.Dials, browsergateway.RefusalDial{What: fmt.Sprintf("this host's address %d", i+1),
			Addr: netip.AddrPortFrom(a, 22)})
	}

	for i, a := range public {
		t.Dials = append(t.Dials, browsergateway.RefusalDial{What: fmt.Sprintf("this host's public address %d", i+1),
			Addr: netip.AddrPortFrom(a, 443)})
	}

	return t
}

// hostAddresses is every unicast address on this host's own interfaces, loopback and link-local
// aside, which the fixed targets and the unit's own denial cover; none read is none proved.
func hostAddresses() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}

	var out []netip.Addr

	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}

		addr, ok := netip.AddrFromSlice(ipnet.IP)
		if !ok {
			continue
		}

		addr = addr.Unmap()
		if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
			continue
		}

		out = append(out, addr)
	}

	return out
}
