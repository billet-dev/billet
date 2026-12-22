//go:build linux

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// The environment a crash matrix's phase process reads: which phase it is, the directory every
// phase's stack lives in, the step a crash phase is to be killed at, the step a recovery is
// armed with from its start (killed during its own reconciliation), and where the hook writes
// its receipt and the matrix's nonce it carries. crashAt itself reads BILLET_CRASH_AT,
// BILLET_CRASH_RECEIPT and BILLET_CRASH_NONCE, in a build with the billetcrash tag.
const (
	crashPhaseEnv   = "BILLET_TEST_CRASH_PHASE"
	crashDirEnv     = "BILLET_TEST_CRASH_DIR"
	crashStepEnv    = "BILLET_TEST_CRASH_STEP"
	crashArmEnv     = "BILLET_TEST_CRASH_ARMED"
	crashSandboxEnv = "BILLET_TEST_CRASH_SANDBOX"
	// crashRowsEnv names the rows a run walks, comma-separated, by the step each is killed at
	// (an undo's row by its undo step): a shake-out of a few on a new host. Unset walks them all.
	crashRowsEnv    = "BILLET_TEST_CRASH_ROWS"
	crashAtEnv      = "BILLET_CRASH_AT"
	crashReceiptEnv = "BILLET_CRASH_RECEIPT"
	crashNonceEnv   = "BILLET_CRASH_NONCE"
)

// The rows of the matrix: internal/provider/firecracker's closed list of crash steps (crash.go's
// crashSteps), by the selector each answers to. A suspension's are driven from a running
// workspace, a resume's from a suspended one. A suspension killed before its record is durable
// is undone at the next ask, so an undo's two steps are driven in two stages: killed at
// suspend-sealed, then killed again at the undo's step during the recovery's reconciliation.
var (
	crashSuspendSteps = []string{"suspend-begun", "suspend-barrier", "suspend-snapshots", "suspend-scratch",
		"suspend-captured", "suspend-sealed", "suspend-recorded", "suspend-complete", "suspend-renamed"}
	crashResumeSteps = []string{"resume-claimed", "resume-root", "resume-placed", "resume-loading", "resume-loaded",
		"resume-waking", "resume-claim-woken", "resume-woken"}
	crashUndoSteps = []string{"undo-invalidated", "undo-resumed"}
)

// The least time the matrix starts with: an hour for its setup and the teardown's own allowance,
// which the rows stop short of, and a quarter of an hour a row, each up to a five minute crash
// and a nine minute recovery; all nineteen rows want just under six hours.
const (
	crashSetupBudget  = time.Hour
	crashRowBudget    = 15 * time.Minute
	crashTeardownTime = 30 * time.Minute
)

// crashRow is one row of the matrix: the step its node is killed at, and for an undo's row the
// step its recovery is killed at again.
type crashRow struct{ step, armed string }

// name is what crashRowsEnv calls the row: its step, or an undo's step.
func (r crashRow) name() string {
	if r.armed != "" {
		return r.armed
	}

	return r.step
}

// crashRows are the rows this run walks, in the matrix's order: every row, or those
// crashRowsEnv names, each of which must be one.
func crashRows() ([]crashRow, error) {
	var all []crashRow

	for _, step := range slices.Concat(crashSuspendSteps, crashResumeSteps) {
		all = append(all, crashRow{step: step})
	}

	for _, undo := range crashUndoSteps {
		all = append(all, crashRow{step: "suspend-sealed", armed: undo})
	}

	named := os.Getenv(crashRowsEnv)
	if named == "" {
		return all, nil
	}

	want := map[string]bool{}

	for name := range strings.SplitSeq(named, ",") {
		name = strings.TrimSpace(name)
		if !slices.ContainsFunc(all, func(r crashRow) bool { return r.name() == name }) {
			return nil, fmt.Errorf("%s names %q, which is no row of the matrix", crashRowsEnv, name)
		}

		want[name] = true
	}

	return slices.DeleteFunc(all, func(r crashRow) bool { return !want[r.name()] }), nil
}

// crashUndoneBefore are the suspension's steps before its record is durable: one killed there is
// undone, its original VMM kept running, never a generation.
var crashUndoneBefore = []string{"suspend-begun", "suspend-barrier", "suspend-snapshots", "suspend-scratch",
	"suspend-captured", "suspend-sealed"}

// crashRun is what every phase of one matrix shares, written by its setup, by each crash before
// it arms its step, and by each recovery.
type crashRun struct {
	Workspace string `json:"workspace"`
	Golden    string `json:"golden"`
	// Baseline is the vCPU the stack charges with the golden published and before the workspace
	// is created, read as the real workspace test reads it: what the workspace charges is
	// counted above it, never from zero.
	Baseline int `json:"baseline"`
	// Compute is the workspace's running compute before a suspension's crash: the one a crash
	// before the suspension's record is durable must leave it running on.
	Compute string `json:"compute,omitempty"`
	// Generation is the generation a resume's crash was asked to load: whatever became of it, it
	// is never eligible again once the resume was asked.
	Generation string `json:"generation,omitempty"`
	// VMM is the process the workspace's VMM ran as before a suspension's crash, by its pid and
	// its start time: a suspension undone keeps that very VMM, never one started again.
	VMM vmmProcess `json:"vmm"`
	// Before are the generations recorded before a suspension's crash: the one it makes is the
	// one not among them.
	Before []string `json:"before,omitempty"`
	// Spent are the generations ever seen claimed or consumed: each must stay spent.
	Spent []string `json:"spent"`
}

// vmmProcess is one VMM process in the sandbox: its jail (its instance's name), its pid, and its
// start time in clock ticks since boot, which tell it from a process given the pid since.
type vmmProcess struct {
	Jail  string `json:"jail"`
	PID   int    `json:"pid"`
	Start string `json:"start"`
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

	// RENAMED INTO PLACE, so a phase killed mid-write leaves the last whole record for the teardown.
	if err := os.WriteFile(filepath.Join(dir, "run.json.new"), raw, 0o600); err != nil {
		t.Fatalf("write the matrix's run: %v", err)
	}

	if err := os.Rename(filepath.Join(dir, "run.json.new"), filepath.Join(dir, "run.json")); err != nil {
		t.Fatalf("publish the matrix's run: %v", err)
	}
}

