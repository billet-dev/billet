package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/provider"
)

// devBrowserAcceptance is what BILLET_TEST_DEV_BROWSER must say for the real test to run: its image
// installs Google's Chrome, whose license the person running it accepts by saying so (#584), and
// its build takes minutes and the network.
const devBrowserAcceptance = "accept-google-chrome"

// billetForDaemon builds this tree's billet, static, for the daemon's machine.
func billetForDaemon(t *testing.T, d *DevBrowsers) []byte {
	t.Helper()

	arch, err := d.daemonArch(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	goarch := map[config.Arch]string{config.ArchX64: "amd64", config.ArchARM64: "arm64"}[arch]

	mod, err := exec.CommandContext(t.Context(), "go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "billet")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", out, "./cmd/billet")
	cmd.Dir = filepath.Dir(strings.TrimSpace(string(mod)))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goarch)

	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build billet for the daemon: %v\n%s", err, b)
	}

	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// randomID is 32 lower-case hex digits, as a lease's id.
func randomID(t *testing.T) string {
	t.Helper()

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}

	return hex.EncodeToString(b)
}

// A DEV BROWSER BACKEND RUNS A SESSION ON THE REAL DAEMON (#1031): its golden built from Google's
// Chrome and this billet, held and captured; a session started from it in a container of its own,
// its engine starting Chrome with its sandbox on under the backend's seccomp profile and learning a
// guest whose CPUs are the container's own; a start asked again answered by the same container,
// another session's dial refused; and the session destroyed and proved gone, its golden reclaimed.
func TestARealDevBrowserSessionRunsAndEnds(t *testing.T) {
	if os.Getenv("BILLET_TEST_DEV_BROWSER") != devBrowserAcceptance {
		t.Skipf("BILLET_TEST_DEV_BROWSER=%s accepts Google's Chrome license for this test's image", devBrowserAcceptance)
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	ctx := t.Context()
	owner := "realdev-" + randomID(t)[:12]

	var billet []byte

	d, err := NewDevBrowsers(DevBrowsersOptions{Owner: owner, Dir: t.TempDir(), ChromeAccepted: true,
		Billet: func() ([]byte, error) { return billet, nil }})
	if err != nil {
		t.Fatal(err)
	}

	billet = billetForDaemon(t, d)

	builder, compute, session := randomID(t), randomID(t), randomID(t)
	buildName, name := provider.InstanceName(builder), provider.InstanceName(compute)

	// T.CONTEXT IS CANCELLED BEFORE A CLEANUP RUNS, so the cleanup's own outlives it.
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_, rmErr := d.run(ctx, "rm", "--force", name)
		_, imageErr := d.run(ctx, "image", "rm", "--force", imageTag(builder))

		if rmErr != nil && !isAlreadyGone(rmErr) || imageErr != nil && !imageMissing(imageErr) {
			t.Errorf("the test's container or image was left: %v, %v", rmErr, imageErr)
		}
	})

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

	if missing := ev.Missing(); missing != "" || !strings.HasPrefix(ev.Disk, "sha256:") {
		t.Fatalf("the golden's evidence lacks its %s: %+v", missing, ev)
	}

	if err := d.FetchGolden(ctx, "", ev); err != nil {
		t.Fatalf("the golden's image on the daemon: %v", err)
	}

	spec := devSessionSpec(t, nil)
	spec.Name, spec.Browser.SessionID, spec.Workspace.WorkspaceID = name, session, session
	spec.VCPU, spec.Memory = 2, 2*config.GiB

	inst, err := d.LaunchBrowser(ctx, spec, "", ev)
	if err != nil {
		t.Fatalf("launch the session: %v", err)
	}

	conn, err := d.dial(ctx, name, session, guestbrowser.ControlPort)
	if err != nil {
		t.Fatal(err)
	}

	id := guestbrowser.Identity{
		Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
		Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
		Scale: 1, Device: guestbrowser.DeviceDesktop, Mode: guestbrowser.ModeHeadful,
	}

	started, err := guestbrowser.StartLearning(ctx, conn, id, nil, 0)
	_ = conn.Close()

	if err != nil {
		t.Fatalf("start Chrome through the engine: %v", err)
	}

	if !strings.HasPrefix(started.Product, "Chrome/") || started.Identity.CPUs != 2 {
		t.Errorf("the engine started %q with %d CPUs, want Chrome with the container's 2", started.Product,
			started.Identity.CPUs)
	}

	// ASKED AGAIN, THE SAME CONTAINER, its browser still running.
	again, err := d.LaunchBrowser(ctx, spec, "", ev)
	if err != nil || again.ID != inst.ID {
		t.Errorf("a start asked again answered %+v, %v; want the same container %s", again, err, short(inst.ID))
	}

	status := func() guestbrowser.Report {
		t.Helper()

		c, err := d.dial(ctx, name, session, guestbrowser.ControlPort)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = c.Close() }()

		r, err := guestbrowser.Status(ctx, c)
		if err != nil {
			t.Fatal(err)
		}

		return r
	}

	if r := status(); r.State != guestbrowser.StateRunning || r.Launch != started.Launch {
		t.Errorf("the engine reports %+v, want launch %s running", r, started.Launch)
	}

	if _, err := d.DialBrowser(ctx, name, randomID(t), guestbrowser.CDPPort); !errors.Is(err, provider.ErrNotWorkspace) {
		t.Errorf("another session's dial: %v, want ErrNotWorkspace", err)
	}

	var stop net.Conn

	if stop, err = d.dial(ctx, name, session, guestbrowser.ControlPort); err != nil {
		t.Fatal(err)
	}

	// A PROFILE SAVED AND RESTORED THROUGH THE EXEC'S PIPES, both ways: the stop's pack comes back
	// whole, and a start from it is answered.
	var pack bytes.Buffer

	size, err := guestbrowser.Stop(ctx, stop, started.Launch, true, &pack)
	_ = stop.Close()

	if err != nil || size <= 0 || int64(pack.Len()) != size {
		t.Fatalf("stop the browser saving its profile: %d bytes said, %d read, %v", size, pack.Len(), err)
	}

	restore, err := d.dial(ctx, name, session, guestbrowser.ControlPort)
	if err != nil {
		t.Fatal(err)
	}

	restored, err := guestbrowser.StartLearning(ctx, restore, id, bytes.NewReader(pack.Bytes()), size)
	_ = restore.Close()

	if err != nil || restored.Launch == "" || restored.Launch == started.Launch {
		t.Fatalf("start the browser from its saved profile: %+v, %v", restored, err)
	}

	if stop, err = d.dial(ctx, name, session, guestbrowser.ControlPort); err != nil {
		t.Fatal(err)
	}

	_, err = guestbrowser.Stop(ctx, stop, restored.Launch, false, nil)
	_ = stop.Close()

	if err != nil {
		t.Errorf("stop the restored browser: %v", err)
	}

	// THE REAL CONTAINER IS THIS DEPLOYMENT'S, UNDER THE PROFILE, and holds its golden from a reclaim.
	described, err := d.run(ctx, "container", "inspect", "--format",
		"{{index .Config.Labels \""+devOwnerLabel+"\"}} {{index .Config.Labels \""+ownerLabel+"\"}}|{{json .HostConfig.SecurityOpt}}|{{.HostConfig.Init}}", name)
	if err != nil {
		t.Fatal(err)
	}

	if want := owner + " |"; !strings.HasPrefix(described, want) || !strings.Contains(described, "seccomp=") ||
		!strings.HasSuffix(strings.TrimSpace(described), "|true") {
		t.Errorf("the session's container is described %q, want this deployment's own label alone, its seccomp "+
			"profile and an init", described)
	}

	if err := d.ReclaimGolden(ctx, builder); !errors.Is(err, provider.ErrGoldenInUse) {
		t.Errorf("reclaiming a golden a session runs from: %v, want ErrGoldenInUse", err)
	}

	if teardown, err := d.Destroy(ctx, inst.ID); err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("destroy the session: %v, %v", teardown, err)
	}

	if _, found, err := d.Find(ctx, name); err != nil || found {
		t.Errorf("the session after its destroy: found %v, %v", found, err)
	}

	realDevGatedSession(t, d, ev, id)

	if err := d.ReclaimGolden(ctx, builder); err != nil {
		t.Errorf("reclaim the golden: %v", err)
	}

	if err := d.FetchGolden(ctx, "", ev); !errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("the golden after its reclaim: %v, want ErrGoldenAbsent", err)
	}
}

