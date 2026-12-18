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
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// errNotAKey is a key file read whole that holds no key: its bytes, never its directory, ownership
// or mode, are at fault.
var errNotAKey = errors.New("it holds no key")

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
func ServeGateway(ctx context.Context, cfg *config.GatewayConfig, log *slog.Logger, run GatewayRun) error {
	switch uid := os.Geteuid(); {
	case uid == 0:
		return errors.New("billet gateway serve: it runs as an account of its own, never root's")
	case cfg.NodeUID != nil && uid == *cfg.NodeUID:
		return errors.New("billet gateway serve: it runs as an account of its own, never the node's it admits")
	}

	// ITS RELOADS HELD TO THE SAME ACCOUNT RULE its start was.
	run.accountChecked = true

	return serveGateway(ctx, cfg, log, run)
}

// GatewayRun is what a gateway's process hands it beside its file: Ready, if any, is told once its
// listeners are bound; Reloads delivers each operator's reload (`systemctl reload billet-gateway`,
// SIGHUP), at which Reread reads its file again and the nodes its remote control channel admits are
// replaced (#2200). Nothing else of a reread file is taken up before a restart.
type GatewayRun struct {
	Ready   func() error
	Reloads <-chan struct{}
	Reread  func() (*config.GatewayConfig, error)

	// accountChecked says the start held the gateway to the account rule, so its reloads are too;
	// ServeGateway sets it, and a test let past the rule is not.
	accountChecked bool
}

// serveGateway is ServeGateway past its account's check, which a test, the gateway and the node at
// once, is let past.
func serveGateway(ctx context.Context, cfg *config.GatewayConfig, log *slog.Logger, run GatewayRun) error {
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

	resolvers, err := gatewayResolvers(cfg)
	if err != nil {
		return err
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

	remote, remoteL, err := gatewayRemote(cfg, cert)
	if err != nil {
		_ = control.Close()
		_ = sessions.Close()

		return err
	}

	// ITS HOST'S ADDRESSES COUNTED, which its refusals dial: a unit that keeps it from reading them
	// is said at once, as well as in every proof.
	own, ownErr := hostAddresses()
	if ownErr != nil {
		log.Warn("the gateway cannot read its host's addresses, so it cannot prove it reaches none of them", "error", ownErr)
	}

	log.Info("the gateway serves", "listen", cfg.Listen, "control", cfg.ControlSocket, "control_listen", cfg.ControlListen,
		"nodes", len(cfg.Nodes), "host_addresses", len(own), "identity", fmt.Sprintf("%x", identity))

	// READY ONLY ONCE EVERY LISTENER IS BOUND: a node's connection is queued from here, never refused.
	if run.Ready != nil {
		if err := run.Ready(); err != nil {
			_ = control.Close()
			_ = sessions.Close()

			if remoteL != nil {
				_ = remoteL.Close()
			}

			return fmt.Errorf("billet gateway: tell the service manager it is ready: %w", err)
		}
	}

	// THE FILE IT RUNS: its start's, its nodes and public addresses replaced at each reload that
	// takes them up, whose digests its host's converge asks (#2200).
	running := &gatewayRunning{}
	if err := running.set(cfg); err != nil {
		_ = control.Close()
		_ = sessions.Close()

		if remoteL != nil {
			_ = remoteL.Close()
		}

		return err
	}

	cs := &browsergateway.ControlServer{Registry: reg, Identity: identity, Admit: func(uid int) bool { return uid == nodeUID }, Log: log,
		Remote:   remote,
		Refusals: gatewayRefusals,
		Applied:  running.digests}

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
		errs [3]error
	)

	wg.Go(func() { errs[0] = gw.Serve(ctx, sessions); cancel() })
	wg.Go(func() { errs[1] = cs.Serve(ctx, control); cancel() })

	if remoteL != nil {
		wg.Go(func() { errs[2] = cs.ServeTLS(ctx, remoteL); cancel() })
	}

	// A RELOAD ENDS NOTHING: it runs until the others have.
	wg.Go(func() { gatewayReloads(ctx, cfg, run, remote, reg, log, running) })
	wg.Wait()

	return errors.Join(errs[:]...)
}

// CheckGateway is whether the gateway would take cfg at its start, beyond its file's own validation:
// each resolver public by the rule its sessions are held to, and its deny prefixes. `billet gateway
// check` and the unit's reload ask it.
func CheckGateway(cfg *config.GatewayConfig) error {
	return checkGatewayAs(cfg, os.Geteuid())
}

