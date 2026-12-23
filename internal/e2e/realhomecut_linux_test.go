package e2e

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// The live check of a workspace cut off from its owner's home (#1158): a real Firecracker guest,
// the real coding agent signed out, and a program that writes its owner's home as an agent does.
// What it proves is the files and the message; a signed-in agent's session through a cut it does
// not.

//go:embed testdata/homecut.py
var homeCutProgram string

// homeCutTable is the table that cuts a guest off, in the sandbox's own network namespace.
const homeCutTable = "billet_home_cut"

// homeCutKept is how long before a cut a line written and never fsynced must be to be kept: the
// guest flushes its home every five seconds, and a flush of this little ends within one.
const homeCutKept = 15 * time.Second

// makeHomeCut makes the table a cut is an element of, empty, for the homes' networks. IN THE
// SANDBOX'S NAMESPACE, where this test runs, never the host's; and A CUT ENDS BY ITSELF, its
// element timed out by the kernel, whatever became of this process.
func makeHomeCut(t *testing.T, networks []string) {
	t.Helper()

	if len(networks) == 0 {
		t.Fatal("BILLET_TEST_CEPHFS_NETWORK names no network to cut a guest off")
	}

	to := strings.Join(networks, ", ")
	script := fmt.Sprintf(`table inet %s {
	set cut { type ifname; flags timeout; }
	chain forward {
		type filter hook forward priority raw; policy accept;
		iifname @cut ip daddr { %s } counter drop
		oifname @cut ip saddr { %s } counter drop
	}
}
`, homeCutTable, to, to)

	cmd := exec.CommandContext(t.Context(), "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make the cut's table: %v: %s", err, out)
	}
}

// cutHome drops every packet between the guest behind link and its home's cluster for lasts.
func cutHome(t *testing.T, link string, lasts time.Duration) {
	t.Helper()

	element := fmt.Sprintf("{ %q timeout %ds }", link, int(lasts.Seconds()))
	if out, err := exec.CommandContext(t.Context(), "nft", "add", "element", "inet", homeCutTable, "cut",
		element).CombinedOutput(); err != nil {
		t.Fatalf("cut %s off: %v: %s", link, err, out)
	}
}

var droppedPackets = regexp.MustCompile(`counter packets (\d+)`)

// homeCutDropped is how many packets the cut has dropped.
func homeCutDropped(t *testing.T) int {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "nft", "list", "chain", "inet", homeCutTable, "forward").Output()
	if err != nil {
		t.Fatalf("read the cut's counters: %v", err)
	}

	total := 0

	for _, m := range droppedPackets.FindAllStringSubmatch(string(out), -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}

		total += n
	}

	return total
}

// workspaceLinks is the host's end of every workspace's link in the sandbox.
func workspaceLinks(t *testing.T) []string {
	t.Helper()

	links, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}

	var names []string

	for i := range links {
		if strings.HasPrefix(links[i].Name, config.WorkspaceLinkPrefix) {
			names = append(names, links[i].Name)
		}
	}

	return names
}

// cutGuest is one workspace of the run: its guest's terminal and the link its packets cross.
type cutGuest struct {
	ws   workspace.Workspace
	sh   *homeShell
	link string
}

// cutGuestOf creates a workspace whose guest runs the real agent, and finds its link: the one
// that was not there before it.
func cutGuestOf(t *testing.T, ts *taskStack, env cli.Env, name string, golden workspace.Golden) cutGuest {
	t.Helper()

	before := workspaceLinks(t)
	ws, sh := ts.workspace(t, env, name, golden)

	made := slices.DeleteFunc(workspaceLinks(t), func(l string) bool { return slices.Contains(before, l) })
	if len(made) != 1 {
		t.Fatalf("workspace %s made the links %v, want one", name, made)
	}

	if out, status := sh.run(t, "stat -f -c %T /var/lib/billet/home"); status != "0" || out != "ceph" {
		t.Fatalf("%s's guest has no CephFS home (%s): %s", name, status, out)
	}

	for chunk := range slices.Chunk([]byte(base64.StdEncoding.EncodeToString([]byte(homeCutProgram))), 900) {
		if out, status := sh.run(t, "printf %s '"+string(chunk)+"' >>/tmp/homecut.b64"); status != "0" {
			t.Fatalf("hand %s's guest the writer (%s): %s", name, status, out)
		}
	}

	if out, status := sh.run(t, "base64 -d /tmp/homecut.b64 >/tmp/homecut.py"); status != "0" {
		t.Fatalf("hand %s's guest the writer (%s): %s", name, status, out)
	}

	return cutGuest{ws: ws, sh: sh, link: made[0]}
}

