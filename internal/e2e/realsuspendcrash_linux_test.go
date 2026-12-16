//go:build linux

package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// The environment a crash matrix's phase process reads: which phase it is, the directory every
// phase's stack lives in, and the step a crash phase is killed at (crashAt reads
// BILLET_CRASH_AT itself, in a build with the billetcrash tag).
const (
	crashPhaseEnv = "BILLET_TEST_CRASH_PHASE"
	crashDirEnv   = "BILLET_TEST_CRASH_DIR"
	crashStepEnv  = "BILLET_TEST_CRASH_STEP"
	crashAtEnv    = "BILLET_CRASH_AT"
)

// The steps the matrix kills a node at: internal/provider/firecracker's closed list of a
// suspension's and a resume's (crash.go's crashSteps), by the selector each answers to. A
// failed suspension's undo's two steps are not driven here: nothing this harness can do makes a
// suspension fail after its barrier without breaking the host it runs on.
var (
	crashSuspendSteps = []string{"suspend-begun", "suspend-barrier", "suspend-snapshots", "suspend-scratch",
		"suspend-captured", "suspend-sealed", "suspend-recorded", "suspend-complete", "suspend-renamed"}
	crashResumeSteps = []string{"resume-claimed", "resume-root", "resume-placed", "resume-loading", "resume-loaded",
		"resume-waking", "resume-claim-woken", "resume-woken"}
)

// crashRun is what every phase of one matrix shares, written by its setup and by each recovery.
type crashRun struct {
	Workspace string `json:"workspace"`
	Golden    string `json:"golden"`
	// Spent are the generations a recovery has seen claimed or consumed: each must stay spent,
	// and none may ever be eligible again (ADR-017's at most once).
	Spent []string `json:"spent"`
}

func readCrashRun(t *testing.T, dir string) crashRun {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		t.Fatalf("read the matrix's run: %v", err)
	}

	var run crashRun
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatalf("decode the matrix's run: %v", err)
	}

	return run
}

func writeCrashRun(t *testing.T, dir string, run crashRun) {
	t.Helper()

	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "run.json"), raw, 0o600); err != nil {
		t.Fatalf("write the matrix's run: %v", err)
	}
}

// ADR-017'S CRASH MATRIX ON A REAL FIRECRACKER HOST, INSIDE ITS OWN SANDBOX (#514): a workspace
// is suspended and resumed through the control plane, and the node process is killed (SIGKILL,
// nothing deferred runs) at each step of a suspension and of a resume in turn. After each, the
// whole stack is started again over the same state and must recover: the workspace settles
// running, suspended or needing recovery; at most one VMM of it runs, and one exactly when it
// runs; it is charged exactly when it runs; no generation once claimed or consumed is ever
// eligible again; and one needing recovery is recovered through its owner's request.
//
// Each phase is this test binary run again as a process of its own, by exact name, inside the
// same sandbox (its environment carries it): the setup, each crash, each recovery and the
// teardown. A crash phase dies at its step; the binary must be built with -tags billetcrash, and
// a build without it skips. Nothing here touches a production node: the sandbox's chroot base,
// jail uids, network and Ceph pools are its own (requireRealWorkspaceHost).
//
// NOT MEASURED HERE: a host's reboot, a Ceph outage mid-suspension, and a failed suspension's
// undo (see crashSuspendSteps).
func TestRealFirecrackerSuspendCrashMatrix(t *testing.T) {
	if os.Getenv(crashPhaseEnv) != "" {
		t.Skip("this process runs one phase of the matrix (TestRealFirecrackerSuspendCrashPhase)")
	}

	if !crashBuild {
		t.Skip("build the e2e tests with -tags billetcrash to run the crash matrix")
	}

	if _, ok := requireRealWorkspaceHost(t); !ok {
		return
	}

	dir := t.TempDir()

	// THE TEARDOWN RUNS WHATEVER BECAME OF THE MATRIX, its workspace destroyed and its golden removed.
	t.Cleanup(func() {
		if _, err := runCrashPhase(t, dir, "teardown", ""); err != nil {
			t.Errorf("teardown: %v", err)
		}
	})

	if _, err := runCrashPhase(t, dir, "setup", ""); err != nil {
		t.Fatalf("setup: %v", err)
	}

	for _, step := range slices.Concat(crashSuspendSteps, crashResumeSteps) {
		began := time.Now()

		killed, err := runCrashPhase(t, dir, "crash", step)
		if err != nil {
			t.Fatalf("step %s: the crash phase failed rather than dying at the step: %v", step, err)
		}

		if !killed {
			t.Fatalf("step %s: the node was never killed there; the step was not reached", step)
		}

		if _, err := runCrashPhase(t, dir, "recover", step); err != nil {
			t.Fatalf("step %s: the recovery after the crash failed: %v", step, err)
		}

		t.Logf("step %s: killed, recovered and checked in %s", step, time.Since(began).Round(time.Second))
	}
}

