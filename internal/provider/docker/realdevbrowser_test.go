package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

	if err := d.ReclaimGolden(ctx, builder); err != nil {
		t.Errorf("reclaim the golden: %v", err)
	}

	if err := d.FetchGolden(ctx, "", ev); !errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("the golden after its reclaim: %v, want ErrGoldenAbsent", err)
	}
}
