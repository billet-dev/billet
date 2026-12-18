package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
)

const (
	gatewayRemoteEnv = "BILLET_TEST_GATEWAY_REMOTE"
	gatewayReadyEnv  = "BILLET_TEST_GATEWAY_READY"
)

// TestGatewayRemoteHelper is a gateway run as its command runs it, a process of its own: its file
// read, its reloads its SIGHUPs, until a SIGTERM. Only the test below runs it, as its child.
func TestGatewayRemoteHelper(t *testing.T) {
	path := os.Getenv(gatewayRemoteEnv)
	if path == "" {
		t.Skip("run by TestARemoteNodeAcrossReloadsAndARestart alone")
	}

	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()

	cfg, err := config.LoadGateway(path)
	if err != nil {
		t.Fatal(err)
	}

	reloads, stopHangups := GatewayHangups(ctx)
	defer stopHangups()

	err = serveGateway(ctx, cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)), GatewayRun{
		Ready:   func() error { return os.WriteFile(os.Getenv(gatewayReadyEnv), []byte("ready"), 0o600) },
		Reloads: reloads, Reread: func() (*config.GatewayConfig, error) { return config.LoadGateway(path) },
	})
	if err != nil {
		t.Fatal(err)
	}
}

// remoteGatewayProcess is a gateway child serving the file at path: its end is known only from done,
// closed once its waiter has reaped it, with err its exit.
type remoteGatewayProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
	once sync.Once
}

func startRemoteGateway(t *testing.T, path string) *remoteGatewayProcess {
	t.Helper()

	ready := filepath.Join(t.TempDir(), "ready")

	cmd := exec.Command(os.Args[0], "-test.run=^TestGatewayRemoteHelper$", "-test.count=1") //nolint:noctx // ended by its SIGTERM
	cmd.Env = append(os.Environ(), gatewayRemoteEnv+"="+path, gatewayReadyEnv+"="+ready)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	p := &remoteGatewayProcess{cmd: cmd, done: make(chan struct{})}

	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()

	t.Cleanup(func() { p.stop(t) })

	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			return p
		}

		select {
		case <-p.done:
			t.Fatalf("the gateway ended before it was ready: %v", p.err)
		default:
		}

		if time.Now().After(deadline) {
			t.Fatal("the gateway was not ready within 30 s")
		}
	}
}

// stop ends the gateway by its SIGTERM, once, and joins its waiter: an end before the SIGTERM, or
// other than its own, is an error.
func (p *remoteGatewayProcess) stop(t *testing.T) {
	t.Helper()

	p.once.Do(func() {
		select {
		case <-p.done:
			t.Errorf("the gateway ended before it was stopped: %v", p.err)

			return
		default:
		}

		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Errorf("signal the gateway to end: %v", err)
		}

		select {
		case <-p.done:
			if p.err != nil {
				t.Errorf("the gateway ended on its SIGTERM with %v", p.err)
			}
		case <-time.After(30 * time.Second):
			t.Errorf("the gateway did not end within 30 s of its SIGTERM (killed: %v)", p.cmd.Process.Kill())
			<-p.done
		}
	})
}

// freePorts is n loopback ports free at once, each its own.
func freePorts(t *testing.T, n int) []int {
	t.Helper()

	var (
		ports []int
		held  []net.Listener
	)

	for range n {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		held = append(held, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port) //nolint:errcheck // a TCP listener's address
	}

	for _, l := range held {
		_ = l.Close()
	}

	return ports
}

// writeRemoteGateway writes the gateway's file at path, admitting nodes (each name to its keys).
func writeRemoteGateway(t *testing.T, path, dir string, ports [2]int, nodes map[string][][32]byte) {
	t.Helper()

	var b strings.Builder

	fmt.Fprintf(&b, "listen: 127.0.0.1:%d\nstate_dir: %s\ncontrol_socket: %s\nnode_uid: %d\nresolvers: [1.1.1.1:53]\n"+
		"control_listen: 127.0.0.1:%d\nnodes:\n", ports[0], filepath.Join(dir, "state"),
		filepath.Join(dir, "control.sock"), os.Getuid(), ports[1])

	names := make([]string, 0, len(nodes))
	for name := range nodes {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		keys := make([]string, 0, len(nodes[name]))
		for _, k := range nodes[name] {
			keys = append(keys, hex.EncodeToString(k[:]))
		}

		fmt.Fprintf(&b, "  - name: %s\n    keys: [%s]\n", name, strings.Join(keys, ", "))
	}

	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// remoteNodeConfig is a node's configuration whose gateway is at address, pinned to identity.
func remoteNodeConfig(t *testing.T, address string, identity [32]byte) *config.Config {
	t.Helper()

	return &config.Config{Node: &config.NodeConfig{StateDir: t.TempDir(), LambdaMicroVM: &config.LambdaMicroVMConfig{
		Gateway: config.LambdaMicroVMGateway{Control: &config.LambdaMicroVMGatewayControl{Address: address,
			Identity: hex.EncodeToString(identity[:])}},
	}}}
}

// within asks until it holds, or fails after ten seconds.
func within(t *testing.T, what string, holds func() bool) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); !holds(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not hold within 10 s", what)
		}
	}
}