// runCrashPhase runs one phase as a process of its own and answers whether it was killed by
// SIGKILL, as a crash phase is at its step; any other end but a pass is an error.
func runCrashPhase(t *testing.T, dir, phase, step string) (bool, error) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRealFirecrackerSuspendCrashPhase$",
		"-test.v", "-test.timeout=30m", "-test.count=1")
	cmd.Env = append(os.Environ(), crashPhaseEnv+"="+phase, crashDirEnv+"="+dir, crashStepEnv+"="+step)

	// NEVER THE STEP FROM THE START: a phase sets it only once it has brought its workspace to
	// where the step is reached from.
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, crashAtEnv+"=") })

	out, err := cmd.CombinedOutput()

	t.Logf("phase %s %s:\n%s", phase, step, tail(out, 4000))

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGKILL {
			return true, nil
		}
	}

	if err != nil {
		return false, err
	}

	if strings.Contains(string(out), "--- SKIP") {
		return false, errors.New("the phase skipped")
	}

	return false, nil
}

// tail is the last n bytes of out.
func tail(out []byte, n int) string {
	if len(out) > n {
		out = out[len(out)-n:]
	}

	return string(out)
}

// TestRealFirecrackerSuspendCrashPhase is one phase of the crash matrix, run only by
// TestRealFirecrackerSuspendCrashMatrix as a process of its own.
func TestRealFirecrackerSuspendCrashPhase(t *testing.T) {
	phase, dir, step := os.Getenv(crashPhaseEnv), os.Getenv(crashDirEnv), os.Getenv(crashStepEnv)
	if phase == "" || dir == "" {
		t.Skip("run by TestRealFirecrackerSuspendCrashMatrix")
	}

	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	s, stop := crashStack(t, env, dir)
	defer stop()

	switch phase {
	case "setup":
		crashSetup(t, s, dir)
	case "crash":
		crashAtStep(t, s, dir, step)
	case "recover":
		crashRecover(t, s, dir)
	case "teardown":
		crashTeardown(t, env, s, dir)
	default:
		t.Fatalf("no phase %q", phase)
	}
}

// crashStack is the stack every phase runs over the matrix's one directory: a node whose
// Firecracker keeps its generations and scratch under that directory, as a node's state
// directory holds them, and an egress host whose records it reuses, as a restarted node does.
func crashStack(t *testing.T, env realWorkspaceHost, dir string) (*stack, func()) {
	t.Helper()

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		client, err := ceph.New(env.ceph, ceph.WithMapOwner("e2e-"+deployment[:8]), ceph.WithBinary(env.sandbox.RBD))
		if err != nil {
			t.Fatalf("ceph.New: %v", err)
		}

		host := egress.NewHost(filepath.Join(dir, "egress"), slog.Default())
		t.Cleanup(host.Close)
		host.Prepare(t.Context())

		if err := host.Ready(); err != nil {
			t.Fatalf("this host cannot apply a workspace's list: %v", err)
		}

		p, err := firecracker.New(deployment, config.FirecrackerConfig{
			KernelImage: env.kernel, Bridge: env.sandbox.Bridge, WorkspaceNetwork: env.pool,
			WorkspaceVolume: config.GiB, ChrootBase: env.sandbox.ChrootBase, JailUIDMin: env.sandbox.JailUIDMin,
			JailUIDCount: env.sandbox.JailUIDCount,
		}, app.FirecrackerRootDisk(client), firecracker.WithBootWait(30*time.Second), firecracker.WithEgress(host),
			firecracker.WithGenerations(firecracker.GenerationsDir(filepath.Join(dir, "node"))),
			firecracker.WithScratch(filepath.Join(dir, "node", "scratch")), firecracker.WithLogger(slog.Default()))
		if err != nil {
			t.Fatalf("firecracker.New: %v", err)
		}

		return p
	}

	if err := os.MkdirAll(filepath.Join(dir, "stack"), 0o700); err != nil {
		t.Fatal(err)
	}

	s := newStackIn(t, filepath.Join(dir, "stack"), newPlane(t), overTheWire,
		withBackend(config.ProviderFirecracker, build), withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}},
			}
		}))

	stop := s.run(t)

	return s, stop
}