// checkGatewayAs is CheckGateway run as euid: an account other than root's that is the node's it
// admits is refused, as ServeGateway refuses to run as it, so a reload checked by the gateway's own
// account never takes a file its next start would refuse. Root's, an operator's check, is not judged.
func checkGatewayAs(cfg *config.GatewayConfig, euid int) error {
	if euid != 0 && cfg.NodeUID != nil && euid == *cfg.NodeUID {
		return errors.New("billet gateway: node_uid is this gateway's own account, which it never runs as")
	}

	if _, err := gatewayDeny(cfg); err != nil {
		return err
	}

	if _, err := gatewayPublic(cfg); err != nil {
		return err
	}

	_, err := gatewayResolvers(cfg)

	return err
}

// gatewayResolvers is cfg's resolvers, each public by the rule its sessions are held to, which names
// more than the config's: a NAT64 address could reach a VPC's resolver.
func gatewayResolvers(cfg *config.GatewayConfig) ([]netip.AddrPort, error) {
	resolvers := make([]netip.AddrPort, 0, len(cfg.Resolvers))

	for _, r := range cfg.Resolvers {
		ap, err := netip.ParseAddrPort(r)
		if err != nil {
			return nil, fmt.Errorf("billet gateway: resolver %q: %w", r, err)
		}

		if !browsergateway.Public(ap.Addr()) {
			return nil, fmt.Errorf("billet gateway: resolver %q is not a public address", r)
		}

		resolvers = append(resolvers, ap)
	}

	return resolvers, nil
}

// gatewayRemote is the gateway's remote control channel (#2200), when its file names one: the nodes
// it admits, and its listener, TLS 1.3 under the gateway's key, every peer asked for a certificate
// and admitted by its key alone, after its handshake, at each connection, never by a ticket from an
// earlier one.
func gatewayRemote(cfg *config.GatewayConfig, cert tls.Certificate) (*browsergateway.Admission, net.Listener, error) {
	if cfg.ControlListen == "" {
		return nil, nil, nil
	}

	public, err := gatewayPublic(cfg)
	if err != nil {
		return nil, nil, err
	}

	l, err := tls.Listen("tcp", cfg.ControlListen, &tls.Config{
		Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("billet gateway: listen for nodes on %s: %w", cfg.ControlListen, err)
	}

	return browsergateway.NewAdmission(cfg.AdmittedKeys(), public), l, nil
}

// gatewayPublic is cfg's public addresses, which its file's validation held to IP literals.
func gatewayPublic(cfg *config.GatewayConfig) ([]netip.Addr, error) {
	out := make([]netip.Addr, 0, len(cfg.PublicAddresses))

	for _, a := range cfg.PublicAddresses {
		addr, err := netip.ParseAddr(a)
		if err != nil {
			return nil, fmt.Errorf("billet gateway: public_addresses %q: %w", a, err)
		}

		// PUBLIC BY THE RULE ITS SESSIONS ARE HELD TO, which names more than the config's: a refusal
		// proved against an address no host holds proves nothing of this one's.
		if !browsergateway.Public(addr) {
			return nil, fmt.Errorf("billet gateway: public_addresses %q is not a public address", a)
		}

		out = append(out, addr)
	}

	return out, nil
}

// gatewayReloads takes up each reload run delivers until ctx ends: the nodes and public addresses
// its file names now replace those remote admitted, each session of a node it no longer names
// forgotten. A file it cannot read or that is not one keeps what it admitted, said loudly; a change
// to anything else is said to need a restart, and is not taken up.
func gatewayReloads(ctx context.Context, cfg *config.GatewayConfig, run GatewayRun,
	remote *browsergateway.Admission, reg *browsergateway.Registry, log *slog.Logger, running *gatewayRunning,
) {
	if run.Reloads == nil || run.Reread == nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-run.Reloads:
		}

		// A RELOAD UNDER WAY IS WAITED FOR by an applied request (#2200), from its read through what
		// it publishes, so the gateway never says a file it no longer admits by.
		func() {
			defer running.reloading()()

			gatewayReload(cfg, run, remote, reg, log, running)
		}()
	}
}