// A NODE ON ANOTHER HOST, AGAINST A GATEWAY RUN AS ITS OWN PROCESS OVER LOOPBACK TCP (#2200): the
// node's key is made only when asked for, and a node with none presents nothing; the gateway admits
// each listed node under its own name and keeps them apart; a reload by SIGHUP that drops a node
// revokes it and forgets its sessions while the other keeps its own; a rotation is promoted only
// once the gateway admits the next key; and a restart keeps the gateway's identity, loses every
// registration, and admits the same nodes again.
func TestARemoteNodeAcrossReloadsAndARestart(t *testing.T) {
	t.Parallel()

	dir := gatewayDir(t)
	path := filepath.Join(dir, "gateway.yaml")
	free := freePorts(t, 2)
	ports := [2]int{free[0], free[1]}
	address := "127.0.0.1:" + strconv.Itoa(ports[1])

	// THE GATEWAY'S IDENTITY, its key made before its first start as its own start would make it.
	_, identity, err := gatewayKey(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}

	a, b := remoteNodeConfig(t, address, identity), remoteNodeConfig(t, address, identity)

	// NO KEY UNTIL ASKED FOR: the node's client presents nothing it made on its own.
	ca, err := remoteGateway(a.Node.StateDir, a.Node.LambdaMicroVM.Gateway.Control)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ca.Key(); !errors.Is(err, ErrNoNodeGatewayKey) {
		t.Fatalf("a node with no key: %v, want ErrNoNodeGatewayKey", err)
	}

	if _, err := os.Stat(filepath.Join(a.Node.StateDir, nodeGatewayKeyDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("asking a node's key made its directory: %v", err)
	}

	ka, err := NodeGatewayKey(a, false)
	if err != nil {
		t.Fatal(err)
	}

	if again, err := NodeGatewayKey(a, false); err != nil || again != ka {
		t.Fatalf("asked again, the node's key is %x, %v, want the same %x", again, err, ka)
	}

	kb, err := NodeGatewayKey(b, false)
	if err != nil {
		t.Fatal(err)
	}

	cb, err := remoteGateway(b.Node.StateDir, b.Node.LambdaMicroVM.Gateway.Control)
	if err != nil {
		t.Fatal(err)
	}

	writeRemoteGateway(t, path, dir, ports, map[string][][32]byte{"node-a": {ka}, "node-b": {kb}})
	gw := startRemoteGateway(t, path)
	ctx := t.Context()

	da, db := browsergateway.Digest{1}, browsergateway.Digest{2}
	if err := ca.Register(ctx, da, nil); err != nil {
		t.Fatal(err)
	}

	if err := cb.Register(ctx, db, []string{"example.com"}); err != nil {
		t.Fatal(err)
	}

	// B'S OWN BEFORE THE RELOAD: read back as its alone, and refused to another node.
	if got, err := cb.Registered(ctx); err != nil || !slices.Equal(got, []browsergateway.Digest{db}) {
		t.Errorf("node b reads back %x, %v, want its own alone", got, err)
	}

	if got, err := ca.Registered(ctx); err != nil || !slices.Equal(got, []browsergateway.Digest{da}) {
		t.Errorf("node a reads back %x, %v, want its own alone", got, err)
	}

	if err := cb.Register(ctx, da, nil); !errors.Is(err, browsergateway.ErrRegistrant) {
		t.Errorf("node b registering node a's session: %v, want ErrRegistrant", err)
	}

	// A RELOAD DROPPING NODE B: b refused, its session forgotten; a keeps its own.
	writeRemoteGateway(t, path, dir, ports, map[string][][32]byte{"node-a": {ka}})

	if err := gw.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	within(t, "node b refused after the reload", func() bool {
		_, err := cb.Registered(ctx)

		return errors.Is(err, browsergateway.ErrNotAdmitted)
	})

	if got, err := ca.Registered(ctx); err != nil || !slices.Equal(got, []browsergateway.Digest{da}) {
		t.Errorf("node a after b's revocation reads back %x, %v, want its own", got, err)
	}

	// B'S SESSION FORGOTTEN WITH IT, once the reload's sweep, after its swap, is done: another node may
	// then register it, and nothing but b's holding it refuses that.
	within(t, "node b's session forgotten and free", func() bool {
		err := ca.Register(ctx, db, nil)
		if err != nil && !errors.Is(err, browsergateway.ErrRegistrant) {
			t.Fatalf("node a registering b's former session: %v", err)
		}

		return err == nil
	})

	if err := ca.Forget(ctx, db); err != nil {
		t.Fatal(err)
	}

	// A ROTATION IS PROMOTED ONLY ONCE THE GATEWAY ADMITS THE NEXT KEY.
	next, err := NodeGatewayKey(a, true)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := PromoteNodeGatewayKey(ctx, a); !errors.Is(err, browsergateway.ErrNotAdmitted) {
		t.Errorf("a promotion the gateway does not admit: %v, want ErrNotAdmitted", err)
	}

	if _, present, err := ownKey(nodeGatewayKeyIn(a.Node.StateDir), nodeGatewayKeyName, "t",
		x509.ExtKeyUsageClientAuth, false); err != nil || present != ka {
		t.Fatalf("a refused promotion changed the node's key to %x, %v", present, err)
	}

	// THE NEXT KEY LISTED UNDER ANOTHER NODE'S NAME IS NEVER PROMOTED.
	writeRemoteGateway(t, path, dir, ports, map[string][][32]byte{"node-a": {ka}, "node-z": {next}})

	if err := gw.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	within(t, "a promotion refused under another node's name", func() bool {
		_, err := PromoteNodeGatewayKey(ctx, a)

		return err != nil && strings.Contains(err.Error(), `as "node-z", not as this node, "node-a"`)
	})

	// THE CURRENT KEY, KEPT APART, so its refusal after the rotation can be asked.
	old := filepath.Join(t.TempDir(), "old")
	if err := os.Mkdir(old, 0o700); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(nodeGatewayKeyIn(a.Node.StateDir), nodeGatewayKeyName))
	if err != nil || os.WriteFile(filepath.Join(old, nodeGatewayKeyName), raw, 0o600) != nil {
		t.Fatalf("keep the current key: %v", err)
	}

	oldKey, _, err := ownKey(old, nodeGatewayKeyName, "t", x509.ExtKeyUsageClientAuth, false)
	if err != nil {
		t.Fatal(err)
	}

	writeRemoteGateway(t, path, dir, ports, map[string][][32]byte{"node-a": {ka, next}})

	if err := gw.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	var promoted [32]byte

	within(t, "the next key promoted once listed", func() bool {
		promoted, err = PromoteNodeGatewayKey(ctx, a)

		return err == nil
	})

	if promoted != next {
		t.Errorf("promoted %x, want the next key %x", promoted, next)
	}

	writeRemoteGateway(t, path, dir, ports, map[string][][32]byte{"node-a": {next}})

	if err := gw.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	stale := &browsergateway.RemoteControl{Address: address, Pin: identity,
		Key: func() (tls.Certificate, error) { return oldKey, nil }}

	within(t, "node a's key before its rotation refused once the gateway lists the next alone", func() bool {
		_, err := stale.Registered(ctx)

		return errors.Is(err, browsergateway.ErrNotAdmitted)
	})

	if got, err := ca.Registered(ctx); err != nil || !slices.Equal(got, []browsergateway.Digest{da}) {
		t.Errorf("node a under its promoted key alone reads back %x, %v, want its own", got, err)
	}

	// A RESTART: the same identity, nothing registered, the same nodes admitted.
	gw.stop(t)
	startRemoteGateway(t, path)

	if id, err := ca.Identity(ctx); err != nil || id != identity {
		t.Errorf("after a restart the gateway is %x, %v, want the same %x", id, err, identity)
	}

	if got, err := ca.Registered(ctx); err != nil || len(got) != 0 {
		t.Errorf("after a restart node a holds %x, %v, want nothing", got, err)
	}

	if err := ca.Register(ctx, da, nil); err != nil {
		t.Errorf("node a registering again after a restart: %v", err)
	}

	if _, err := cb.Registered(ctx); !errors.Is(err, browsergateway.ErrNotAdmitted) {
		t.Errorf("node b after a restart: %v, want still refused", err)
	}
}

