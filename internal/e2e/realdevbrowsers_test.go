package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sessions "github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/docker"
	"github.com/billet-dev/billet/internal/workspace"
)

// devBrowserAcceptance is what BILLET_TEST_DEV_BROWSER must say for this test to run: its golden is
// an image of Google's Chrome, whose license the person running it accepts by saying so (#584).
const devBrowserAcceptance = "accept-google-chrome"

// daemonBillet builds this tree's billet, static, for the machine the local Docker daemon runs.
func daemonBillet(t *testing.T) []byte {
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

// A DEV BROWSER SESSION RUNS THROUGH THE REAL PLANE AND WIRE ON THE LOCAL DAEMON (#1031), assembled as
// the CLI assembles it: a browser golden built by the dev backend, held, captured and published
// through the workspace controller with its host's fingerprint; a session started from it, its
// engine starting Chrome and learning a guest whose CPUs are the session's own; charged while it
// runs; and released on its container's proof that it is gone, its charge handed back.
func TestARealDevBrowserSessionRunsThroughThePlane(t *testing.T) {
	if os.Getenv("BILLET_TEST_DEV_BROWSER") != devBrowserAcceptance {
		t.Skipf("BILLET_TEST_DEV_BROWSER=%s accepts Google's Chrome license for this test's image", devBrowserAcceptance)
	}

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	billet := daemonBillet(t)

	var owner string

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		owner = deployment

		d, err := docker.NewDevBrowsers(docker.DevBrowsersOptions{Owner: deployment, Dir: t.TempDir(),
			ChromeAccepted: true, Billet: func() ([]byte, error) { return billet, nil }, Log: testLogger(t)})
		if err != nil {
			t.Fatalf("NewDevBrowsers: %v", err)
		}

		return d
	}

	// A PLANE NEEDS A TIER TO LISTEN FOR, which no backend that runs no job may be: one on docker, which
	// no node here runs, so it places nothing.
	tier := config.Tier{Label: testTier, Provider: config.ProviderDocker, VCPU: 2, Memory: 2 * config.GiB,
		Disk: 10 * config.GiB, Image: testImage, RunnerGroup: testGroup, GuestOS: config.GuestLinux,
		Trust: config.WorkloadTrusted, Workflows: []string{"acme/test/.github/workflows/e2e.yml@refs/heads/main"},
		Command: []string{"sleep", "300"}}

	s := newStack(t, overTheWire, withBackend(config.ProviderDevDocker, build),
		withTiers([]config.Tier{tier}),
		withConfigure(func(c *config.Config) {
			c.Server.Browsers = &config.BrowsersConfig{
				GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
			}
		}))

	// WHAT THE DAEMON HOLDS OF THIS DEPLOYMENT'S GOES WITH THE TEST, its containers and its images.
	t.Cleanup(func() {
		for _, args := range [][]string{
			{"sh", "-c", "docker ps -aq --filter label=sh.billet.dev-browser.owner=" + owner + " | xargs -r docker rm -f"},
			{"sh", "-c", "docker images -q --filter label=sh.billet.dev-browser.image=" + owner + " | xargs -r docker rmi -f"},
		} {
			if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil { //nolint:noctx // a cleanup's own, past t.Context
				t.Errorf("remove what the test left: %v: %s", err, out)
			}
		}
	})

	stop := s.run(t)
	defer stop()

	g, err := s.scheduler.Browsers().BuildGolden(t.Context(), workspaceImage, workspaceVCPU, workspaceMemory, "e2e")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	waitUntilWithin(t, 20*time.Minute, "the dev golden to be published with its host's fingerprint", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		if got.State == workspace.GoldenFailed {
			t.Fatalf("the dev golden failed: %s", got.Detail)
		}

		known, err := s.alloc.NodeFingerprints(t.Context(), got.FingerprintKey())
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		g = got

		return got.State == workspace.GoldenPublished && known[s.node] == got.Evidence.Fingerprint
	})

	if !strings.HasPrefix(g.Evidence.Disk, "sha256:") || g.Kind != workspace.GoldenBrowser {
		t.Fatalf("the dev golden was published as %s on %q", g.Kind, g.Evidence.Disk)
	}

	awaitBrowserGoldenOn(t, s, g, s.node)

	app := anApplication(t, s)
	before := usedVCPU(t, s)

	sess, err := s.scheduler.Browsers().Start(t.Context(), browserctl.StartRequest{ApplicationID: app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var got sessions.Session

	waitUntilWithin(t, 3*time.Minute, "the dev session to run", func() bool {
		got, err = s.alloc.BrowserSession(t.Context(), sess.ID)
		if err != nil {
			t.Fatalf("read session: %v", err)
		}

		if got.State == sessions.StateReleased || got.State == sessions.StateFailed {
			t.Fatalf("the dev session ended before it ran: %s (%s)", got.State, got.Reason)
		}

		return got.State == sessions.StateRunning
	})

	id, err := guestbrowser.DecodeIdentity([]byte(got.Identity))
	if err != nil || !strings.HasPrefix(id.UserAgent, "Mozilla/") || id.CPUs != workspaceVCPU {
		t.Errorf("the running session's identity reads %q (%v), want Chrome's own with %d CPUs", got.Identity, err,
			workspaceVCPU)
	}

	name := provider.InstanceName(got.ComputeID)
	if !listed(t, s.provider, name) {
		t.Fatalf("a running session's container %s is not on its host", name)
	}

	if used := usedVCPU(t, s); used != before+workspaceVCPU {
		t.Errorf("a running session charges %d vCPU, want %d", used-before, workspaceVCPU)
	}

	if err := s.scheduler.Browsers().Release(t.Context(), sess.ID, sessions.ReleaseExplicit,
		"application "+app.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}

	var ended sessions.Session

	waitUntilWithin(t, 3*time.Minute, "the dev session to be released", func() bool {
		ended, err = s.alloc.BrowserSession(t.Context(), sess.ID)
		if err != nil {
			t.Fatalf("read session: %v", err)
		}

		return ended.State == sessions.StateReleased
	})

	cmp, err := s.alloc.WorkspaceCompute(t.Context(), ended.ComputeID)
	if err != nil {
		t.Fatalf("read the session's compute: %v", err)
	}

	if cmp.Phase != workspace.PhaseGone || cmp.GoneProof != workspace.ProofTeardownStopped {
		t.Errorf("a released session's compute is %s (%s), want gone on the backend's proof", cmp.Phase, cmp.GoneProof)
	}

	if listed(t, s.provider, name) {
		t.Errorf("a released session's container %s is still on its host", name)
	}

	if used := usedVCPU(t, s); used != before {
		t.Errorf("after the release the deployment charges %d vCPU, want %d", used, before)
	}
}