// gatewayReload takes up one reload: the nodes and public addresses its file names now replace those
// remote admitted, and the file the gateway runs says them.
func gatewayReload(cfg *config.GatewayConfig, run GatewayRun, remote *browsergateway.Admission,
	reg *browsergateway.Registry, log *slog.Logger, running *gatewayRunning,
) {
	next, err := run.Reread()
	if err != nil {
		log.Error("the gateway's reload could not read its file, so it admits the nodes it admitted", "error", err)

		return
	}

	// THE CHECKS OF ITS START, as `billet gateway check` makes them: a file the unit's reload would
	// refuse is never taken by a signal sent another way.
	euid := 0
	if run.accountChecked {
		euid = os.Geteuid()
	}

	if err := checkGatewayAs(next, euid); err != nil {
		log.Error("the gateway's reload read a file its start would refuse, so it admits the nodes it admitted",
			"error", err)

		return
	}

	if stale := gatewayRestartFields(cfg, next); len(stale) > 0 {
		log.Warn("the gateway's reload takes up only its nodes and public addresses: the rest waits for a restart",
			"changed", stale)
	}

	if remote == nil {
		log.Info("the gateway's reload read its file; it serves no remote control channel, so admits no node "+
			"from another host before a restart", "nodes", len(next.Nodes))

		return
	}

	public, err := gatewayPublic(next)
	if err != nil {
		log.Error("the gateway's reload could not read its public addresses, so it admits the nodes it admitted",
			"error", err)

		return
	}

	removed := remote.Replace(reg, next.AdmittedKeys(), public)

	took := *cfg
	took.Nodes, took.PublicAddresses = next.Nodes, next.PublicAddresses

	// A FILE IT TOOK BUT CANNOT SAY leaves it saying the last one, which its host's converge
	// reads as a reload not taken, and says so.
	if err := running.set(&took); err != nil {
		log.Error("the gateway took its reload's nodes and cannot say the file it runs", "error", err)
	}

	log.Info("the gateway's reload read its file, and admits its nodes", "nodes", len(next.Nodes), "removed", removed)
}

// gatewayRestartFields is each field of next, by its key, other than those a reload takes up, that
// differs from cfg's.
func gatewayRestartFields(cfg, next *config.GatewayConfig) []string {
	var out []string

	a, b := reflect.ValueOf(*cfg), reflect.ValueOf(*next)
	for i := range a.NumField() {
		key, _, _ := strings.Cut(a.Type().Field(i).Tag.Get("yaml"), ",")
		if key == "nodes" || key == "public_addresses" {
			continue
		}

		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			out = append(out, key)
		}
	}

	return out
}

// gatewayKey is the gateway's key, made under dir at its first start and read back at every other,
// a certificate for it made at each start (a session's grant pins the key alone, never a name or an
// authority), and the identity a grant pins: the SHA-256 of its public key.
func gatewayKey(dir string) (tls.Certificate, [32]byte, error) {
	return ownKey(dir, gatewayKeyName, "billet gateway", x509.ExtKeyUsageServerAuth, true)
}

// ownKey is the key at dir/name, and a certificate of it this run presents, with the SHA-256 of its
// public key: dir is this account's alone, the key this account's and nobody else's to read. When
// create, a key absent is made and kept; otherwise its absence is fs.ErrNotExist. who names it in an
// error.
func ownKey(dir, name, who string, usage x509.ExtKeyUsage, create bool) (tls.Certificate, [32]byte, error) {
	var identity [32]byte

	if create {
		if err := (durablefile.Installer{}).MkdirAll(dir, 0o700); err != nil {
			return tls.Certificate{}, identity, fmt.Errorf(who+": its state directory: %w", err)
		}
	}

	// ITS OWN DIRECTORY, writable by no other account: one that could remove its key could have
	// every session's grant pin a key the gateway no longer holds.
	switch info, err := os.Lstat(dir); {
	case err != nil:
		return tls.Certificate{}, identity, fmt.Errorf(who+": its state directory: %w", err)
	case !info.IsDir():
		return tls.Certificate{}, identity, fmt.Errorf(who+": %s is not a directory: a link is not its own", dir)
	case info.Mode().Perm()&0o022 != 0:
		return tls.Certificate{}, identity, fmt.Errorf(who+": %s may be changed by another account", dir)
	default:
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
			return tls.Certificate{}, identity, fmt.Errorf(who+": %s is not this account's", dir)
		}
	}

	path := filepath.Join(dir, name)

	key, err := readGatewayKey(path, who)
	if errors.Is(err, fs.ErrNotExist) && create {
		key, err = makeGatewayKey(dir, name, who)

		// TWO STARTS AT ONCE: the one whose key landed second reads the one that did.
		if errors.Is(err, fs.ErrExist) {
			key, err = readGatewayKey(path, who)
		}
	}

	if err != nil {
		return tls.Certificate{}, identity, err
	}

	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return tls.Certificate{}, identity, fmt.Errorf(who+": its public key: %w", err)
	}

	identity = sha256.Sum256(spki)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: who},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, identity, fmt.Errorf(who+": its certificate: %w", err)
	}

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, identity, nil
}

// readGatewayKey reads the key at path: a regular file, followed by no link, of the gateway's own
// account and no other's to read.
func readGatewayKey(path, who string) (*ecdsa.PrivateKey, error) {
	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf(who+": %s may be read by another account", path)
	}

	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf(who+": %s is not this account's", path)
	}

	raw, err := regularfile.ReadAllLimited(f, path, maxGatewayKey)
	if err != nil {
		return nil, err
	}

	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "EC PRIVATE KEY" || len(rest) != 0 {
		return nil, fmt.Errorf(who+": %s is not one EC private key: %w", path, errNotAKey)
	}

	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf(who+": %s: %w: %w", path, errNotAKey, err)
	}

	return key, nil
}