// A REMOTE GATEWAY'S REFUSALS PROVE NOTHING OF ITS PUBLIC ADDRESS UNTIL ITS FILE NAMES ONE: every
// refusal held but no row of a public address is not proved, a row naming one held is, and one
// open fails by name.
func TestARemoteGatewaysRefusalsNeedItsPublicAddress(t *testing.T) {
	t.Parallel()

	cert, identity, err := gatewayKey(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	node := remoteNodeConfig(t, "", identity)

	key, err := NodeGatewayKey(node, false)
	if err != nil {
		t.Fatal(err)
	}

	// EVERY FIXED TARGET, HELD: what a gateway of this billet always proves.
	var fixed []browsergateway.Refusal

	targets := gatewayRefusalTargets(nil, nil)
	for _, d := range targets.Dials {
		fixed = append(fixed, browsergateway.Refusal{What: d.What, Verdict: browsergateway.RefusalNoAnswer})
	}

	for _, p := range targets.Paths {
		fixed = append(fixed, browsergateway.Refusal{What: "billet's " + p, Verdict: browsergateway.RefusalRefused})
	}

	ownAddress := browsergateway.Refusal{What: gatewayOwnAddressRefusal + " 1", Verdict: browsergateway.RefusalNoAnswer}

	with := func(rows ...browsergateway.Refusal) []browsergateway.Refusal {
		return append(append(slices.Clone(fixed), ownAddress), rows...)
	}

	public := func(verdict string) browsergateway.Refusal {
		return browsergateway.Refusal{What: gatewayPublicRefusal + " 1", Verdict: verdict}
	}

	for _, tc := range []struct {
		name     string
		refusals []browsergateway.Refusal
		want     string
	}{
		{"no public address", with(), "names no public_addresses"},
		{"its public address held", with(public(browsergateway.RefusalNoAnswer)), ""},
		{"its public address open", with(public(browsergateway.RefusalOpen)), gatewayPublicRefusal + " 1 open"},
		{"its public address could not be told", with(public(browsergateway.RefusalCouldNotTell)),
			gatewayPublicRefusal + " 1 could-not-tell"},
		{"a fixed target left out", append(slices.Clone(fixed[1:]), ownAddress, public(browsergateway.RefusalNoAnswer)),
			"did not prove " + fixed[0].What},
		{"none of its own addresses", append(slices.Clone(fixed), public(browsergateway.RefusalNoAnswer)),
			"none of its host's own addresses"},
		{"its own addresses unread", with(public(browsergateway.RefusalNoAnswer),
			browsergateway.Refusal{What: gatewayOwnRefusal, Verdict: browsergateway.RefusalCouldNotTell}),
			gatewayOwnRefusal + " could-not-tell"},
	} {
		l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert},
			MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true})
		if err != nil {
			t.Fatal(err)
		}

		s := &browsergateway.ControlServer{Registry: browsergateway.NewRegistry(), Identity: identity,
			Log: slog.New(slog.DiscardHandler), Admit: func(int) bool { return false },
			Remote:   browsergateway.NewAdmission(map[[32]byte]string{key: "a"}, nil),
			Refusals: func(context.Context, []netip.Addr) []browsergateway.Refusal { return tc.refusals }}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- s.ServeTLS(ctx, l) }()

		control, err := remoteGateway(node.Node.StateDir, &config.LambdaMicroVMGatewayControl{
			Address: l.Addr().String(), Identity: hex.EncodeToString(identity[:])})
		if err != nil {
			t.Fatal(err)
		}

		var proof LambdaMicroVMProof

		proveRemoteGatewayRefusals(t.Context(), control, &proof)

		switch {
		case tc.want == "" && proof.RefusalsErr != nil:
			t.Errorf("%s: %v, want proved", tc.name, proof.RefusalsErr)
		case tc.want != "" && (proof.RefusalsErr == nil || !strings.Contains(proof.RefusalsErr.Error(), tc.want)):
			t.Errorf("%s: %v, want refused naming %q", tc.name, proof.RefusalsErr, tc.want)
		}

		// THE DROP-IN NAMED ONLY FOR AN ADDRESS ANSWERED OPEN (#2286).
		said := ""
		if proof.RefusalsErr != nil {
			said = proof.RefusalsErr.Error()
		}

		for _, words := range []string{"IPAddressDeny=", "each IPv4 /32, each IPv6 /128"} {
			if strings.Contains(said, words) != strings.HasSuffix(tc.want, " open") {
				t.Errorf("%s: %q says %q %v, want %v", tc.name, said, words, !strings.HasSuffix(tc.want, " open"),
					strings.HasSuffix(tc.want, " open"))
			}
		}

		cancel()

		if err := <-done; err != nil {
			t.Errorf("%s: ServeTLS: %v", tc.name, err)
		}
	}
}