// background runs a command of the writer's in the guest, past the shell that asked for it.
func (g cutGuest) background(t *testing.T, args string) {
	t.Helper()

	if out, status := g.sh.run(t, "setsid nohup python3 /tmp/homecut.py "+args+
		" </dev/null >/dev/null 2>/tmp/homecut.log &"); status != "0" {
		t.Fatalf("start %q in %s's guest (%s): %s", args, g.ws.Name, status, out)
	}
}

// agentProcess is the pid of the coding agent itself in the guest, empty where none runs.
func (g cutGuest) agentProcess(t *testing.T) string {
	t.Helper()

	out, _ := g.sh.run(t, "pane=$(sudo -u runner tmux -S /run/billet/agent/tmux.sock list-panes -t =billet-agent "+
		"-F '#{pane_pid}') && pid=$(pgrep -o -P \"$pane\") && "+
		"[ \"$(sudo readlink /proc/$pid/exe)\" = /usr/local/bin/claude ] && echo pid=$pid")

	for line := range strings.Lines(out) {
		if pid, ok := strings.CutPrefix(strings.TrimSpace(line), "pid="); ok {
			return pid
		}
	}

	return ""
}

// guestNow is the guest's own clock, in seconds, which its writer dates its lines by.
func (g cutGuest) guestNow(t *testing.T) string {
	t.Helper()

	out, status := g.sh.run(t, "date +%s.%N")
	if _, err := strconv.ParseFloat(out, 64); status != "0" || err != nil {
		t.Fatalf("read %s's clock (%s): %q", g.ws.Name, status, out)
	}

	return out
}

// homeSaid is what `billet ws show` says of the workspace's home's storage, empty for nothing.
func homeSaid(t *testing.T, env cli.Env, id string) (apiwire.HomeStorageStatus, api.WorkspaceResponse) {
	t.Helper()

	var shown api.WorkspaceResponse

	out, err := wsRun(t, env, "show", id, "--json")
	if jerr := json.Unmarshal([]byte(out), &shown); err != nil || jerr != nil {
		t.Fatalf("ws show %s: %v %v\n%s", id, err, jerr, out)
	}

	if shown.HomeStorage == nil || shown.HomeStorage.Read != apiwire.HomeStorageRead {
		return "", shown
	}

	return shown.HomeStorage.State, shown
}

// waitHomeSaid waits until the workspace's home is said to be in one of want, logging each change
// with how long after since it came, and answers the state, or empty past within. Each of quiet
// must say nothing of its own home meanwhile.
func waitHomeSaid(t *testing.T, env cli.Env, id string, since time.Time, within time.Duration,
	want []apiwire.HomeStorageStatus, quiet ...string,
) apiwire.HomeStorageStatus {
	t.Helper()

	last := apiwire.HomeStorageStatus("unread")

	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		said, shown := homeSaid(t, env, id)
		if said != last {
			last = said
			t.Logf("MEASURED: +%s the home is said %q (%+v), the agent %+v", time.Since(since).Round(time.Second), said,
				shown.HomeStorage, shown.Agent)
		}

		for _, other := range quiet {
			if s, _ := homeSaid(t, env, other); s == apiwire.HomeStorageNotAnswering || s == apiwire.HomeStorageReconnected {
				t.Errorf("the workspace that was not cut off says its home is %q", s)
			}
		}

		if slices.Contains(want, said) {
			return said
		}
	}

	return ""
}

// homeCutLines is what the writer's record says of one way of writing.
type homeCutLines struct {
	Saved     int      `json:"saved"`
	Missing   int      `json:"missing"`
	Earliest  *float64 `json:"earliest_missing"`
	Latest    *float64 `json:"latest_missing"`
	Failed    int      `json:"failed"`
	Longest   float64  `json:"longest"`
	After     int      `json:"saved_after"`
	Duplicate int      `json:"duplicate"`
}