// makeGatewayKey makes the gateway's key under dir, once: a second start that finds one never
// replaces it.
func makeGatewayKey(dir, name, who string) (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf(who+": make its key: %w", err)
	}

	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf(who+": its key: %w", err)
	}

	if _, err := (durablefile.Installer{}).InstallNew(dir, name, 0o600, func(w io.Writer) error {
		return pem.Encode(w, &pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	}); err != nil {
		return nil, fmt.Errorf(who+": keep its key: %w", err)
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
// gatewayPublicRefusal and gatewayOwnAddressRefusal begin the name of each refusal of the host's
// public addresses and of its own interfaces' addresses.
const (
	gatewayPublicRefusal     = "this host's public address"
	gatewayOwnAddressRefusal = "this host's address"
)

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
		t.Dials = append(t.Dials, browsergateway.RefusalDial{What: fmt.Sprintf(gatewayOwnAddressRefusal+" %d", i+1),
			Addr: netip.AddrPortFrom(a, 22)})
	}

	for i, a := range public {
		t.Dials = append(t.Dials, browsergateway.RefusalDial{What: fmt.Sprintf(gatewayPublicRefusal+" %d", i+1),
			Addr: netip.AddrPortFrom(a, 443)})
	}

	return t
}

// gatewayRefusals is what the gateway proves it cannot reach, beside public: its host's own
// addresses among it, and, where it could not read them, a refusal saying so, which is never held,
// since none read is none proved.
func gatewayRefusals(ctx context.Context, public []netip.Addr) []browsergateway.Refusal {
	own, err := hostAddresses()

	out := browsergateway.ProveRefusals(ctx, gatewayRefusalTargets(own, public), 2*time.Second)
	if err != nil {
		out = append(out, browsergateway.Refusal{What: gatewayOwnRefusal, Verdict: browsergateway.RefusalCouldNotTell})
	}

	return out
}

// gatewayOwnRefusal is the refusal of a host's own addresses it could not read.
const gatewayOwnRefusal = "this host's own addresses, which it could not read"

// hostAddresses is every unicast address on this host's own interfaces, loopback and link-local
// aside, which the fixed targets and the unit's own denial cover. Go reads them over a netlink
// socket, which a unit's RestrictAddressFamilies must allow (AF_NETLINK; without it none is read,
// measured 2026-12-17 on systemd 255), so an error is could-not-tell, never none.
func hostAddresses() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("this host's addresses: %w", err)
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

	return out, nil
}

// GatewayHeld is how many sessions the gateway on this host holds, every node's, asked on its own
// control socket held by account (#2200): what a restart of it would end, which its host's converge
// reads before it restarts the gateway. An answer that does not say, or a socket not proved the
// gateway's, is an error, never none.
func GatewayHeld(ctx context.Context, socket, account string) (int, error) {
	uid, err := gatewayUID(account)
	if err != nil {
		return 0, err
	}

	return browsergateway.NewControl(socket, uid).Held(ctx)
}

// gatewayRunning is the file a gateway runs, as its digests: its start's, its nodes and public
// addresses its last reload's that took them up.
type gatewayRunning struct {
	// busy is held by a reload from its read through what it publishes, and taken to read by an
	// applied request, which so never answers what a reload under way is replacing.
	busy          sync.RWMutex
	mu            sync.Mutex
	full, restart [32]byte
}

// reloading holds the record for a reload under way, and is what lets it go.
func (r *gatewayRunning) reloading() func() {
	r.busy.Lock()

	return r.busy.Unlock
}

func (r *gatewayRunning) set(cfg *config.GatewayConfig) error {
	full, restart, err := cfg.Digests()
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.full, r.restart = full, restart

	return nil
}

func (r *gatewayRunning) digests() ([32]byte, [32]byte) {
	r.busy.RLock()
	defer r.busy.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.full, r.restart
}

// GatewayApplied is the digests of the file the gateway on this host runs, asked on its own control
// socket held by account (#2200): its host's converge compares them with its file's to know whether
// the gateway took it. An answer that does not say, or a socket not proved the gateway's, is an
// error.
func GatewayApplied(ctx context.Context, socket, account string) ([32]byte, [32]byte, error) {
	uid, err := gatewayUID(account)
	if err != nil {
		return [32]byte{}, [32]byte{}, err
	}

	return browsergateway.NewControl(socket, uid).Applied(ctx)
}