// A NODE REACHES ITS GATEWAY AS ITS CONFIGURATION SAYS: over TLS to the address it names, held to
// the identity it pins, where it names a control on another host; by its socket otherwise.
func TestLambdaGatewayIsTheOneTheNodeNames(t *testing.T) {
	t.Parallel()

	identity := [32]byte{7}

	gw, err := lambdaGateway(t.TempDir(), config.LambdaMicroVMGateway{Control: &config.LambdaMicroVMGatewayControl{
		Address: "10.0.1.5:7443", Identity: hex.EncodeToString(identity[:])}})
	if rc, ok := gw.(*browsergateway.RemoteControl); err != nil || !ok || rc.Address != "10.0.1.5:7443" || rc.Pin != identity {
		t.Errorf("a remote control reached as %#v, %v", gw, err)
	}

	me, err := user.Current()
	if err != nil || me.Uid == "0" {
		return
	}

	gw, err = lambdaGateway(t.TempDir(), config.LambdaMicroVMGateway{ControlSocket: "/run/billet-gateway/control.sock",
		Account: me.Username})
	if _, ok := gw.(*browsergateway.Control); err != nil || !ok {
		t.Errorf("a control socket reached as %#v, %v", gw, err)
	}
}

// A NODE'S GATEWAY KEYS CHANGE ONE AT A TIME: a key is not made while another command holds the
// lock every change takes, and is made once it is let go.
func TestANodesGatewayKeyWaitsForItsLock(t *testing.T) {
	t.Parallel()

	node := remoteNodeConfig(t, "", [32]byte{})

	unlock, err := lockNodeGatewayKey(node.Node.StateDir)
	if err != nil {
		t.Fatal(err)
	}

	var unlockOnce sync.Once

	release := func() { unlockOnce.Do(unlock) }

	made := make(chan error, 1)

	// JOINED ON EVERY WAY OUT, its lock let go first.
	t.Cleanup(func() {
		release()
		<-made
	})

	started := make(chan struct{})

	go func() {
		close(started)

		_, err := NodeGatewayKey(node, false)
		made <- err
	}()

	<-started

	select {
	case err := <-made:
		made <- err

		t.Fatalf("a key was made while another held the lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	if _, err := os.Lstat(filepath.Join(nodeGatewayKeyIn(node.Node.StateDir), nodeGatewayKeyName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the key is there while another held the lock: %v", err)
	}

	release()

	select {
	case err := <-made:
		made <- err

		if err != nil {
			t.Errorf("the key once the lock was let go: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the key was not made within 10 s of the lock being let go")
	}
}

// A NODE'S GATEWAY KEY DIRECTORY IS ITS OWN: one another account may change, or a link, is refused
// before anything is made in it, and one others may only read is taken, its keys being its own alone.
func TestANodesGatewayKeyDirectoryIsItsOwn(t *testing.T) {
	t.Parallel()

	node := remoteNodeConfig(t, "", [32]byte{})
	dir := nodeGatewayKeyIn(node.Node.StateDir)

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o770 {
		t.Fatalf("the key directory is %v, %v, want 0770", info, err)
	}

	if _, err := NodeGatewayKey(node, false); err == nil || !strings.Contains(err.Error(), "another account may change it") {
		t.Errorf("a key directory another account may change: %v, want refused", err)
	}

	readable := remoteNodeConfig(t, "", [32]byte{})
	rdir := nodeGatewayKeyIn(readable.Node.StateDir)

	if err := os.Mkdir(rdir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(rdir, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := NodeGatewayKey(readable, false); err != nil {
		t.Errorf("a key directory others may only read: %v, want taken", err)
	}

	if _, err := nodeGatewayCert(readable.Node.StateDir); err != nil {
		t.Errorf("a key in a directory others may only read, as the node presents it: %v", err)
	}

	linked := remoteNodeConfig(t, "", [32]byte{})
	target := t.TempDir()

	if err := os.Symlink(target, nodeGatewayKeyIn(linked.Node.StateDir)); err != nil {
		t.Fatal(err)
	}

	if _, err := NodeGatewayKey(linked, false); err == nil {
		t.Error("a key directory that is a link was taken")
	}

	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Errorf("something was made through a linked key directory: %v, %v", entries, err)
	}
}

// A NODE'S GATEWAY KEY IS PRINTED ONLY ONCE ITS DIRECTORY IS SYNCED: a key there already, made by a
// run cut short or a promotion whose sync failed, is not answered while its name may not last a
// power cut. Not parallel: it replaces the package's sync, before any parallel test runs.
func TestANodesGatewayKeyIsSyncedBeforeItIsPrinted(t *testing.T) {
	node := remoteNodeConfig(t, "", [32]byte{})

	if _, err := NodeGatewayKey(node, false); err != nil {
		t.Fatal(err)
	}

	kept := nodeGatewayKeySync

	t.Cleanup(func() { nodeGatewayKeySync = kept })

	failed := errors.New("the disk refused the sync")
	nodeGatewayKeySync = durablefile.Installer{SyncDir: func(string) error { return failed }}

	if _, err := NodeGatewayKey(node, false); !errors.Is(err, failed) {
		t.Errorf("a key whose directory did not sync: %v, want the sync's failure", err)
	}
}

// A RELOAD TAKES ONLY A FILE ITS START WOULD TAKE: one whose resolver its sessions' rule refuses keeps
// the nodes admitted as they were, as a reload the unit checked first would.
func TestAReloadRefusesWhatItsStartWould(t *testing.T) {
	t.Parallel()

	node := [32]byte{1}
	remote := browsergateway.NewAdmission(map[[32]byte]string{node: "a"}, nil)
	reg := browsergateway.NewRegistry()

	base := &config.GatewayConfig{Listen: "10.0.1.5:3128", Resolvers: []string{"1.1.1.1:53"}, ControlListen: "10.0.1.5:7443",
		Nodes: []config.GatewayNode{{Name: "a", Keys: []string{hex.EncodeToString(node[:])}}}}

	refused := *base
	refused.Resolvers = []string{"[64:ff9b::a00:2]:53"}
	refused.Nodes = nil

	reloads := make(chan struct{})
	second := make(chan struct{})
	checked := make(chan struct{})

	var calls int

	run := GatewayRun{Reloads: reloads, Reread: func() (*config.GatewayConfig, error) {
		calls++
		if calls == 1 {
			return &refused, nil
		}

		// THE FIRST RELOAD IS TAKEN UP WHOLE BEFORE THE SECOND IS READ, which waits for the test's look
		// so its own file, which admits the node, is not what the look sees.
		close(second)
		<-checked

		return base, nil
	}}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)
		gatewayReloads(ctx, base, run, remote, reg, slog.New(slog.DiscardHandler), &gatewayRunning{})
	}()

	reloads <- struct{}{}
	reloads <- struct{}{}
	<-second

	if name, ok := remote.Lookup(node); !ok || name != "a" {
		t.Errorf("after a reload of a file its start refuses, the node is admitted as %q, %v; want as before", name, ok)
	}

	close(checked)
	cancel()
	<-done
}

