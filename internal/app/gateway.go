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
// ends.
func ServeGateway(ctx context.Context, cfg *config.GatewayConfig, log *slog.Logger) error {
	cert, identity, err := gatewayKey(cfg.StateDir)
	if err != nil {
		return err
	}

	deny := make([]netip.Prefix, 0, len(cfg.Deny))
	for _, d := range cfg.Deny {
		p, err := netip.ParsePrefix(d)
		if err != nil {
			return fmt.Errorf("billet gateway: deny %q: %w", d, err)
		}

		deny = append(deny, p)
	}

	resolvers := make([]netip.AddrPort, 0, len(cfg.Resolvers))
	for _, r := range cfg.Resolvers {
		ap, err := netip.ParseAddrPort(r)
		if err != nil {
			return fmt.Errorf("billet gateway: resolver %q: %w", r, err)
		}

		resolvers = append(resolvers, ap)
	}

	reg := browsergateway.NewRegistry()

	gw, err := browsergateway.New(browsergateway.Config{Registry: reg, Resolver: gatewayResolver(resolvers), Deny: deny, Log: log})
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

	cs := &browsergateway.ControlServer{Registry: reg, Identity: identity, Admit: func(uid int) bool { return uid == cfg.NodeUID }, Log: log}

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

	path := filepath.Join(dir, gatewayKeyName)

	key, err := readGatewayKey(path)
	if errors.Is(err, fs.ErrNotExist) {
		key, err = makeGatewayKey(dir)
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
		if !ok {
			_ = l.Close()

			return nil, errors.New("billet gateway: systemd handed it a socket that is not a Unix one")
		}

		return ul, nil
	}

	// A STALE SOCKET OF ITS OWN, AND NOTHING ELSE, is removed: a file that is not a socket, or one
	// another account holds, is left and refuses the start.
	if info, err := os.Lstat(path); err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		if info.Mode()&fs.ModeSocket == 0 || !ok || int(st.Uid) != os.Geteuid() {
			return nil, fmt.Errorf("billet gateway: %s holds something that is not its own socket", path)
		}

		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("billet gateway: remove its stale socket: %w", err)
		}
	}

	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("billet gateway: listen on %s: %w", path, err)
	}

	return l.(*net.UnixListener), nil //nolint:errcheck // a unix listen answers a *net.UnixListener
}

// gatewayResolver resolves through resolvers alone, never the host's stub: each lookup's queries go
// to the next of them in turn.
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