// ADR-017'S CRASH MATRIX ON A REAL FIRECRACKER HOST, INSIDE ITS OWN SANDBOX (#514): a workspace
// is suspended and resumed through the control plane, and its stack's process is killed
// (SIGKILL, nothing deferred runs) at each step of a suspension, of a resume and of a failed
// suspension's undo in turn. After each, the whole stack is started again over the same state
// and must recover:
//   - a suspension killed before its record is durable leaves the original VMM running, and one
//     killed after it leaves a complete, eligible generation holding the checkout;
//   - the workspace settles running, suspended or needing recovery, and one needing recovery is
//     recovered through its owner, its checkout kept;
//   - at most one Firecracker process runs in the sandbox, and one exactly when the workspace
//     runs, the one its ledger names, read from the processes and from the provider both;
//   - it is charged exactly when it runs, once any compute left is proved gone;
//   - a generation a resume was asked to load is never eligible again, nor is any once spent.
//
// Each phase is this test binary run again as a process of its own, by exact name, inside the
// same sandbox: the setup, each crash, each recovery and the teardown. A crash phase's death is
// credited only on the hook's own receipt (its step and this matrix's nonce) and a SIGKILL; any
// other phase must exit cleanly and its sandbox's record of its outcome say it passed. The binary must be built with -tags
// billetcrash, and a build without it skips. Nothing here touches a production node or
// production's Ceph: the sandbox's chroot base, jail uids, network and test pools are its own,
// and the production override is refused.
//
// NOT MEASURED HERE: a host's reboot, a Ceph outage mid-suspension, and how many times a
// generation's snapshot was loaded across processes (the ledger's states and the one running
// VMM are what is held).
func TestRealFirecrackerSuspendCrashMatrix(t *testing.T) {
	if os.Getenv(crashPhaseEnv) != "" {
		t.Skip("this process runs one phase of the matrix (TestRealFirecrackerSuspendCrashPhase)")
	}

	if !crashBuild {
		t.Skip("build the e2e tests with -tags billetcrash to run the crash matrix")
	}

	refuseProductionCeph(t)

	// READ IN THE OUTER RUN TOO, before the sandbox: the test cache keys a run on what its process
	// read, so a shake-out of a few rows is never replayed as the whole matrix.
	t.Logf("%s=%q (every row when empty)", crashRowsEnv, os.Getenv(crashRowsEnv))

	if _, ok := requireRealWorkspaceHost(t); !ok {
		return
	}

	// A NAME THAT IS NO ROW IS REFUSED before the setup makes anything.
	rows, err := crashRows()
	if err != nil {
		t.Fatal(err)
	}

	// EACH ROW A CRASH AND A RECOVERY OF MINUTES: a deadline shorter than this ends the binary
	// mid-row, with no teardown run. Refused before the setup makes anything.
	budget := crashSetupBudget + time.Duration(len(rows))*crashRowBudget

	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < budget {
		t.Fatalf("%d rows of the crash matrix need %s; run it with -timeout %s", len(rows), budget,
			budget+time.Hour)
	}

	// THE ROWS END BEFORE THE TEST'S DEADLINE BY THE TEARDOWN'S ALLOWANCE, so a row that runs
	// long fails while the registered teardown still has time to run.
	walk, cancelRows := context.WithCancel(t.Context())
	if deadline, ok := t.Deadline(); ok {
		walk, cancelRows = context.WithDeadline(t.Context(), deadline.Add(-crashTeardownTime))
	}

	defer cancelRows()

	dir := t.TempDir()
	nonce := rand.Text()

	// THE TEARDOWN RUNS WHATEVER BECAME OF THE MATRIX, on a context of its own, since the test's
	// is cancelled before its cleanups run.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), crashTeardownTime-time.Minute)
		defer cancel()

		if err := runCrashPhase(ctx, t, dir, nonce, "teardown", "", "", false); err != nil {
			t.Errorf("teardown: %v", err)
		}
	})

	if err := runCrashPhase(walk, t, dir, nonce, "setup", "", "", false); err != nil {
		t.Fatalf("setup: %v", err)
	}

	row := func(step, armed string) {
		began := time.Now()

		if err := runCrashPhase(walk, t, dir, nonce, "crash", step, "", true); err != nil {
			t.Fatalf("step %s: %v", step, err)
		}

		label := step

		// A RECOVERY ARMED with a step is killed during its own reconciliation, at that step.
		if armed != "" {
			label += ", then " + armed

			if err := runCrashPhase(walk, t, dir, nonce, "recover", step, armed, true); err != nil {
				t.Fatalf("step %s: %v", label, err)
			}
		}

		if err := runCrashPhase(walk, t, dir, nonce, "recover", step, "", false); err != nil {
			t.Fatalf("step %s: the recovery after the crash failed: %v", label, err)
		}

		t.Logf("step %s: killed, recovered and checked in %s", label, time.Since(began).Round(time.Second))
	}

	for _, r := range rows {
		row(r.step, r.armed)
	}
}

// refuseProductionCeph refuses the production override the real tests otherwise take: the
// matrix kills processes mid-write, and only a throwaway cluster may take that.
func refuseProductionCeph(t *testing.T) {
	t.Helper()

	if os.Getenv("BILLET_TEST_CEPH_PRODUCTION") != "" {
		t.Fatal("the crash matrix never runs against production's Ceph; unset BILLET_TEST_CEPH_PRODUCTION")
	}
}