// A RELOAD'S CHECK REFUSES A FILE NAMING ITS OWN ACCOUNT AS THE NODE'S, which its start refuses to
// run as; root's, an operator's check, is not judged by it.
func TestAGatewaysCheckRefusesItsOwnAccountAsTheNodes(t *testing.T) {
	t.Parallel()

	uid := 1234
	cfg := &config.GatewayConfig{Listen: "10.0.1.5:3128", Resolvers: []string{"1.1.1.1:53"}, NodeUID: &uid}

	if err := checkGatewayAs(cfg, uid); err == nil || !strings.Contains(err.Error(), "own account") {
		t.Errorf("a file naming the gateway's account as the node's: %v, want refused", err)
	}

	if err := checkGatewayAs(cfg, uid+1); err != nil {
		t.Errorf("a file naming another account: %v", err)
	}

	if err := checkGatewayAs(cfg, 0); err != nil {
		t.Errorf("an operator's check as root: %v", err)
	}
}

// A RELOAD OF A GATEWAY HELD TO THE ACCOUNT RULE REFUSES A FILE NAMING ITS OWN ACCOUNT AS THE NODE'S,
// keeping the nodes it admitted, as its start would refuse to run on it.
func TestAReloadIsHeldToItsStartsAccountRule(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("run unprivileged: root's check is not judged by the account rule")
	}

	node := [32]byte{1}
	remote := browsergateway.NewAdmission(map[[32]byte]string{node: "a"}, nil)

	own := os.Geteuid()
	base := &config.GatewayConfig{Listen: "10.0.1.5:3128", Resolvers: []string{"1.1.1.1:53"}, ControlListen: "10.0.1.5:7443",
		Nodes: []config.GatewayNode{{Name: "a", Keys: []string{hex.EncodeToString(node[:])}}}}

	ownAccount := *base
	ownAccount.NodeUID = &own
	ownAccount.Nodes = nil

	reloads := make(chan struct{})
	second := make(chan struct{})
	checked := make(chan struct{})

	var calls int

	run := GatewayRun{Reloads: reloads, accountChecked: true, Reread: func() (*config.GatewayConfig, error) {
		calls++
		if calls == 1 {
			return &ownAccount, nil
		}

		close(second)
		<-checked

		return base, nil
	}}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)
		gatewayReloads(ctx, base, run, remote, browsergateway.NewRegistry(), slog.New(slog.DiscardHandler), &gatewayRunning{})
	}()

	reloads <- struct{}{}
	reloads <- struct{}{}
	<-second

	if name, ok := remote.Lookup(node); !ok || name != "a" {
		t.Errorf("after a reload naming the gateway's own account as the node's, the node is %q, %v; want as before",
			name, ok)
	}

	close(checked)
	cancel()
	<-done
}

