package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// The live check of an owner's task for their workspace's agent (#1623 C1), on a real
// Firecracker host with a real homes cluster, given through `billet ws agent task` signed in
// to the edge as the workspace's owner, so it crosses the API, the plane, the relay's mux, the
// node, vsock and the guest's checkout service and agent supervisor as a person's would. No
// Claude Code sign-in: what it proves is the guest's taking and carrying of the task, never the
// agent's answer to it.

// taskStack is a real workspace stack whose edge signs octocat in, and what its cleanup
// tears down.
type taskStack struct {
	*ownerStack
	env         realWorkspaceHost
	homes       realHomes
	current     provider.Provider
	provisioner *ceph.Homes
	computes    []string
	volumes     []string
	owners      map[string]agentauth.Owner
	goldens     []workspace.Golden
}

// newTaskStack is the stack over env and homes, golden images naming every image the run
// builds a golden of.
func newTaskStack(t *testing.T, env realWorkspaceHost, homes realHomes, images []string) *taskStack {
	t.Helper()

	ts := &taskStack{env: env, homes: homes, owners: map[string]agentauth.Owner{}}

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		ts.current = env.build(t, deployment)

		return ts.current
	}

	nodeHomes := func(t *testing.T, deployment string) map[string]node.HomeAttacher {
		t.Helper()

		attachers, err := app.NodeHomes(&config.Config{Node: &config.NodeConfig{Ceph: &config.CephConfig{
			User: "billet", Homes: &config.CephHomesConfig{PublicNetwork: homes.network}}}})
		if err != nil {
			t.Fatalf("app.NodeHomes: %v", err)
		}

		if ts.provisioner, err = ceph.NewHomes(homes.cfg, deployment); err != nil {
			t.Fatalf("ceph.NewHomes: %v", err)
		}

		return attachers
	}

	ts.ownerStack = newOwnerStackOn(t, []stackOpt{overTheWire, withBackend(config.ProviderFirecracker, build),
		withNodeHomes(nodeHomes)}, func() *config.WorkspacesConfig {
		return &config.WorkspacesConfig{GoldenImages: images, MaxVCPU: 2, MaxMemory: config.GiB,
			Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}},
			Homes:   &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &homes.cfg}}
	})

	t.Cleanup(ts.tearDown(t))

	return ts
}

// tearDown is the run's cleanup: every VMM destroyed and its home key revoked once proved gone,
// every checkout once its VMM is, the owner's home once every VMM of theirs is, and the goldens.
func (ts *taskStack) tearDown(t *testing.T) func() {
	t.Helper()

	return func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		settled := map[string]bool{}

		for _, c := range ts.computes {
			if ts.current != nil {
				if _, err := ts.current.Destroy(ctx, provider.InstanceName(c)); err != nil {
					t.Logf("cleanup: destroy %s: %v", c, err)
				}

				_, found, err := ts.current.Find(ctx, provider.InstanceName(c))
				if o, ok := ts.owners[c]; ok && ts.provisioner != nil && err == nil && !found {
					if err := ts.provisioner.Revoke(ctx, o, c); err != nil {
						t.Logf("cleanup: revoke %s's key: %v", c, err)
					} else {
						settled[c] = true
					}
				}
			}

			ts.env.purgeTrashed(t, ctx, provider.InstanceName(c))
		}

		for i, v := range ts.volumes {
			if !settled[ts.computes[i]] {
				t.Errorf("cleanup: the checkout %s is left: its compute %s is not proved gone", v, ts.computes[i])

				continue
			}

			ts.env.tidy(t, ctx, "rm", ts.env.ceph.CachePool+"/"+v)
			ts.env.purgeTrashed(t, ctx, v)
		}

		homesLeft := map[agentauth.Owner]bool{}
		for c, o := range ts.owners {
			homesLeft[o] = homesLeft[o] || !settled[c]
		}

		for o, unsettled := range homesLeft {
			if ts.provisioner == nil {
				break
			}

			if unsettled {
				t.Errorf("cleanup: the home %s is left: a VMM of its owner is not proved gone", ts.provisioner.Name(o))

				continue
			}

			out, err := exec.CommandContext(ctx, "ceph", "--conf", ts.homes.cfg.ConfPath, "--keyring",
				ts.homes.adminKeyring, "fs", "subvolume", "rm", ts.homes.cfg.FS, ts.provisioner.Name(o),
				"--group_name", ts.homes.cfg.Group, "--force").CombinedOutput()
			if err != nil {
				t.Errorf("cleanup: remove the home: %v: %s", err, bytes.TrimSpace(out))
			}
		}

		for i := range ts.goldens {
			ts.env.removeGolden(t, ts.goldens[i])
		}
	}
}