// crashSetup builds the matrix's golden through the plane and a workspace from it, and waits
// for the workspace to run.
func crashSetup(t *testing.T, s *stack, dir string) {
	t.Helper()

	ctl := s.scheduler.Workspaces()

	g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: os.Getenv("BILLET_TEST_GOLDEN_IMAGE"), VCPU: 2, Memory: config.GiB,
		RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	// THE GOLDEN IS RECORDED BEFORE ITS BUILD IS WAITED FOR, so the teardown removes one that stalled.
	writeCrashRun(t, dir, crashRun{Golden: g.ID})

	waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		if got.State == workspace.GoldenFailed {
			t.Fatalf("golden %s failed", got.ID)
		}

		return got.State == workspace.GoldenPublished
	})

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "crash-matrix", GoldenID: g.ID,
		By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	writeCrashRun(t, dir, crashRun{Golden: g.ID, Workspace: ws.ID})

	awaitWorkspace(t, s, ws.ID, workspace.StateRunning)
}

// crashAtStep brings the workspace to where step is reached from (running for a suspension's,
// suspended for a resume's), then sets the step and asks the operation that passes it. The
// process is killed there; one that outlives the wait never reached the step, which fails it.
func crashAtStep(t *testing.T, s *stack, dir, step string) {
	t.Helper()

	run := readCrashRun(t, dir)
	ctl := s.scheduler.Workspaces()

	suspending := strings.HasPrefix(step, "suspend-")

	from, ask := workspace.StateSuspended, workspace.RequestResume
	if suspending {
		from, ask = workspace.StateRunning, workspace.RequestSuspend
	}

	if got := workspaceIn(t, s, run.Workspace); got.State != from {
		other := workspace.RequestSuspend
		if suspending {
			other = workspace.RequestResume
		}

		if err := ctl.Request(t.Context(), run.Workspace, other, "octocat"); err != nil {
			t.Fatalf("bring the workspace from %s toward %s: %v", got.State, from, err)
		}

		awaitWorkspace(t, s, run.Workspace, from)
	}

	// FROM HERE THE NODE DIES AT THE STEP.
	t.Setenv(crashAtEnv, step)

	if err := ctl.Request(t.Context(), run.Workspace, ask, "octocat"); err != nil {
		t.Fatalf("request %s: %v", ask, err)
	}

	time.Sleep(5 * time.Minute)

	t.Fatalf("the node was not killed at %s within five minutes of asking %s; the workspace is %s", step, ask,
		workspaceIn(t, s, run.Workspace).State)
}

// crashRecover starts the stack again over what the crash left, lets it recover, and checks
// what ADR-017's matrix holds; a workspace needing recovery is recovered through its owner's
// request, so the next step starts from a workspace that runs or is suspended.
func crashRecover(t *testing.T, s *stack, dir string) {
	t.Helper()

	run := readCrashRun(t, dir)

	if err := s.runner.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// SETTLED: in a state a recovery ends in, with nothing asked of it outstanding.
	settled := func(ws workspace.Workspace) bool {
		switch ws.State {
		case workspace.StateRunning, workspace.StateSuspended, workspace.StateNeedsRecovery:
			return ws.Request == workspace.RequestNone
		}

		return false
	}

	var ws workspace.Workspace

	waitUntilWithin(t, 5*time.Minute, "the workspace to settle after the crash", func() bool {
		ws = workspaceIn(t, s, run.Workspace)

		return settled(ws)
	})

	t.Logf("after the crash the workspace is %s on %s", ws.State, ws.CurrentCompute)

	crashCheck(t, s, &run, ws)

	if ws.State == workspace.StateNeedsRecovery {
		if err := s.scheduler.Workspaces().Request(t.Context(), run.Workspace, workspace.RequestRecover,
			"octocat"); err != nil {
			t.Fatalf("request recover: %v", err)
		}

		ws = awaitWorkspace(t, s, run.Workspace, workspace.StateRunning)

		crashCheck(t, s, &run, ws)
	}

	writeCrashRun(t, dir, run)
}