// THE FILE'S PUBLIC ADDRESSES ARE THE ADMISSION'S, at the remote channel's start and through a reload,
// which a remote node's refusals are proved against. Nothing is dialled.
func TestAGatewaysPublicAddressesReachItsAdmission(t *testing.T) {
	t.Parallel()

	cert, _, err := gatewayKey(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	first := []netip.Addr{netip.MustParseAddr("52.1.2.3")}
	cfg := &config.GatewayConfig{Listen: "127.0.0.1:1", Resolvers: []string{"1.1.1.1:53"},
		ControlListen: "127.0.0.1:0", PublicAddresses: []string{"52.1.2.3"}}

	remote, l, err := gatewayRemote(cfg, cert)
	if err != nil {
		t.Fatal(err)
	}

	defer l.Close()

	if got := remote.Public(); !slices.Equal(got, first) {
		t.Errorf("the admission's public addresses at start are %v, want %v", got, first)
	}

	next := *cfg
	next.PublicAddresses = []string{"52.1.2.4"}

	reloads := make(chan struct{})
	second := make(chan struct{})
	checked := make(chan struct{})

	var calls int

	run := GatewayRun{Reloads: reloads, Reread: func() (*config.GatewayConfig, error) {
		calls++
		if calls == 1 {
			return &next, nil
		}

		close(second)
		<-checked

		return cfg, nil
	}}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)
		gatewayReloads(ctx, cfg, run, remote, browsergateway.NewRegistry(), slog.New(slog.DiscardHandler), &gatewayRunning{})
	}()

	reloads <- struct{}{}
	reloads <- struct{}{}
	<-second

	if got, want := remote.Public(), []netip.Addr{netip.MustParseAddr("52.1.2.4")}; !slices.Equal(got, want) {
		t.Errorf("the admission's public addresses after a reload are %v, want %v", got, want)
	}

	close(checked)
	cancel()
	<-done
}

