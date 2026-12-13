package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/docker"
)

// devBrowserAcceptance is the value BILLET_TEST_DEV_BROWSER takes to accept Google's Chrome license
// for a real dev browser test's image.
const devBrowserAcceptance = "accept-google-chrome"

// A DEV SESSION REACHES ONLY ITS LISTED HOSTS THROUGH THE GATEWAY THE COMMAND SERVES (#1031), assembled
// as `billet dev browsers` assembles it (devGateway: the dev network, its port, public resolvers and
// the host's own networks refused) over a real daemon: its Chrome loads its listed host and records
// it by name; a name the list does not name and an address named literally are refused; its
// container reaches its gateway and nothing else, by address or by name, and holds no raw socket;
// and its destroy by the short id a node destroys it by forgets its address and its name.
func TestARealDevSessionReachesOnlyItsListThroughTheCommandsGateway(t *testing.T) {
	if os.Getenv("BILLET_TEST_DEV_BROWSER") != devBrowserAcceptance {
		t.Skipf("BILLET_TEST_DEV_BROWSER=%s accepts Google's Chrome license for this test's image", devBrowserAcceptance)
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	ctx := t.Context()
	owner := "realgate-" + randomHex(t, 6)
	billet := billetForTheDaemon(t)

	d, err := docker.NewDevBrowsers(docker.DevBrowsersOptions{Owner: owner, Dir: t.TempDir(), ChromeAccepted: true,
		Billet: func() ([]byte, error) { return billet, nil }})
	if err != nil {
		t.Fatal(err)
	}

	builder, compute, session := randomHex(t, 16), randomHex(t, 16), randomHex(t, 16)
	buildName, name := provider.InstanceName(builder), provider.InstanceName(compute)

	// WHAT THE DAEMON HOLDS OF THIS TEST'S GOES WITH IT, its network made by the gateway among it.
	t.Cleanup(func() {
		for _, args := range []string{
			"docker ps -aq --filter label=sh.billet.dev-browser.owner=" + owner + " | xargs -r docker rm -f",
			"docker images -q --filter label=sh.billet.dev-browser.image=" + owner + " | xargs -r docker rmi -f",
			"docker network ls -q --filter label=sh.billet.dev-browser.network=" + owner + " | xargs -r docker network rm",
		} {
			if out, err := exec.Command("sh", "-c", args).CombinedOutput(); err != nil { //nolint:noctx // a cleanup's own, past t.Context
				t.Errorf("remove what the test left: %v: %s", err, out)
			}
		}
	})

	ev := realDevGolden(t, d, buildName)

	gate, l, err := devGateway(ctx, d, DevBrowsersOptions{Log: slog.New(slog.NewTextHandler(t.Output(), nil))})
	if err != nil {
		t.Fatalf("the command's gateway: %v", err)
	}

	gctx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)

	go func() { served <- gate.serve(gctx, l) }()

	t.Cleanup(func() {
		stop()
		<-served
	})

	host := netip.MustParseAddrPort(l.Addr().String())
	if host.Port() != devGatewayPort {
		t.Errorf("the command's gateway listens at %s, want port %d", host, devGatewayPort)
	}

	policy, err := egress.CompileHosts([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	spec := provider.Spec{Name: name, Workload: provider.WorkloadBrowser, Trust: provider.TrustTrusted,
		VCPU: 2, Memory: 2 * config.GiB, Egress: policy,
		Browser: &provider.BrowserSpec{SessionID: session}, Workspace: &provider.WorkspaceSpec{WorkspaceID: session}}

	inst, err := d.LaunchBrowser(ctx, spec, "", ev)
	if err != nil {
		t.Fatalf("launch the listed session: %v", err)
	}

	control := func() net.Conn {
		t.Helper()

		c, err := d.DialBrowser(ctx, name, session, guestbrowser.ControlPort)
		if err != nil {
			t.Fatal(err)
		}

		conn, ok := c.(net.Conn)
		if !ok {
			t.Fatal("the engine's control is no net.Conn")
		}

		return conn
	}

	id := guestbrowser.Identity{
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1, Device: guestbrowser.DeviceDesktop, Mode: guestbrowser.ModeHeadful,
	}

	inContainer := func(script string) (string, error) {
		out, err := exec.CommandContext(ctx, "docker", "exec", inst.ID, "timeout", "10", "bash", "-c", script).CombinedOutput()

		return string(out), err
	}

	// THE POSITIVE CONTROL: the same probe reaches its gateway, so the refusals below are the network's.
	if out, err := inContainer("exec 3<>/dev/tcp/" + host.Addr().String() + "/" + strconv.Itoa(int(host.Port()))); err != nil {
		t.Fatalf("the session's container could not reach its gateway: %v: %s", err, out)
	}

	// THE GATEWAY ITSELF, ASKED FROM THE CONTAINER: a listed name tunnelled, an unlisted one refused.
	for name, want := range map[string]string{"example.com": " 200 ", "www.iana.org": " 403 "} {
		out, err := inContainer("exec 3<>/dev/tcp/" + host.Addr().String() + "/" + strconv.Itoa(int(host.Port())) +
			"; printf 'CONNECT " + name + ":443 HTTP/1.1\\r\\nHost: " + name + ":443\\r\\n\\r\\n' >&3; head -1 <&3")
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("the container's CONNECT to %s through its gateway answered %q, %v; want%s", name, out, err, want)
		}
	}

	// WHAT THE ENGINE SAID, where the test fails: its container's log.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}

		out, _ := exec.Command("docker", "logs", "--tail", "60", inst.ID).CombinedOutput() //nolint:noctx,errcheck // a failure's diagnostics
		t.Logf("the session's container said:\n%s", out)
	})

	// STARTED AS THE NODE STARTS A LISTED SESSION, its list handed to its engine (whose policy turns
	// Encrypted Client Hello off, whose outer name the gateway's tunnel check refuses, measured on
	// example.com behind Cloudflare, 2026-12-13), and recording the hosts its pages name (#1587),
	// which its proxy must leave as the origins' names.
	conn := control()
	started, err := guestbrowser.StartHeld(ctx, conn, id.Chosen(), true, []string{"example.com"}, true, nil, 0)
	_ = conn.Close()

	if err != nil {
		t.Fatalf("start a recording Chrome through the engine: %v", err)
	}

	cdp, err := d.DialBrowser(ctx, name, session, guestbrowser.CDPPort)
	if err != nil {
		t.Fatalf("dial the session's CDP: %v", err)
	}

	cdpConn, ok := cdp.(net.Conn)
	if !ok {
		t.Fatal("the session's CDP is no net.Conn")
	}

	// THE POSITIVE CONTROL: its listed host loads through the gateway, so the refusals are the list's.
	pg := openPage(t, cdpConn, "https://example.com/")

	if outcome, took := pg.fetch(t, "https://www.iana.org/"); outcome != "refused" {
		t.Errorf("the listed session fetched an unlisted name: %s after %s, want refused", outcome, took)
	}

	if outcome, took := pg.fetch(t, "https://9.9.9.9/"); outcome != "refused" {
		t.Errorf("the listed session fetched an address named literally: %s after %s, want refused", outcome, took)
	}

	if outcome, took := pg.fetch(t, "https://example.com/"); outcome != "reached" {
		t.Errorf("the listed session fetched its listed host again: %s after %s, want reached", outcome, took)
	}

	_ = cdpConn.Close()

	conn = control()
	hosts, err := guestbrowser.HostsOn(ctx, conn, started.Launch)
	_ = conn.Close()

	if err != nil {
		t.Fatalf("read the hosts the proxied Chrome recorded: %v", err)
	}

	answered := false

	for _, h := range hosts.Hosts {
		answered = answered || (h.Host == "example.com" && h.Answered)
	}

	if !answered {
		t.Errorf("the proxied Chrome recorded %+v, want example.com answered", hosts)
	}

	for _, probe := range []string{"exec 3<>/dev/tcp/9.9.9.9/443", "exec 3<>/dev/tcp/1.1.1.1/53", "getent hosts example.com"} {
		if out, err := inContainer(probe); err == nil {
			t.Errorf("the session's container ran %q around its gateway: %s", probe, out)
		}
	}

	caps, err := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", "{{json .HostConfig.CapDrop}}",
		inst.ID).Output()
	if err != nil || !bytes.Contains(caps, []byte("NET_RAW")) {
		t.Errorf("the session's container drops %s (%v), want NET_RAW among them", caps, err)
	}

	admitted, _, ok := gate.Admitted(name)
	if !ok {
		t.Fatal("the running session is not admitted under its name")
	}

	// DESTROYED AS A NODE DESTROYS IT: by the id its Find answers, the short one `docker ps` prints.
	found, ok, err := d.Find(ctx, name)
	if err != nil || !ok || len(found.ID) >= len(admitted) {
		t.Fatalf("Find the session: %+v, %v, %v; want it by a short id", found, ok, err)
	}

	if teardown, err := d.Destroy(ctx, found.ID); err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("destroy the session by %s: %v, %v", found.ID, teardown, err)
	}

	if held, _, ok := gate.Admitted(name); ok {
		t.Errorf("the destroyed session's container %s is still admitted", held)
	}

	if registered := gate.reg.Registered(devGateRegistrant); len(registered) != 0 {
		t.Errorf("the destroyed session is still registered at the gateway: %d", len(registered))
	}

	if err := d.ReclaimGolden(ctx, builder); err != nil {
		t.Errorf("reclaim the golden: %v", err)
	}
}