// runCrashPhase runs one phase as a process of its own, which enters the matrix's sandbox as
// its own inner run does (realsandbox.Enter), recording its outcome in a file of the phase's
// own rather than the matrix's. A phase that must die is credited only on its receipt, naming
// the step it was killed at and this matrix's nonce, and a SIGKILL; any other phase must exit
// cleanly and its outcome say it passed. Its temporary files are the matrix directory's, so a
// killed one leaves none elsewhere.
func runCrashPhase(ctx context.Context, t *testing.T, dir, nonce, phase, step, armed string, dies bool) error {
	t.Helper()

	tmp := filepath.Join(dir, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}

	// ROOT'S ALONE, as Enter requires of the directory an outcome is recorded in.
	outcomes := filepath.Join(dir, "outcomes")
	if err := os.MkdirAll(outcomes, 0o700); err != nil {
		return err
	}

	receipt := filepath.Join(dir, "receipt")
	outcome := filepath.Join(outcomes, "outcome")

	for _, f := range []string{receipt, outcome} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRealFirecrackerSuspendCrashPhase$", "-test.v",
		"-test.timeout=30m", "-test.count=1")

	// NEVER A STEP FROM THE START: a crash phase arms its own only once it has brought its
	// workspace to where the step is reached from, and an armed recovery arms its own.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, crashAtEnv+"=") || strings.HasPrefix(kv, realsandbox.EnvResult+"=") ||
			strings.HasPrefix(kv, "TMPDIR=") || strings.HasPrefix(kv, "GOTMPDIR=")
	})
	cmd.Env = append(cmd.Env, crashPhaseEnv+"="+phase, crashDirEnv+"="+dir, crashStepEnv+"="+step,
		crashArmEnv+"="+armed, crashReceiptEnv+"="+receipt, crashNonceEnv+"="+nonce,
		crashSandboxEnv+"="+os.Getenv(realsandbox.EnvName), realsandbox.EnvResult+"="+outcome, "TMPDIR="+tmp,
		"GOTMPDIR="+tmp)

	out, err := cmd.CombinedOutput()

	t.Logf("phase %s %s %s:\n%s", phase, step, armed, tail(out, 64<<10))

	killed := false

	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGKILL {
			killed = true
		}
	}

	if dies {
		want := step
		if armed != "" {
			want = armed
		}

		got, rerr := os.ReadFile(receipt)

		switch {
		case !killed && err == nil:
			return fmt.Errorf("the phase was meant to die at %s, and exited 0", want)
		case !killed:
			return fmt.Errorf("the phase was meant to die at %s, and ended: %w", want, err)
		case rerr != nil:
			return fmt.Errorf("the phase was killed with no receipt from the hook at %s, so not at that step: %w",
				want, rerr)
		case string(bytes.TrimSpace(got)) != want+" "+nonce:
			return fmt.Errorf("the phase was killed at %q, not at %s of this matrix", bytes.TrimSpace(got), want)
		}

		return nil
	}

	if err != nil {
		return err
	}

	said, err := os.ReadFile(outcome)
	if err != nil {
		return fmt.Errorf("the phase exited 0 with no record of its outcome: %w", err)
	}

	if string(said) != "pass" {
		return fmt.Errorf("the phase exited 0 and recorded %q, not a pass", said)
	}

	return nil
}

// tail is the last n bytes of out.
func tail(out []byte, n int) string {
	if len(out) > n {
		out = out[len(out)-n:]
	}

	return string(out)
}

// TestRealFirecrackerSuspendCrashPhase is one phase of the crash matrix, run only by
// TestRealFirecrackerSuspendCrashMatrix as a process of its own inside its sandbox, which it
// enters as an inner run (it is already inside), its outcome recorded where the matrix named.
func TestRealFirecrackerSuspendCrashPhase(t *testing.T) {
	phase, dir := os.Getenv(crashPhaseEnv), os.Getenv(crashDirEnv)
	if phase == "" || dir == "" {
		t.Skip("run by TestRealFirecrackerSuspendCrashMatrix")
	}

	refuseProductionCeph(t)

	// NEVER A SANDBOX OF ITS OWN, refused before Enter could make one: a phase outside the
	// matrix's would find none of its state.
	if name := os.Getenv(realsandbox.EnvName); name == "" || name != os.Getenv(crashSandboxEnv) {
		t.Fatal("a crash matrix's phase runs only inside the matrix's own sandbox")
	}

	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	// A RECOVERY ARMED FROM ITS START is killed during its own reconciliation.
	if armed := os.Getenv(crashArmEnv); armed != "" {
		t.Setenv(crashAtEnv, armed)
	}

	s, stop := crashStack(t, env, dir, phase != "teardown")
	defer stop()

	step := os.Getenv(crashStepEnv)

	switch phase {
	case "setup":
		crashSetup(t, s, dir)
	case "crash":
		crashAtStep(t, env, s, dir, step)
	case "recover":
		crashRecover(t, env, s, dir, step)
	case "teardown":
		crashTeardown(t, env, s, dir)
	default:
		t.Fatalf("no phase %q", phase)
	}
}

// crashStack is the stack every phase runs over the matrix's one directory: a node whose
// Firecracker keeps its generations and scratch under that directory, as a node's state
// directory holds them, and an egress host whose records it reuses, as a restarted node does.
// A phase's stack leaves its VMMs running when it ends (keep), since the next phase is to find
// them; the teardown's sweeps what is left.
func crashStack(t *testing.T, env realWorkspaceHost, dir string, keep bool) (*stack, func()) {
	t.Helper()

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		client, err := ceph.New(env.ceph, ceph.WithMapOwner("e2e-"+deployment[:8]), ceph.WithBinary(env.sandbox.RBD), ceph.WithCephBinary(env.sandbox.Ceph))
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
			KernelImage: env.kernel, KernelDir: filepath.Dir(env.kernel), Bridge: env.sandbox.Bridge,
			WorkspaceNetwork: env.pool,
			WorkspaceVolume:  config.GiB, ChrootBase: env.sandbox.ChrootBase, JailUIDMin: env.sandbox.JailUIDMin,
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

	opts := []stackOpt{overTheWire, withBackend(config.ProviderFirecracker, build),
		withConfigure(func(c *config.Config) {
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}},
			}
		})}
	if keep {
		opts = append(opts, func(c *stackConfig) { c.keepInstances = true })
	}

	s := newStackIn(t, filepath.Join(dir, "stack"), newPlane(t), opts...)
	stop := s.run(t)

	return s, stop
}