// golden builds and publishes a golden of image, and waits for the node's fingerprint of it.
func (ts *taskStack) golden(t *testing.T, image string) workspace.Golden {
	t.Helper()

	g, err := ts.scheduler.Workspaces().BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: "acme/test", Image: image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{})
	if err != nil {
		t.Fatalf("BuildGolden %s: %v", image, err)
	}

	ts.goldens = append(ts.goldens, g)

	waitUntilWithin(t, 8*time.Minute, "golden "+g.ID+" of "+image+" to be published", func() bool {
		got, err := ts.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		g = got

		return got.State == workspace.GoldenPublished
	})

	waitUntilWithin(t, time.Minute, "the node's fingerprint of "+image, func() bool {
		known, err := ts.alloc.NodeFingerprints(t.Context(), g.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[ts.node] == g.Evidence.Fingerprint
	})

	return g
}

// workspace creates octocat's workspace name of golden through `billet ws new`, waits for it to
// run and its agent's unit to be active, and answers it and a terminal in its guest.
func (ts *taskStack) workspace(t *testing.T, env cli.Env, name string, golden workspace.Golden) (workspace.Workspace,
	*homeShell,
) {
	t.Helper()

	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", name, "--golden", golden.ID,
		"--json")
	if err != nil {
		t.Fatalf("ws new %s: %v\n%s", name, err, printed)
	}

	var created api.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &created); err != nil || created.ID == "" {
		t.Fatalf("ws new %s printed %s", name, printed)
	}

	ws := workspaceIn(t, ts.stack, created.ID)
	ts.computes, ts.volumes = append(ts.computes, ws.CurrentCompute), append(ts.volumes, ws.Volume)
	ts.owners[ws.CurrentCompute] = agentauth.Owner{Org: ws.OrganisationID, User: ws.OwnerID}

	waitUntilWithin(t, 6*time.Minute, "workspace "+name+" to run", func() bool {
		return workspaceIn(t, ts.stack, ws.ID).State == workspace.StateRunning
	})

	sh := openHomeShell(t, ts.provider, provider.InstanceName(workspaceIn(t, ts.stack, ws.ID).CurrentCompute))

	waitUntilWithin(t, 2*time.Minute, "workspace "+name+"'s agent to run", func() bool {
		out, _ := sh.run(t, "systemctl is-active billet-guest-coding-agent.service")

		return out == "active"
	})

	return workspaceIn(t, ts.stack, ws.ID), sh
}

// taskAnswer is what `billet ws agent task --json` prints: the task's start and its outcome.
type taskAnswer struct {
	api.GiveTaskResponse
	Outcome string          `json:"outcome"`
	Agent   *api.AgentState `json:"agent,omitempty"`
}

// giveTask gives id's agent prompt through `billet ws agent task --json`, the prompt in a file,
// and answers what it printed and its error, never failing on either.
func giveTask(t *testing.T, env cli.Env, id, prompt, mode string, interrupt bool) (taskAnswer, string, error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(path, []byte(prompt), 0o600); err != nil {
		t.Fatal(err)
	}

	args := []string{"agent", "task", id, "--prompt-file", path, "--permission-mode", mode, "--timeout", "90s",
		"--json"}
	if interrupt {
		args = append(args, "--interrupt")
	}

	printed, err := wsRun(t, env, args...)

	// WHAT IT PRINTED IS JSON ONLY ONCE ITS GUEST ACCEPTED THE TASK: a refusal prints nothing, and
	// is answered as an empty answer beside its error.
	var answer taskAnswer
	if jerr := json.Unmarshal([]byte(printed), &answer); jerr != nil {
		return taskAnswer{}, printed, err
	}

	return answer, printed, err
}

// acceptedTask gives the task as giveTask does until its guest accepts it, at most six times ten
// seconds apart: an agent being started, or started again after a crash, refuses a task until
// its start is over. Each refusal is logged.
func acceptedTask(t *testing.T, env cli.Env, id, prompt, mode string, interrupt bool) (taskAnswer, string, error) {
	t.Helper()

	var (
		answer  taskAnswer
		printed string
		err     error
	)

	for try := range 6 {
		answer, printed, err = giveTask(t, env, id, prompt, mode, interrupt)
		if answer.Request != "" {
			return answer, printed, err
		}

		t.Logf("MEASURED: task try %d refused: %v", try+1, err)
		time.Sleep(10 * time.Second)
	}

	return answer, printed, err
}