// crashCheck holds what the matrix's rows require of a settled workspace: at most one VMM of it
// runs, and one exactly when it runs; it is charged exactly when it runs; and no generation once
// spent is eligible again, the spent ones recorded for every later phase.
func crashCheck(t *testing.T, s *stack, run *crashRun, ws workspace.Workspace) {
	t.Helper()

	instances, err := s.provider.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	computes, err := s.alloc.WorkspaceComputesOf(t.Context(), run.Workspace)
	if err != nil {
		t.Fatalf("read the workspace's computes: %v", err)
	}

	var ours []string

	for _, inst := range instances {
		for i := range computes {
			if inst.Name == provider.InstanceName(computes[i].ID) {
				ours = append(ours, inst.Name)
			}
		}
	}

	running := ws.State == workspace.StateRunning

	switch {
	case len(ours) > 1:
		t.Errorf("%d VMMs of the workspace are listed: %v", len(ours), ours)
	case running && (len(ours) != 1 || ours[0] != provider.InstanceName(ws.CurrentCompute)):
		t.Errorf("the workspace runs on %s and the host lists %v", ws.CurrentCompute, ours)
	case !running && len(ours) != 0:
		t.Errorf("the workspace is %s and the host lists %v", ws.State, ours)
	}

	charged := 0
	if running {
		charged = 2
	}

	if got := usedVCPU(t, s); got != charged {
		t.Errorf("the workspace is %s and %d vCPU are charged, want %d", ws.State, got, charged)
	}

	gens, err := s.alloc.Generations(t.Context(), run.Workspace)
	if err != nil {
		t.Fatalf("read the generations: %v", err)
	}

	for i := range gens {
		g := &gens[i]
		spent := slices.Contains(run.Spent, g.ID)

		switch g.State {
		case workspace.GenerationClaimed, workspace.GenerationConsumed:
			if !spent {
				run.Spent = append(run.Spent, g.ID)
			}
		case workspace.GenerationEligible:
			if spent {
				t.Errorf("generation %s, spent before, is eligible again", g.ID)
			}
		}
	}

	t.Logf("generations: %s", describeGenerations(gens))
}

func describeGenerations(gens []workspace.Generation) string {
	parts := make([]string, 0, len(gens))
	for i := range gens {
		parts = append(parts, fmt.Sprintf("%s=%s", gens[i].ID, gens[i].State))
	}

	return strings.Join(parts, " ")
}

// crashTeardown destroys the matrix's workspace through its owner's request and removes its
// golden, whatever state they were left in.
func crashTeardown(t *testing.T, env realWorkspaceHost, s *stack, dir string) {
	t.Helper()

	// A SETUP THAT NEVER RECORDED ITS GOLDEN MADE NOTHING TO REMOVE.
	if _, err := os.Stat(filepath.Join(dir, "run.json")); errors.Is(err, os.ErrNotExist) {
		return
	}

	run := readCrashRun(t, dir)

	if run.Workspace != "" {
		ws := workspaceIn(t, s, run.Workspace)

		if ws.State != workspace.StateDestroyed {
			if err := s.scheduler.Workspaces().Request(t.Context(), run.Workspace, workspace.RequestDestroy,
				"octocat"); err != nil {
				t.Errorf("request destroy: %v", err)
			} else {
				awaitWorkspace(t, s, run.Workspace, workspace.StateDestroyed)
			}
		}
	}

	if run.Golden != "" {
		g, err := s.alloc.Golden(t.Context(), run.Golden)
		if err != nil {
			t.Errorf("read the golden: %v", err)

			return
		}

		env.removeGolden(t, g)
	}
}