// awaitRealWorkspace is awaitWorkspace with a real host's bound: a Firecracker start, a capture
// or a load takes longer than the simulated backend's.
func awaitRealWorkspace(t *testing.T, s *stack, id string, want workspace.State) workspace.Workspace {
	t.Helper()

	var ws workspace.Workspace

	waitUntilWithin(t, 3*time.Minute, "workspace "+id+" to be "+string(want), func() bool {
		ws = workspaceIn(t, s, id)

		return ws.State == want
	})

	return ws
}

// crashSetup builds the matrix's golden through the plane and a workspace from it, once the
// node's fingerprint for the golden is recorded, and waits for the workspace to run.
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

	var published workspace.Golden

	waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		if got.State == workspace.GoldenFailed {
			t.Fatalf("golden %s failed", got.ID)
		}

		published = got

		return got.State == workspace.GoldenPublished
	})

	// A HOST IS PLACED ON ONLY ONCE ITS FINGERPRINT FOR THE GOLDEN IS RECORDED.
	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+published.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), published.FingerprintKey())
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == published.Evidence.Fingerprint
	})

	baseline := usedVCPU(t, s)
	writeCrashRun(t, dir, crashRun{Golden: g.ID, Baseline: baseline})

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "crash-matrix", GoldenID: g.ID,
		By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	writeCrashRun(t, dir, crashRun{Golden: g.ID, Workspace: ws.ID, Baseline: baseline})

	awaitRealWorkspace(t, s, ws.ID, workspace.StateRunning)
}

// crashAtStep brings the workspace to where step is reached from (running for a suspension's,
// suspended for a resume's), records what the recovery is to hold against, then arms the step
// and asks the operation that passes it. The process is killed there; one that outlives the wait
// never reached the step, which fails it.
func crashAtStep(t *testing.T, env realWorkspaceHost, s *stack, dir, step string) {
	t.Helper()

	run := readCrashRun(t, dir)
	ctl := s.scheduler.Workspaces()

	suspending := strings.HasPrefix(step, "suspend-")

	from, ask, toward := workspace.StateSuspended, workspace.RequestResume, workspace.RequestSuspend
	if suspending {
		from, ask, toward = workspace.StateRunning, workspace.RequestSuspend, workspace.RequestResume
	}

	if got := workspaceIn(t, s, run.Workspace); got.State != from {
		// EVERY RESUME THE MATRIX ASKS is of a generation never seen spent, and once it runs, that
		// generation is consumed by the one compute started from it, and spent for every later row.
		var resumed string

		if toward == workspace.RequestResume {
			if resumed = eligibleGeneration(t, s, run.Workspace); slices.Contains(run.Spent, resumed) {
				t.Fatalf("generation %s, spent before, is eligible again", resumed)
			}
		}

		now := requestUntil(t, s, run.Workspace, toward, got.State, from)

		if resumed != "" {
			g := generationNamed(t, s, run.Workspace, resumed)
			if g.State != workspace.GenerationConsumed || startedFrom(t, s, run.Workspace, g) != now.CurrentCompute {
				t.Fatalf("a resume of %s runs on %s, and the generation is %s, claimed by %s", g.ID,
					now.CurrentCompute, g.State, g.ClaimedBy)
			}

			run.Spent = append(run.Spent, resumed)
		}
	}

	ws := workspaceIn(t, s, run.Workspace)
	run.Compute, run.Generation, run.VMM, run.Before = "", "", vmmProcess{}, nil

	if suspending {
		run.Compute = ws.CurrentCompute

		vmms := sandboxVMMs(t, env.sandbox.ChrootBase)
		if len(vmms) != 1 || vmms[0].Jail != provider.InstanceName(ws.CurrentCompute) {
			t.Fatalf("the workspace runs on %s and the sandbox's VMMs are %v", ws.CurrentCompute, vmms)
		}

		run.VMM = vmms[0]

		gens, err := s.alloc.Generations(t.Context(), run.Workspace)
		if err != nil {
			t.Fatalf("read the generations: %v", err)
		}

		for i := range gens {
			run.Before = append(run.Before, gens[i].ID)
		}
	} else {
		run.Generation = eligibleGeneration(t, s, run.Workspace)

		if slices.Contains(run.Spent, run.Generation) {
			t.Fatalf("generation %s, spent before, is eligible again", run.Generation)
		}
	}

	writeCrashRun(t, dir, run)

	// FROM HERE THE NODE DIES AT THE STEP.
	t.Setenv(crashAtEnv, step)

	if err := ctl.Request(t.Context(), run.Workspace, ask, "octocat"); err != nil {
		t.Fatalf("request %s: %v", ask, err)
	}

	// ASKED AGAIN WHILE REFUSED: a suspend asked before the guest's hold listens comes back
	// undone, the workspace where it was with nothing outstanding, and is asked once more.
	deadline := time.Now().Add(5 * time.Minute)

	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)

		if now := workspaceIn(t, s, run.Workspace); now.State == from && now.Request == workspace.RequestNone {
			t.Logf("the %s came back refused, the workspace %s; asking again", ask, now.State)

			// THE REFUSED ATTEMPT'S GENERATION IS NOT THE ROW'S: recorded among those there before,
			// and the run written again, so the recovery holds the row to the one its crash made.
			gens, err := s.alloc.Generations(t.Context(), run.Workspace)
			if err != nil {
				t.Fatalf("read the generations: %v", err)
			}

			// ONLY THE REFUSED ONES, INVALID: one the controller may already be writing again on its own
			// is the crash's, never a baseline.
			for i := range gens {
				if gens[i].State == workspace.GenerationInvalid && !slices.Contains(run.Before, gens[i].ID) {
					run.Before = append(run.Before, gens[i].ID)
				}
			}

			writeCrashRun(t, dir, run)

			if err := ctl.Request(t.Context(), run.Workspace, ask, "octocat"); err != nil {
				t.Fatalf("request %s again: %v", ask, err)
			}
		}
	}

	t.Fatalf("the node was not killed at %s within five minutes of asking %s; the workspace is %s", step, ask,
		workspaceIn(t, s, run.Workspace).State)
}