// sha256Hex is the hex SHA-256 of s.
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])
}

// taskFileIn is the SHA-256 and the owner and mode of the guest's task file, as root reads it.
func taskFileIn(t *testing.T, sh *homeShell) (string, string) {
	t.Helper()

	out, status := sh.run(t, "sudo sha256sum /run/billet/agent-task | cut -c1-64 && sudo stat -c '%U %a' "+
		"/run/billet/agent-task")
	if status != "0" {
		t.Fatalf("the guest holds no task file (%s): %s", status, out)
	}

	sum, meta, _ := strings.Cut(out, "\n")

	return strings.TrimSpace(sum), strings.TrimSpace(meta)
}

// attemptIn is the agent's attempt the guest records now, empty where none is.
func attemptIn(t *testing.T, sh *homeShell) string {
	t.Helper()

	out, _ := sh.run(t, "sudo cat /run/billet/agent-attempt 2>/dev/null")

	return strings.TrimSpace(out)
}

// markerFile is where the guest holds the task's marker, so no command that searches for it
// carries it in its own command line.
const markerFile = "/tmp/billet-task-marker"

// holdMarker writes marker to markerFile in the guest.
func holdMarker(t *testing.T, sh *homeShell, marker string) {
	t.Helper()

	if out, status := sh.run(t, "printf %s '"+marker+"' >"+markerFile); status != "0" {
		t.Fatalf("hold the marker in the guest (%s): %s", status, out)
	}
}

// carriers is the pids of the guest's processes whose command line holds the marker markerFile
// holds: the agent started on the task holds it as its last argument. The search's own processes
// name only the file.
func carriers(t *testing.T, sh *homeShell) []string {
	t.Helper()

	out, _ := sh.run(t, "sudo grep -l -F -f "+markerFile+" /proc/[0-9]*/cmdline 2>/dev/null | cut -d/ -f3")

	return strings.Fields(out)
}