// realDevGolden builds a browser golden on d and answers its evidence.
func realDevGolden(t *testing.T, d *docker.DevBrowsers, buildName string) provider.SnapshotEvidence {
	t.Helper()

	ctx := t.Context()

	if _, err := d.Launch(ctx, provider.Spec{Name: buildName, Workload: provider.WorkloadGoldenBuild,
		Trust: provider.TrustTrusted}); err != nil {
		t.Fatalf("launch the golden's build: %v", err)
	}

	for deadline := time.Now().Add(20 * time.Minute); ; time.Sleep(2 * time.Second) {
		hold, err := d.GoldenHold(ctx, buildName)
		if err != nil {
			t.Fatalf("the build's hold: %v", err)
		}

		if hold.State == provider.HoldHeld {
			break
		}

		if hold.State != provider.HoldNotYet || time.Now().After(deadline) {
			t.Fatalf("the build's hold is %+v", hold)
		}
	}

	ev, err := d.Capture(ctx, buildName, "", "browsers")
	if err != nil {
		t.Fatalf("capture: %v", err)
	}

	if _, err := d.Destroy(ctx, buildName); err != nil {
		t.Fatalf("let the builder go: %v", err)
	}

	return ev
}

// billetForTheDaemon is a static Linux billet for the daemon's machine, built from this module.
func billetForTheDaemon(t *testing.T) []byte {
	t.Helper()

	arch, err := exec.CommandContext(t.Context(), "docker", "version", "--format", "{{.Server.Arch}}").Output()
	if err != nil {
		t.Fatal(err)
	}

	mod, err := exec.CommandContext(t.Context(), "go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "billet")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", out, "./cmd/billet")
	cmd.Dir = filepath.Dir(strings.TrimSpace(string(mod)))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+strings.TrimSpace(string(arch)))

	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build billet for the daemon: %v\n%s", err, b)
	}

	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// randomHex is n random bytes in hex.
func randomHex(t *testing.T, n int) string {
	t.Helper()

	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}

	return hex.EncodeToString(b)
}