// requestUntil asks ask of the workspace until it reaches want, asking again while it comes
// back refused: still in the state it was asked from (was), with nothing outstanding. A suspend
// asked before the guest's hold listens is refused and undone, and nothing asks it again; the
// matrix's own moves are not what it tests.
func requestUntil(t *testing.T, s *stack, id string, ask workspace.Request, was, want workspace.State,
) workspace.Workspace {
	t.Helper()

	ctl := s.scheduler.Workspaces()

	if err := ctl.Request(t.Context(), id, ask, "octocat"); err != nil {
		t.Fatalf("bring the workspace from %s to %s: %v", was, want, err)
	}

	var ws workspace.Workspace

	waitUntilWithin(t, 5*time.Minute, "workspace "+id+" to be "+string(want), func() bool {
		ws = workspaceIn(t, s, id)

		if ws.State == was && ws.Request == workspace.RequestNone {
			t.Logf("the %s came back refused, the workspace %s; asking again", ask, ws.State)

			if err := ctl.Request(t.Context(), id, ask, "octocat"); err != nil {
				t.Fatalf("ask %s again: %v", ask, err)
			}
		}

		return ws.State == want
	})

	return ws
}

// eligibleGeneration is the one eligible generation of a suspended workspace, which must hold
// its checkout.
func eligibleGeneration(t *testing.T, s *stack, id string) string {
	t.Helper()

	gens, err := s.alloc.Generations(t.Context(), id)
	if err != nil {
		t.Fatalf("read the generations: %v", err)
	}

	ws := workspaceIn(t, s, id)

	var eligible []string

	for i := range gens {
		if gens[i].State == workspace.GenerationEligible {
			eligible = append(eligible, gens[i].ID)
		}
	}

	if len(eligible) != 1 || eligible[0] != ws.VolumeHolder {
		t.Fatalf("a suspended workspace has eligible generations %v and its checkout is held by %s; want one, "+
			"holding it", eligible, ws.VolumeHolder)
	}

	return eligible[0]
}

// crashRecover starts the stack again over what the crash left, lets it recover, and checks what
// ADR-017's matrix holds for step; a workspace needing recovery is recovered through its owner,
// and checked again.
func crashRecover(t *testing.T, env realWorkspaceHost, s *stack, dir, step string) {
	t.Helper()

	run := readCrashRun(t, dir)

	// THE NODE RECOVERS AT ITS REGISTRATION, retrying what it could not read, as a restarted one
	// does; the matrix only watches.
	//
	// SETTLED: in a state a recovery ends in, unchanged for twenty seconds (a stale request the
	// allocator keeps for its recovery to supersede is allowed), and charged as its state says,
	// so any compute left is proved gone.
	var ws workspace.Workspace

	stableSince, last := time.Now(), workspace.State("")

	waitUntilWithin(t, 6*time.Minute, "the workspace to settle after the crash", func() bool {
		ws = workspaceIn(t, s, run.Workspace)

		if ws.State != last {
			last, stableSince = ws.State, time.Now()
		}

		switch ws.State {
		case workspace.StateRunning, workspace.StateSuspended, workspace.StateNeedsRecovery:
		default:
			return false
		}

		return time.Since(stableSince) > 20*time.Second && usedVCPU(t, s) == chargeOf(&run, ws)
	})

	t.Logf("after the crash at %s the workspace is %s on %s (request %q)", step, ws.State, ws.CurrentCompute,
		ws.Request)

	crashOutcome(t, env, s, &run, step, ws)

	crashCheck(t, env, s, &run, ws)

	if ws.State == workspace.StateNeedsRecovery {
		volume := ws.Volume

		var claimant string

		if run.Generation != "" {
			claimant = resumeClaimHeld(t, s, &run)
		}

		if err := s.scheduler.Workspaces().Recover(t.Context(), run.Workspace, "octocat"); err != nil {
			t.Fatalf("recover: %v", err)
		}

		ws = awaitRealWorkspace(t, s, run.Workspace, workspace.StateRunning)

		if ws.Volume != volume {
			t.Errorf("the recovery moved the workspace's checkout from %s to %s", volume, ws.Volume)
		}

		crashCheck(t, env, s, &run, ws)

		// THE OWNER'S RECOVERY STARTS FROM THE GOLDEN, never the lost generation, which it invalidates,
		// the one compute ever started from it unchanged.
		if run.Generation != "" {
			g := generationOf(t, s, &run)
			if g.State != workspace.GenerationInvalid {
				t.Errorf("the owner's recovery after a resume left its generation %s %s; want invalid", g.ID, g.State)
			}

			if got := startedFrom(t, s, run.Workspace, g); got != claimant {
				t.Errorf("after the owner's recovery generation %s was started on %s; want only %s", g.ID, got, claimant)
			}

			current, err := s.alloc.WorkspaceCompute(t.Context(), ws.CurrentCompute)
			if err != nil {
				t.Fatalf("read the recovered compute: %v", err)
			}

			if current.GenerationID != "" {
				t.Errorf("the owner's recovery started %s from generation %s; want the golden", current.ID,
					current.GenerationID)
			}
		}
	}

	writeCrashRun(t, dir, run)
}

// generationOf is the generation a resume's row asked to load.
func generationOf(t *testing.T, s *stack, run *crashRun) workspace.Generation {
	t.Helper()

	return generationNamed(t, s, run.Workspace, run.Generation)
}

// generationNamed is the workspace's generation id, which must still be recorded.
func generationNamed(t *testing.T, s *stack, workspaceID, id string) workspace.Generation {
	t.Helper()

	gens, err := s.alloc.Generations(t.Context(), workspaceID)
	if err != nil {
		t.Fatalf("read the generations: %v", err)
	}

	for i := range gens {
		if gens[i].ID == id {
			return gens[i]
		}
	}

	t.Fatalf("generation %s, which a resume was asked to load, is no longer recorded", id)

	return workspace.Generation{}
}

// startedFrom is the one compute of the workspace started from g, which must be the one its claim
// names: a generation runs at most once, so a second compute started from it fails the test.
func startedFrom(t *testing.T, s *stack, workspaceID string, g workspace.Generation) string {
	t.Helper()

	computes, err := s.alloc.WorkspaceComputesOf(t.Context(), workspaceID)
	if err != nil {
		t.Fatalf("read the workspace's computes: %v", err)
	}

	var from []string

	for i := range computes {
		if computes[i].GenerationID == g.ID {
			from = append(from, computes[i].ID)
		}
	}

	if len(from) != 1 || from[0] != g.ClaimedBy {
		t.Errorf("generation %s was started on %v and is claimed by %q; want one compute, the one it names", g.ID,
			from, g.ClaimedBy)

		return ""
	}

	return from[0]
}