// A GATEWAY'S PUBLIC ADDRESSES ARE HELD TO THE RULE ITS SESSIONS ARE: one its file's own validation
// takes and that rule refuses (the discard-only prefix) fails the gateway's check, which its reload
// asks, and its remote channel's start.
func TestAGatewaysPublicAddressesAreHeldToItsRule(t *testing.T) {
	t.Parallel()

	cfg := &config.GatewayConfig{Listen: "10.0.1.5:3128", Resolvers: []string{"1.1.1.1:53"},
		ControlListen: "10.0.1.5:7443", PublicAddresses: []string{"100::1"}}

	if err := checkGatewayAs(cfg, 0); err == nil || !strings.Contains(err.Error(), "public_addresses") {
		t.Errorf("a public address the sessions' rule refuses: %v, want refused", err)
	}

	cert, _, err := gatewayKey(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	start := *cfg
	start.ControlListen = "127.0.0.1:0"

	if _, l, err := gatewayRemote(&start, cert); err == nil {
		_ = l.Close()

		t.Error("a remote channel started on a public address the sessions' rule refuses")
	}

	cfg.PublicAddresses = []string{"52.1.2.3"}

	if err := checkGatewayAs(cfg, 0); err != nil {
		t.Errorf("a public address: %v", err)
	}
}

// A NODE'S NEXT KEY IS NEVER ITS CURRENT ONE: a next key that is the key the node presents rotates
// nothing, and its promotion is refused before the gateway is asked.
func TestANodesNextKeyIsNotItsCurrentOne(t *testing.T) {
	t.Parallel()

	node := remoteNodeConfig(t, "127.0.0.1:1", [32]byte{1})

	if _, err := NodeGatewayKey(node, false); err != nil {
		t.Fatal(err)
	}

	dir := nodeGatewayKeyIn(node.Node.StateDir)

	raw, err := os.ReadFile(filepath.Join(dir, nodeGatewayKeyName))
	if err != nil || os.WriteFile(filepath.Join(dir, nodeGatewayKeyNext), raw, 0o600) != nil {
		t.Fatalf("make the next key the current one: %v", err)
	}

	if _, err := PromoteNodeGatewayKey(t.Context(), node); err == nil || !strings.Contains(err.Error(), "is this node's key already") {
		t.Errorf("a promotion of the current key: %v, want refused", err)
	}
}

// A ROTATION BEGINS ONLY BESIDE A CURRENT KEY: a node with none is told to make one, and no next key is
// made that could never be promoted.
func TestARotationBeginsOnlyBesideACurrentKey(t *testing.T) {
	t.Parallel()

	cfg := remoteNodeConfig(t, "127.0.0.1:1", [32]byte{})

	if _, err := NodeGatewayKey(cfg, true); !errors.Is(err, ErrNoNodeGatewayKey) {
		t.Errorf("a rotation with no current key: %v, want ErrNoNodeGatewayKey", err)
	}

	if _, err := os.Stat(filepath.Join(nodeGatewayKeyIn(cfg.Node.StateDir), nodeGatewayKeyNext)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a rotation with no current key made a next key: %v", err)
	}

	if _, err := NodeGatewayKey(cfg, false); err != nil {
		t.Fatal(err)
	}

	if _, err := NodeGatewayKey(cfg, true); err != nil {
		t.Errorf("a rotation beside a current key: %v", err)
	}
}

// A RUNNING GATEWAY SAYS THE FILE IT TOOK (#2200): a reload that takes up its nodes moves the whole
// file's digest and leaves the rest's, which its start's are; a reload of a file its start refuses
// moves neither. Its host's converge reloads it until the two agree.
func TestARunningGatewaySaysTheFileItTook(t *testing.T) {
	t.Parallel()

	node := [32]byte{1}
	remote := browsergateway.NewAdmission(map[[32]byte]string{node: "a"}, nil)

	base := &config.GatewayConfig{Listen: "10.0.1.5:3128", Resolvers: []string{"1.1.1.1:53"}, ControlListen: "10.0.1.5:7443",
		Nodes: []config.GatewayNode{{Name: "a", Keys: []string{hex.EncodeToString(node[:])}}}}

	refused := *base
	refused.Resolvers = []string{"[64:ff9b::a00:2]:53"}
	refused.Nodes = nil

	more := *base
	more.Nodes = append(append([]config.GatewayNode{}, base.Nodes...), config.GatewayNode{Name: "b", Keys: []string{strings.Repeat("b", 64)}})

	files := []*config.GatewayConfig{&refused, &more}
	read := make(chan struct{}, len(files))

	var calls int

	reloads := make(chan struct{})

	run := GatewayRun{Reloads: reloads, Reread: func() (*config.GatewayConfig, error) {
		defer func() { read <- struct{}{} }()

		calls++

		return files[calls-1], nil
	}}

	running := &gatewayRunning{}
	if err := running.set(base); err != nil {
		t.Fatal(err)
	}

	startFull, startRestart := running.digests()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)
		gatewayReloads(ctx, base, run, remote, browsergateway.NewRegistry(), slog.New(slog.DiscardHandler), running)
	}()

	// A REFUSED FILE: neither digest moves, read once its reload is done, which an applied request waits for.
	reloads <- struct{}{}
	<-read

	if full, restart := running.digests(); full != startFull || restart != startRestart {
		t.Errorf("after a refused file the gateway says %x %x; want its start's %x %x", full, restart, startFull, startRestart)
	}

	reloads <- struct{}{}
	<-read

	cancel()
	<-done

	wantFull, wantRestart, err := more.Digests()
	if err != nil {
		t.Fatal(err)
	}

	if full, restart := running.digests(); full != wantFull || restart != wantRestart || restart != startRestart || full == startFull {
		t.Errorf("after a refused file and one adding a node, the gateway says %x %x; want the added node's %x and its start's rest %x",
			full, restart, wantFull, startRestart)
	}
}

// AN APPLIED REQUEST WAITS FOR A RELOAD UNDER WAY (#2200): the gateway never says the file a reload is
// replacing while it admits by the next.
func TestAnAppliedRequestWaitsForAReloadUnderWay(t *testing.T) {
	t.Parallel()

	running := &gatewayRunning{}
	release := running.reloading()
	answered := make(chan struct{})

	go func() {
		defer close(answered)
		running.digests()
	}()

	select {
	case <-answered:
		t.Fatal("an applied request was answered while a reload was under way")
	case <-time.After(100 * time.Millisecond):
	}

	release()

	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("an applied request was not answered once the reload was done")
	}
}