// AN OWNER'S TASK REACHES ITS AGENT'S START, AND A CRASH RESTART IS NOT TOLD IT AGAIN (#1623): given
// through `billet ws agent task` as the workspace's owner, a task in acceptEdits is accepted by the
// guest, which leaves its exact words root's in the task file and starts its agent on a new attempt
// with them; the plane's show names that start. The agent killed, its next attempt carries none of
// the task. The largest prompt the API takes, of '<' throughout, crosses the real relay and vsock
// whole. What the agent does with the task is not proved here: nobody signs it in.
func TestRealFirecrackerAnOwnersTaskReachesItsAgent(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	homes := requireRealHomes(t)

	ts := newTaskStack(t, env, homes, []string{env.image})
	stop := ts.run(t)
	defer stop()

	golden := ts.golden(t, env.image)

	_, _, signed := ts.signedInCLI(t)

	ws, sh := ts.workspace(t, signed, "task-a", golden)

	// THE TASK, a nonce in its words so the guest's processes can be searched for it.
	marker := "billet-task-" + strings.ToLower(rand.Text()[:12])
	prompt := "Reply with the word " + marker + " and nothing else."
	before := attemptIn(t, sh)

	holdMarker(t, sh, marker)

	if pids := carriers(t, sh); len(pids) != 0 {
		t.Fatalf("before the task, processes %v already carry its marker: the search finds itself", pids)
	}

	answer, printed, err := acceptedTask(t, signed, ws.ID, prompt, "acceptEdits", false)
	t.Logf("MEASURED: ws agent task answered %v:\n%s", err, printed)

	if answer.Workspace != ws.ID || answer.Request == "" || answer.PermissionMode != "acceptEdits" {
		t.Fatalf("the task was not accepted by the guest: %v\n%s", err, printed)
	}

	// ITS EXACT WORDS, WHICH ROOT ALONE MAY WRITE: the agent's exec reads them as the workspace's
	// account (0644, measured 2026-12-07).
	if sum, meta := taskFileIn(t, sh); sum != sha256Hex(prompt) || meta != "root 644" {
		t.Errorf("the guest's task file holds %s (%s), want %s (root 644)", sum, meta, sha256Hex(prompt))
	}

	// A NEW ATTEMPT, STARTED ON IT.
	waitUntilWithin(t, time.Minute, "a new attempt of the agent's", func() bool {
		now := attemptIn(t, sh)

		return now != "" && now != before
	})

	seen := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !seen; {
		seen = len(carriers(t, sh)) != 0
		if !seen {
			time.Sleep(time.Second)
		}
	}

	t.Logf("MEASURED: a guest process carried the task's words: %t; the start's outcome %q", seen, answer.Outcome)

	if !seen && answer.Outcome == "" {
		t.Errorf("no process in the guest was started on the task, and no outcome was said")
	}

	// THE PLANE NAMES THAT START.
	var shown api.WorkspaceResponse

	out, err := wsRun(t, signed, "show", ws.ID, "--json")
	if jerr := json.Unmarshal([]byte(out), &shown); err != nil || jerr != nil || shown.Agent == nil {
		t.Fatalf("ws show: %v %v\n%s", err, jerr, out)
	}

	t.Logf("MEASURED: the agent as its guest reports it after the task: %+v", *shown.Agent)

	if shown.Agent.StartRequest != answer.Request {
		t.Errorf("the guest's agent state names start %q, want the task's %q", shown.Agent.StartRequest, answer.Request)
	}

	// A CRASH RESTART IS NOT TOLD THE TASK AGAIN: the agent's processes killed, its next attempt
	// carries none of the task's words.
	tasked := attemptIn(t, sh)

	for _, pid := range carriers(t, sh) {
		if out, status := sh.run(t, "sudo kill -KILL "+pid); status != "0" {
			t.Logf("kill %s (%s): %s", pid, status, out)
		}
	}

	restarted := ""
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		if now := attemptIn(t, sh); now != "" && now != tasked {
			restarted = now

			break
		}
	}

	t.Logf("MEASURED: after the kill the agent's attempt is %q (was %q)", restarted, tasked)

	if restarted != "" {
		for range 5 {
			if pids := carriers(t, sh); len(pids) != 0 {
				t.Errorf("the agent's restart after a crash carries the task's words (processes %v)", pids)

				break
			}

			time.Sleep(2 * time.Second)
		}
	}

	// THE LARGEST PROMPTS THE API TAKES cross the relay and vsock whole: the largest as JSON writes it,
	// '<' throughout (each six bytes escaped, schedule.MaxPromptEncoded), and the largest in bytes.
	for _, large := range []string{largestEscaped, strings.Repeat("a", 8<<10)} {
		answer, printed, err = acceptedTask(t, signed, ws.ID, large, "auto", true)
		t.Logf("MEASURED: a task of %d bytes answered %v (outcome %q)", len(large), err, answer.Outcome)

		if answer.Workspace != ws.ID || answer.Request == "" {
			t.Fatalf("a task of %d bytes was not accepted by the guest: %v\n%s", len(large), err, printed)
		}

		if sum, _ := taskFileIn(t, sh); sum != sha256Hex(large) {
			t.Errorf("the guest's task file holds %s after a task of %d bytes, want %s", sum, len(large),
				sha256Hex(large))
		}
	}
}

// largestEscaped is the largest prompt the API takes as JSON writes it: '<', which JSON writes as
// six bytes, as many times as fit with its quotes in schedule.MaxPromptEncoded.
var largestEscaped = strings.Repeat("<", (schedule.MaxPromptEncoded-2)/6)

// AN OLDER GUEST SAYS TO REBUILD ITS GOLDEN, A LARGE TASK UNREAD (#1623): a workspace from a golden
// of an image whose guest predates the task is given the largest prompt the API takes, and is
// refused in billet's words, asking for a newer golden, never as could-not-tell. Its image is
// BILLET_TEST_OLDER_GOLDEN_IMAGE.
func TestRealFirecrackerAnOlderGuestRefusesATask(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	older := os.Getenv("BILLET_TEST_OLDER_GOLDEN_IMAGE")
	if older == "" {
		t.Skip("set BILLET_TEST_OLDER_GOLDEN_IMAGE: an image whose guest predates an owner's task")
	}

	homes := requireRealHomes(t)

	ts := newTaskStack(t, env, homes, []string{env.image, older})
	stop := ts.run(t)
	defer stop()

	golden := ts.golden(t, older)

	_, _, signed := ts.signedInCLI(t)

	ws, _ := ts.workspace(t, signed, "task-old", golden)

	_, printed, err := giveTask(t, signed, ws.ID, largestEscaped, "auto", false)
	t.Logf("MEASURED: an older guest answered the 8 KiB task %v:\n%s", err, printed)

	if err == nil || !strings.Contains(err.Error(), "its golden is rebuilt with a newer image") {
		t.Errorf("an older guest's refusal: %v, want it to ask for a newer golden", err)
	}
}