// resumeClaimHeld holds a resume's generation, before its owner's recovery, to its claim: claimed,
// by the one compute of the workspace started from it, never let go or invalidated early. It
// answers that compute.
func resumeClaimHeld(t *testing.T, s *stack, run *crashRun) string {
	t.Helper()

	g := generationOf(t, s, run)
	claimant := startedFrom(t, s, run.Workspace, g)

	if g.State != workspace.GenerationClaimed || claimant == "" {
		t.Errorf("a resume needing recovery left its generation %s %s, claimed by %q; want claimed by the compute "+
			"started from it", g.ID, g.State, g.ClaimedBy)
	}

	return claimant
}

// crashOutcome holds a row to what ADR-017 and ADR-059 say its crash leaves, before any owner's
// recovery could hide it. A suspension killed before its record is durable is undone: the very
// VMM it began on (its pid and start time) runs on, holding the checkout, and the generation it
// made is invalid. One killed after it is complete: the generation it made is the one eligible,
// holding the checkout. A resume never leaves its workspace suspended, its generation claimed; one
// killed once its guest was recorded woken in its jail runs on the compute that claimed the
// generation, which is consumed; one killed at any step before is never answered running (its
// VMM, absent or never released, is ended) and needs recovery. A completed suspension's VMM is
// gone, by its own pid and start time, whatever its jail says.
func crashOutcome(t *testing.T, env realWorkspaceHost, s *stack, run *crashRun, step string, ws workspace.Workspace) {
	t.Helper()

	if !strings.HasPrefix(step, "suspend-") {
		if step != "resume-woken" {
			if ws.State != workspace.StateNeedsRecovery {
				t.Errorf("a resume killed at %s, before its guest was recorded woken, left the workspace %s; want "+
					"needing recovery", step, ws.State)
			}

			return
		}

		if ws.State != workspace.StateRunning {
			t.Errorf("a resume killed once its guest was recorded woken left the workspace %s; want running", ws.State)

			return
		}

		gens, err := s.alloc.Generations(t.Context(), run.Workspace)
		if err != nil {
			t.Fatalf("read the generations: %v", err)
		}

		for i := range gens {
			if gens[i].ID == run.Generation && (gens[i].State != workspace.GenerationConsumed ||
				startedFrom(t, s, run.Workspace, gens[i]) != ws.CurrentCompute) {
				t.Errorf("a resume killed once woken runs on %s, and its generation %s is %s, claimed by %s; want "+
					"consumed by the compute it runs on", ws.CurrentCompute, gens[i].ID, gens[i].State, gens[i].ClaimedBy)
			}
		}

		return
	}

	gens, err := s.alloc.Generations(t.Context(), run.Workspace)
	if err != nil {
		t.Fatalf("read the generations: %v", err)
	}

	var made []workspace.Generation

	for i := range gens {
		if !slices.Contains(run.Before, gens[i].ID) {
			made = append(made, gens[i])
		}
	}

	if len(made) != 1 {
		t.Errorf("a suspension killed at %s made generations %s; want one", step, describeGenerations(made))

		return
	}

	if !slices.Contains(crashUndoneBefore, step) {
		if ws.State != workspace.StateSuspended {
			t.Errorf("a suspension killed at %s, after its record was durable, left the workspace %s; want "+
				"suspended", step, ws.State)

			return
		}

		if got := eligibleGeneration(t, s, run.Workspace); got != made[0].ID {
			t.Errorf("a suspension killed at %s made %s, and %s is the eligible one", step, made[0].ID, got)
		}

		// GONE BY ITS OWN IDENTITY, not only by its jail, which a faulty teardown could remove first.
		if processRuns(t, run.VMM) {
			t.Errorf("a suspension killed at %s completed, and the VMM it began on still runs: %v", step, run.VMM)
		}

		return
	}

	if ws.State != workspace.StateRunning || ws.CurrentCompute != run.Compute {
		t.Errorf("a suspension killed at %s left the workspace %s on %s; want it running on %s", step, ws.State,
			ws.CurrentCompute, run.Compute)
	}

	if ws.VolumeHolder != run.Compute {
		t.Errorf("a suspension killed at %s, undone, left the checkout held by %s; want %s", step, ws.VolumeHolder,
			run.Compute)
	}

	if made[0].State != workspace.GenerationInvalid {
		t.Errorf("a suspension killed at %s, undone, left its generation %s %s; want invalid", step, made[0].ID,
			made[0].State)
	}

	if vmms := sandboxVMMs(t, env.sandbox.ChrootBase); len(vmms) != 1 || vmms[0] != run.VMM {
		t.Errorf("a suspension killed at %s, undone, left the sandbox's VMMs %v; want the one it began on, %v",
			step, vmms, run.VMM)
	}
}

// chargeOf is what the stack charges with the workspace settled in ws's state: the setup's
// baseline, and the workspace's two vCPU only while it runs.
func chargeOf(run *crashRun, ws workspace.Workspace) int {
	if ws.State == workspace.StateRunning {
		return run.Baseline + 2
	}

	return run.Baseline
}