// testGate is the dev deployment's gate as internal/app makes it: the gateway's registry and its
// address book, a session named by its id's digest; and what it was asked to forget.
type testGate struct {
	reg     *browsergateway.Registry
	sources *browsergateway.Sources

	mu       sync.Mutex
	admitted map[string]testAdmission
	forgot   []string
}

// testAdmission is what a container, by its whole id, was admitted as.
type testAdmission struct {
	name, session string
	addr          netip.Addr
}

func (g *testGate) Admit(name, container string, addr netip.Addr, session string, hosts []string) error {
	d := browsergateway.Digest(sha256.Sum256([]byte(session)))

	if err := g.sources.Bind(addr, d); err != nil {
		return err
	}

	g.mu.Lock()
	g.admitted[container] = testAdmission{name: name, session: session, addr: addr}
	g.mu.Unlock()

	return g.reg.Register("test", d, browsergateway.Rule{Hosts: hosts})
}

func (g *testGate) Admitted(name string) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for container, was := range g.admitted {
		if was.name == name {
			return container, true
		}
	}

	return "", false
}

// Forget forgets the one container whose whole id begins with container.
func (g *testGate) Forget(container string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	var matched []string

	for id := range g.admitted {
		if container != "" && strings.HasPrefix(id, container) {
			matched = append(matched, id)
		}
	}

	if len(matched) != 1 {
		return
	}

	was := g.admitted[matched[0]]
	d := browsergateway.Digest(sha256.Sum256([]byte(was.session)))

	g.sources.Unbind(was.addr, d)
	g.reg.Forget("test", d)
	delete(g.admitted, matched[0])

	g.forgot = append(g.forgot, matched[0]+" "+was.session)
}