// judgeLines reads, in reader's guest, what the home holds of what writer's was told was saved,
// and fails for a line lost though written homeCutKept before the cut, or an fsynced one saved
// before it, and for a way of writing that never saved again.
func judgeLines(t *testing.T, writer, reader cutGuest, cutAt string, lasts time.Duration) {
	t.Helper()

	// THE WRITER'S RECORD CROSSES THROUGH THE HOME, written whole and synced after the writer ended.
	if out, status := writer.sh.run(t, "python3 /tmp/homecut.py stop && cp /tmp/homecut.*.record "+
		"/var/lib/billet/home/claude/cut-"+writer.ws.Name+"/ && sync -f /var/lib/billet/home/claude"); status != "0" {
		t.Fatalf("end %s's writer (%s): %s", writer.ws.Name, status, out)
	}

	// THE CLUSTER'S COPY, never what the reader's own kernel still holds.
	if out, status := reader.sh.run(t, "echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null"); status != "0" {
		t.Fatalf("drop %s's caches (%s): %s", reader.ws.Name, status, out)
	}

	out, status := reader.sh.run(t, "python3 /tmp/homecut.py judge "+writer.ws.Name+" "+cutAt+" "+
		strconv.Itoa(int(lasts.Seconds())))

	var lines map[string]homeCutLines
	if err := json.Unmarshal([]byte(out), &lines); status != "0" || err != nil || len(lines) != 3 {
		t.Fatalf("judge %s's lines (%s): %v: %s", writer.ws.Name, status, err, out)
	}

	t.Logf("MEASURED: %s's lines, times in seconds from the cut: %s", writer.ws.Name, out)

	for how, l := range lines {
		kept := -homeCutKept.Seconds()
		if how == "synced" {
			kept = 0
		}

		if l.Earliest != nil && *l.Earliest < kept {
			t.Errorf("%s lost a line (%s) saved %.1f s before the cut", writer.ws.Name, how, -*l.Earliest)
		}

		if l.After == 0 {
			t.Errorf("%s never saved a line again (%s) once its home was back", writer.ws.Name, how)
		}
	}
}

// restartClears restarts the workspace's agent as its owner is told to, and holds the message to
// be gone and an agent to be running after it.
func restartClears(t *testing.T, env cli.Env, g cutGuest) {
	t.Helper()

	before := attemptIn(t, g.sh)

	out, err := wsRun(t, env, "agent", "start", g.ws.ID, "--restart")
	if err != nil {
		t.Fatalf("restart %s's agent: %v\n%s", g.ws.Name, err, out)
	}

	waitUntilWithin(t, 2*time.Minute, "a new attempt of "+g.ws.Name+"'s agent, its process running", func() bool {
		now := attemptIn(t, g.sh)

		return now != "" && now != before && g.agentProcess(t) != ""
	})

	if waitHomeSaid(t, env, g.ws.ID, time.Now(), time.Minute,
		[]apiwire.HomeStorageStatus{apiwire.HomeStorageAnswering}) == "" {
		t.Errorf("%s's home is not said to answer once its agent was restarted", g.ws.Name)
	}
}