// crashCheck holds what the matrix's rows require of a settled workspace: at most one Firecracker
// process runs in the sandbox, one exactly when the workspace runs, and it is the one the ledger
// names, read from the processes themselves and from the provider's word both; it is charged
// exactly when it runs; a generation a resume was asked to load is never eligible again, nor is
// any once spent; and the spent ones are recorded for every later phase.
func crashCheck(t *testing.T, env realWorkspaceHost, s *stack, run *crashRun, ws workspace.Workspace) {
	t.Helper()

	running := ws.State == workspace.StateRunning
	name := provider.InstanceName(ws.CurrentCompute)

	vmms := sandboxVMMs(t, env.sandbox.ChrootBase)

	switch {
	case len(vmms) > 1:
		t.Errorf("%d VMM processes run in the sandbox: %v", len(vmms), vmms)
	case running && (len(vmms) != 1 || vmms[0].Jail != name):
		t.Errorf("the workspace runs on %s and the sandbox's VMM processes are %v", ws.CurrentCompute, vmms)
	case !running && len(vmms) != 0:
		t.Errorf("the workspace is %s and the sandbox's VMM processes are %v", ws.State, vmms)
	}

	instances, err := s.provider.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	listed := false

	for _, inst := range instances {
		executing := inst.Running && !inst.Ended

		if executing && inst.Name == name {
			listed = true
		}

		if executing && (!running || inst.Name != name) {
			t.Errorf("the provider lists %s executing, and the workspace is %s on %s", inst.Name, ws.State,
				ws.CurrentCompute)
		}
	}

	if running && !listed {
		t.Errorf("the workspace runs on %s, which the provider does not list executing", ws.CurrentCompute)
	}

	if got, want := usedVCPU(t, s), chargeOf(run, ws); got != want {
		t.Errorf("the workspace is %s and %d vCPU are charged, want %d (its setup's baseline %d, and 2 while it "+
			"runs)", ws.State, got, want, run.Baseline)
	}

	gens, err := s.alloc.Generations(t.Context(), run.Workspace)
	if err != nil {
		t.Fatalf("read the generations: %v", err)
	}

	asked := run.Generation == ""

	for i := range gens {
		g := &gens[i]

		if g.ID == run.Generation {
			asked = true

			if g.State == workspace.GenerationEligible {
				t.Errorf("generation %s, which a resume was asked to load, is eligible again", g.ID)
			}
		}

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

	if !asked {
		t.Errorf("generation %s, which a resume was asked to load, is no longer recorded", run.Generation)
	}

	t.Logf("generations: %s", describeGenerations(gens))
}

// sandboxVMMs is every process whose root directory is a jail's root under the sandbox's chroot
// base, by the kernel's identities (the root's device and inode), never by its arguments: a
// jailed VMM is pivoted into its jail, whatever its executable is called. Each is named by its
// jail, which is its instance's name. A read that fails for anything but a process gone fails
// the test: an inventory that left something out is could-not-tell, never none.
func sandboxVMMs(t *testing.T, base string) []vmmProcess {
	t.Helper()

	type identity struct{ dev, ino uint64 }

	roots := map[identity]string{}

	execs, err := os.ReadDir(base)
	if err != nil {
		t.Fatalf("read the sandbox's chroot base: %v", err)
	}

	// THE PROVIDER'S LAYOUT ALONE: a Firecracker executable's directory, each jail a directory in
	// it. What else the base holds (the lifecycle's lock files) is no jail.
	for _, e := range execs {
		if !e.IsDir() || !strings.Contains(e.Name(), "firecracker") {
			continue
		}

		jails, err := os.ReadDir(filepath.Join(base, e.Name()))
		if err != nil {
			t.Fatalf("read the jails under %s: %v", e.Name(), err)
		}

		for _, j := range jails {
			if !j.IsDir() {
				continue
			}

			var st syscall.Stat_t

			switch err := syscall.Lstat(filepath.Join(base, e.Name(), j.Name(), "root"), &st); {
			case errors.Is(err, syscall.ENOENT):
				continue
			case err != nil:
				t.Fatalf("read jail %s's root: %v", j.Name(), err)
			case st.Mode&syscall.S_IFMT == syscall.S_IFDIR:
				roots[identity{st.Dev, st.Ino}] = j.Name()
			}
		}
	}

	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatalf("read /proc: %v", err)
	}

	var found []vmmProcess

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}

		var root syscall.Stat_t

		switch err := syscall.Stat("/proc/"+e.Name()+"/root", &root); {
		case errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH):
			continue
		case err != nil:
			t.Fatalf("read process %d's root: %v", pid, err)
		}

		jail, ok := roots[identity{root.Dev, root.Ino}]
		if !ok {
			continue
		}

		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			t.Fatalf("read process %d's start time: %v", pid, err)
		}

		fields := statFields(stat)
		if len(fields) < 20 {
			t.Fatalf("process %d's stat is %q", pid, stat)
		}

		found = append(found, vmmProcess{Jail: jail, PID: pid, Start: fields[19]})
	}

	return found
}

// processRuns says whether the process p names still runs: its pid with the start time it had.
// A read that fails for anything but a process gone fails the test.
func processRuns(t *testing.T, p vmmProcess) bool {
	t.Helper()

	if p.PID == 0 {
		t.Fatal("no VMM process was recorded before the crash")
	}

	stat, err := os.ReadFile("/proc/" + strconv.Itoa(p.PID) + "/stat")
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH):
		return false
	case err != nil:
		t.Fatalf("read process %d: %v", p.PID, err)
	}

	fields := statFields(stat)
	if len(fields) < 20 {
		t.Fatalf("process %d's stat is %q", p.PID, stat)
	}

	// A ZOMBIE HAS ENDED: it runs nothing and holds nothing, waiting only to be reaped.
	return fields[19] == p.Start && fields[0] != "Z"
}

// statFields are a /proc/<pid>/stat's fields after the command, which ends at the last ')' since
// the command may hold one: the state first, the start time twentieth.
func statFields(stat []byte) []string {
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return nil
	}

	return strings.Fields(string(stat[i+1:]))
}

func describeGenerations(gens []workspace.Generation) string {
	parts := make([]string, 0, len(gens))
	for i := range gens {
		parts = append(parts, fmt.Sprintf("%s=%s", gens[i].ID, gens[i].State))
	}

	return strings.Join(parts, " ")
}