// A GATED DEV SESSION REACHES ONLY ITS LISTED HOSTS, THROUGH ITS GATEWAY (#1031): on the dev network,
// which reaches nothing else, its Chrome loads a listed host through the gateway; a name the list
// does not name and an address named literally are refused; its container dials nothing directly,
// by address or by name; and its destroy forgets its address.
func realDevGatedSession(t *testing.T, d *DevBrowsers, ev provider.SnapshotEvidence, id guestbrowser.Identity) {
	t.Helper()

	ctx := t.Context()

	network, host, prefix, err := d.SessionNetwork(ctx)
	if err != nil {
		t.Fatalf("the dev network: %v", err)
	}

	t.Cleanup(func() {
		if _, err := d.run(context.WithoutCancel(ctx), "network", "rm", network); err != nil {
			t.Errorf("remove the dev network: %v", err)
		}
	})

	// FOUND AGAIN, THE SAME NETWORK.
	if again, againHost, _, err := d.SessionNetwork(ctx); err != nil || again != network || againHost != host {
		t.Errorf("the dev network asked again: %s at %s, %v; want %s at %s", again, againHost, err, network, host)
	}

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", netip.AddrPortFrom(host, 0).String())
	if err != nil {
		t.Fatalf("listen on the dev network's %s: %v", host, err)
	}

	gate := &testGate{reg: browsergateway.NewRegistry(), sources: browsergateway.NewSources(),
		admitted: map[string]testAdmission{}}

	g, err := browsergateway.New(browsergateway.Config{Registry: gate.reg, Resolver: net.DefaultResolver,
		Deny: []netip.Prefix{prefix}, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	gctx, stop := context.WithCancel(ctx)
	served := make(chan error, 1)

	go func() { served <- g.ServeSources(gctx, l, gate.sources) }()

	t.Cleanup(func() {
		stop()
		<-served
	})

	d.UseGate(network, "http://"+l.Addr().String(), gate)

	compute, session := randomID(t), randomID(t)
	name := provider.InstanceName(compute)

	t.Cleanup(func() {
		if _, err := d.run(context.WithoutCancel(ctx), "rm", "--force", name); err != nil && !isAlreadyGone(err) {
			t.Errorf("the gated session's container was left: %v", err)
		}
	})

	spec := devSessionSpec(t, []string{"example.com"})
	spec.Name, spec.Browser.SessionID, spec.Workspace.WorkspaceID = name, session, session
	spec.VCPU, spec.Memory = 2, 2*config.GiB

	inst, err := d.LaunchBrowser(ctx, spec, "", ev)
	if err != nil {
		t.Fatalf("launch the gated session: %v", err)
	}

	conn, err := d.dial(ctx, name, session, guestbrowser.ControlPort)
	if err != nil {
		t.Fatal(err)
	}

	// RECORDING THE HOSTS ITS PAGES NAME (#1587), which its proxy must leave as the origins' names.
	started, err := guestbrowser.StartHeld(ctx, conn, id.Chosen(), true, nil, true, nil, 0)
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

	// THE POSITIVE CONTROL: its listed host loads through the gateway, so the refusals below are the
	// list's and the network's.
	pg := openPage(t, cdpConn, "https://example.com/")

	if outcome, took := pg.fetch(t, "https://www.iana.org/"); outcome != "refused" {
		t.Errorf("the gated session fetched an unlisted name: %s after %s, want refused", outcome, took)
	}

	if outcome, took := pg.fetch(t, "https://9.9.9.9/"); outcome != "refused" {
		t.Errorf("the gated session fetched an address named literally: %s after %s, want refused", outcome, took)
	}

	if outcome, took := pg.fetch(t, "https://example.com/"); outcome != "reached" {
		t.Errorf("the gated session fetched its listed host again: %s after %s, want reached", outcome, took)
	}

	_ = cdpConn.Close()

	// THE PROXIED CHROME RECORDS ITS ORIGINS BY NAME, a listed one answered.
	recorded, err := d.dial(ctx, name, session, guestbrowser.ControlPort)
	if err != nil {
		t.Fatal(err)
	}

	hosts, err := guestbrowser.HostsOn(ctx, recorded, started.Launch)
	_ = recorded.Close()

	if err != nil {
		t.Fatalf("read the hosts the proxied Chrome recorded: %v", err)
	}

	answered := false

	for _, h := range hosts.Hosts {
		if h.Host == "example.com" && h.Answered {
			answered = true
		}
	}

	if !answered {
		t.Errorf("the proxied Chrome recorded %+v, want example.com answered", hosts)
	}

	t.Logf("the proxied Chrome recorded %+v", hosts)

	// THE POSITIVE CONTROL: the same probe reaches its gateway, so the refusals below are the network's.
	gatewayPort := strconv.Itoa(int(netip.MustParseAddrPort(l.Addr().String()).Port()))
	if out, err := d.run(ctx, "exec", inst.ID, "timeout", "10", "bash", "-c",
		"exec 3<>/dev/tcp/"+host.String()+"/"+gatewayPort); err != nil {
		t.Fatalf("the gated session's container could not reach its gateway: %v: %s", err, out)
	}

	// AROUND THE GATEWAY, NOTHING: no address answers its container, no name resolves in it, and
	// another session's container is not reached (no traffic between its containers).
	for _, probe := range []string{
		"exec 3<>/dev/tcp/9.9.9.9/443",
		"exec 3<>/dev/tcp/1.1.1.1/53",
		"getent hosts example.com",
	} {
		out, err := d.run(ctx, "exec", inst.ID, "timeout", "10", "bash", "-c", probe)
		if err == nil {
			t.Errorf("the gated session's container ran %q around its gateway: %s", probe, out)
		}
	}

	// NO RAW SOCKET, which would forge another session's address.
	if caps, err := d.run(ctx, "container", "inspect", "--format", "{{json .HostConfig.CapDrop}}", inst.ID); err != nil ||
		!strings.Contains(caps, "NET_RAW") {
		t.Errorf("the gated session's container drops %s (%v), want NET_RAW among them", caps, err)
	}

	// DESTROYED AS A NODE DESTROYS IT: by the id its Find answers, the short one `docker ps` prints.
	found, ok, err := d.Find(ctx, name)
	if err != nil || !ok {
		t.Fatalf("Find the gated session: %v, %v", ok, err)
	}

	if teardown, err := d.Destroy(ctx, found.ID); err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("destroy the gated session by %s: %v, %v", found.ID, teardown, err)
	}

	gate.mu.Lock()
	forgot := slices.Clone(gate.forgot)
	left := len(gate.admitted)
	gate.mu.Unlock()

	if len(forgot) != 1 || !strings.HasSuffix(forgot[0], " "+session) || left != 0 {
		t.Errorf("the gated session's destroy by %s forgot %v and left %d admitted, want its address forgotten",
			found.ID, forgot, left)
	}

	d.UseGate("", "", nil)
}