// goThroughACut writes in g's home, cuts g off for lasts, and holds what its owner is told: not
// answering during the cut, reconnected after it, and nothing of a workspace that was not cut
// off. It answers the guest's clock at the cut. The agent is only watched: billet starts none
// again for a cut, and one that ends by itself is said with how.
func goThroughACut(t *testing.T, env cli.Env, g cutGuest, lasts time.Duration, during func(), quiet ...string) string {
	t.Helper()

	g.background(t, "write "+g.ws.Name)
	time.Sleep(40 * time.Second)

	if said, _ := homeSaid(t, env, g.ws.ID); said != apiwire.HomeStorageAnswering {
		t.Fatalf("before the cut %s's home is said %q, want answering", g.ws.Name, said)
	}

	agent, attempt, dropped := g.agentProcess(t), attemptIn(t, g.sh), homeCutDropped(t)
	if agent == "" {
		t.Fatalf("%s's guest runs no Claude Code, so nothing is said of an agent through a cut", g.ws.Name)
	}

	at, began := g.guestNow(t), time.Now()
	cutHome(t, g.link, lasts)
	t.Logf("%s's link %s cut off for %s", g.ws.Name, g.link, lasts)
	during()

	if waitHomeSaid(t, env, g.ws.ID, began, lasts-time.Since(began),
		[]apiwire.HomeStorageStatus{apiwire.HomeStorageNotAnswering}, quiet...) == "" {
		t.Errorf("%s was cut off %s and its home was never said not to answer", g.ws.Name, lasts)
	}

	if now := homeCutDropped(t); now == dropped {
		t.Fatalf("the cut dropped nothing of %s's", g.ws.Name)
	}

	if left := lasts - time.Since(began); left > 0 {
		time.Sleep(left)
	}

	if waitHomeSaid(t, env, g.ws.ID, began, 5*time.Minute,
		[]apiwire.HomeStorageStatus{apiwire.HomeStorageReconnected}, quiet...) == "" {
		t.Errorf("%s's home was never said to have reconnected after a cut of %s", g.ws.Name, lasts)
	}

	// LONG ENOUGH AFTER for each way of writing to save again.
	time.Sleep(30 * time.Second)

	_, shown := homeSaid(t, env, g.ws.ID)
	t.Logf("MEASURED: after the cut %s's agent is process %q (was %q), attempt %q (was %q), said %+v", g.ws.Name,
		g.agentProcess(t), agent, attemptIn(t, g.sh), attempt, shown.Agent)

	kernel, _ := g.sh.run(t, "sudo dmesg | grep -iE 'ceph' | tail -12")
	t.Logf("%s's kernel said:\n%s", g.ws.Name, kernel)

	return at
}

// A WORKSPACE CUT OFF FROM ITS HOME TELLS ITS OWNER, KEEPS WHAT WAS FLUSHED, AND GOES ON (#1158):
// a 90 second cut while the owner's other workspace wants what the lost one held, and a 6 minute
// one alone. Each time the owner is told the home isn't answering and then that it reconnected,
// every line saved 15 seconds before the cut is there, the writer saves again, and restarting the
// agent as the message says clears it. The image must carry this billet and Claude Code.
func TestRealFirecrackerAHomeCutIsSaidAndSurvived(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	homes := requireRealHomes(t)

	// THE AGENT'S VENDOR, without which the agent exits as it starts. Nobody signs it in.
	ts := newTaskStack(t, env, homes, []string{env.image}, "api.anthropic.com", "claude.ai", "claude.com",
		"platform.claude.com")
	stop := ts.run(t)
	defer stop()

	makeHomeCut(t, homes.network)

	golden := ts.golden(t, env.image)
	_, _, signed := ts.signedInCLI(t)

	const short, long = 90 * time.Second, 6 * time.Minute

	a := cutGuestOf(t, ts, signed, "cut-a", golden)
	b := cutGuestOf(t, ts, signed, "cut-b", golden)

	at := goThroughACut(t, signed, a, short, func() { b.background(t, "want "+a.ws.Name) }, b.ws.ID)

	waited, _ := b.sh.run(t, "cat /tmp/homecut.wanted")
	t.Logf("MEASURED: the owner's other workspace waited for what the lost one held: %s", waited)

	if waited == "" {
		t.Error("the owner's other workspace never read what the lost one held")
	}

	judgeLines(t, a, b, at, short)
	restartClears(t, signed, a)

	for _, g := range []cutGuest{a, b} {
		if err := ts.scheduler.Workspaces().Request(t.Context(), g.ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
			t.Fatalf("request %s's destroy: %v", g.ws.Name, err)
		}

		waitUntilWithin(t, 4*time.Minute, "workspace "+g.ws.Name+" to be destroyed", func() bool {
			return workspaceIn(t, ts.stack, g.ws.ID).State == workspace.StateDestroyed
		})
	}

	// ANOTHER WORKSPACE, whose flusher waits on no flush the first cut caught, alone in the home.
	c := cutGuestOf(t, ts, signed, "cut-c", golden)
	at = goThroughACut(t, signed, c, long, func() {})
	judgeLines(t, c, c, at, long)
	restartClears(t, signed, c)
}