// crashTeardown destroys the matrix's workspace through its owner's request, sweeps whatever its
// stack still lists, and removes what it left in Ceph: the workspace's checkout and every clone
// of its computes in the trash, before its golden, which a trashed clone would otherwise hold.
func crashTeardown(t *testing.T, env realWorkspaceHost, s *stack, dir string) {
	t.Helper()

	// A SETUP THAT NEVER RECORDED ITS GOLDEN MADE NOTHING TO REMOVE.
	if _, err := os.Stat(filepath.Join(dir, "run.json")); errors.Is(err, os.ErrNotExist) {
		return
	}

	run := readCrashRun(t, dir)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Minute)
	defer cancel()

	var (
		computes    []workspace.Compute
		generations []string
	)

	// EVERY GENERATION THE WORKSPACE EVER HAD, read before its destroy, which discards them.
	if run.Workspace != "" {
		if gens, err := s.alloc.Generations(ctx, run.Workspace); err == nil {
			for i := range gens {
				generations = append(generations, gens[i].ID)
			}
		} else {
			t.Errorf("read the workspace's generations: %v", err)
		}
	}

	// WHATEVER THE STACK STILL LISTS, swept once the workspace's destroy has had its chance and
	// before its checkout is removed, which a VMM's mapping would hold.
	sweep := func() {
		instances, err := s.provider.List(ctx)
		if err != nil {
			t.Errorf("list what the matrix left: %v", err)

			return
		}

		for _, inst := range instances {
			if _, err := s.provider.Destroy(ctx, inst.ID); err != nil {
				t.Errorf("sweep %s: %v", inst.ID, err)
			}
		}
	}

	if run.Workspace == "" {
		sweep()
	} else {
		ws, err := s.alloc.Workspace(ctx, run.Workspace)
		if err != nil {
			t.Errorf("read the workspace: %v", err)
		}

		if err == nil && ws.State != workspace.StateDestroyed {
			if err := s.scheduler.Workspaces().Request(ctx, run.Workspace, workspace.RequestDestroy,
				"octocat"); err != nil {
				t.Errorf("request destroy: %v", err)
			} else {
				// A DESTROY THAT STALLS IS SAID, and everything below still runs.
				deadline := time.Now().Add(5 * time.Minute)

				for {
					now, err := s.alloc.Workspace(ctx, run.Workspace)
					if err == nil && now.State == workspace.StateDestroyed {
						break
					}

					if time.Now().After(deadline) {
						t.Errorf("the workspace was not destroyed within five minutes; it is %s (%v)", now.State, err)

						break
					}

					time.Sleep(2 * time.Second)
				}
			}
		}

		if computes, err = s.alloc.WorkspaceComputesOf(ctx, run.Workspace); err != nil {
			t.Errorf("read the workspace's computes: %v", err)
		}

		sweep()

		if ws.Volume != "" {
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+ws.Volume)
			env.purgeTrashed(t, ctx, ws.Volume)
		}
	}

	for i := range computes {
		env.purgeTrashed(t, ctx, provider.InstanceName(computes[i].ID))
	}

	// EACH SUSPENSION'S ROOT, renamed suspended-<generation> and left in the trash or the pool by a
	// row the matrix never resumed, which holds the golden's snapshot until it goes; trash rm
	// refuses an image with snapshots, so it is put back, its snapshots purged and removed.
	for _, g := range generations {
		purgeSuspended(t, ctx, env, "suspended-"+g)
	}

	if run.Golden != "" {
		g, err := s.alloc.Golden(ctx, run.Golden)
		if err != nil {
			t.Errorf("read the golden: %v", err)

			return
		}

		env.removeGolden(t, g)
	}

	// NOT THE STORE'S .captures AND .discards: registries every deployment using the pool shares,
	// which the store keeps for itself.
}

// purgeSuspended removes a suspension's root by its name, from the pool's trash or the pool:
// put back from the trash where it is there, its snapshots purged, then removed.
func purgeSuspended(t *testing.T, ctx context.Context, env realWorkspaceHost, name string) {
	t.Helper()

	full := append(realsandbox.CephArgs(env.ceph), "--format", "json", "trash", "ls", "--all", env.ceph.CachePool)

	if out, err := exec.CommandContext(ctx, env.sandbox.OwnRBD(), full...).Output(); err == nil {
		var entries []struct{ ID, Name string }
		if json.Unmarshal(out, &entries) == nil {
			for _, e := range entries {
				// NOT RESTORED, so an image of that name in the pool is not this one: left, and said.
				if e.Name == name && !env.tidy(t, ctx, "trash", "restore", env.ceph.CachePool+"/"+e.ID) {
					return
				}
			}
		}
	}

	image := env.ceph.CachePool + "/" + name
	env.tidy(t, ctx, "snap", "purge", image)
	env.tidy(t, ctx, "rm", image)

	// PROVED GONE, from the pool and its trash, or said: a cleanup that only logged its failures
	// would leave the next run's golden held.
	if present, err := rbdHolds(ctx, env, name); err != nil || present {
		t.Errorf("suspension root %s is still in %s, or that could not be read: %v", name, env.ceph.CachePool, err)
	}
}

// rbdHolds says whether the cache pool, or its trash, holds an image named name.
func rbdHolds(ctx context.Context, env realWorkspaceHost, name string) (bool, error) {
	base := realsandbox.CephArgs(env.ceph)

	out, err := exec.CommandContext(ctx, env.sandbox.OwnRBD(), append(slices.Clone(base), "--format", "json", "ls",
		env.ceph.CachePool)...).Output()
	if err != nil {
		return false, err
	}

	// A LISTING, NEVER NULL: an empty pool answers [], and anything else is no proof.
	var images []string
	if err := json.Unmarshal(out, &images); err != nil {
		return false, err
	}

	if images == nil {
		return false, errors.New("rbd ls answered no listing")
	}

	if slices.Contains(images, name) {
		return true, nil
	}

	out, err = exec.CommandContext(ctx, env.sandbox.OwnRBD(), append(slices.Clone(base), "--format", "json", "trash", "ls",
		"--all", env.ceph.CachePool)...).Output()
	if err != nil {
		return false, err
	}

	var trashed []struct{ ID, Name string }
	if err := json.Unmarshal(out, &trashed); err != nil {
		return false, err
	}

	if trashed == nil || slices.ContainsFunc(trashed, func(e struct{ ID, Name string }) bool {
		return e.ID == "" || e.Name == ""
	}) {
		return false, errors.New("rbd trash ls answered no listing, or an entry with no id or name")
	}

	return slices.ContainsFunc(trashed, func(e struct{ ID, Name string }) bool { return e.Name == name }), nil
}
