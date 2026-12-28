package e2e

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacenet"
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

// homeCutGap is the most the guest's clock may be read before its cut.
const homeCutGap = 3 * time.Second

// makeHomeCut makes the table a cut is an element of, empty, for the homes' networks. IN THE
// SANDBOX'S NAMESPACE, where this test runs, never the host's; and A CUT ENDS BY ITSELF, its
// element timed out by the kernel, whatever became of this process.
func makeHomeCut(t *testing.T, networks []string) {
	t.Helper()

	if len(networks) == 0 {
		t.Fatal("BILLET_TEST_CEPHFS_NETWORK names no network to cut a guest off")
	}

	// THIS NAMESPACE IS NOT THE HOST'S, and the host's holds no such table.
	host, err := exec.CommandContext(t.Context(), "nsenter", "--net=/proc/1/ns/net", "nft", "list", "tables").Output()
	if err != nil || strings.Contains(string(host), homeCutTable) {
		t.Fatalf("the host's own tables hold %s, or could not be read (%v)", homeCutTable, err)
	}

	here, err := os.Readlink("/proc/self/ns/net")
	if hosts, herr := os.Readlink("/proc/1/ns/net"); err != nil || herr != nil || here == hosts {
		t.Fatalf("the test runs in the host's network namespace, or could not tell (%v, %v)", err, herr)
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

// liftCuts ends every cut now, rather than at its timeout, so a cleanup runs with none in place.
func liftCuts(t *testing.T) {
	t.Helper()

	// NOT THE TEST'S CONTEXT, which may be over by a cleanup.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
	defer cancel()

	if out, err := exec.CommandContext(ctx, "nft", "flush", "set", "inet", homeCutTable, "cut").CombinedOutput(); err != nil {
		t.Errorf("lift the cut, which ends by itself: %v: %s", err, out)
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

// linkOf is the host's end of ws's link in the sandbox, by the owner its alias names.
func linkOf(t *testing.T, ws workspace.Workspace) string {
	t.Helper()

	links, err := filepath.Glob("/sys/class/net/" + config.WorkspaceLinkPrefix + "*")
	if err != nil {
		t.Fatal(err)
	}

	want := workspacenet.LinkAlias(provider.InstanceName(ws.CurrentCompute))

	for _, link := range links {
		alias, err := os.ReadFile(filepath.Join(link, "ifalias"))
		if err != nil {
			t.Fatalf("read whose link %s is: %v", link, err)
		}

		if strings.TrimSpace(string(alias)) == want {
			return filepath.Base(link)
		}
	}

	t.Fatalf("no link of workspace %s's among %v", ws.Name, links)

	return ""
}

// cutGuest is one workspace of the run: its guest's terminal and the link its packets cross.
type cutGuest struct {
	ws   workspace.Workspace
	sh   *homeShell
	link string
}

// cutGuestOf creates a workspace whose guest runs the real agent, and hands its guest the writer.
func cutGuestOf(t *testing.T, ts *taskStack, env cli.Env, name string, golden workspace.Golden) cutGuest {
	t.Helper()

	ws, sh := ts.workspace(t, env, name, golden)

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

	return cutGuest{ws: ws, sh: sh, link: linkOf(t, ws)}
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

// attempt is the attempt the agent runs under, read again where it answered nothing.
func (g cutGuest) attempt(t *testing.T) string {
	t.Helper()

	for range 3 {
		if now := attemptIn(t, g.sh); now != "" {
			return now
		}

		time.Sleep(time.Second)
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
// with how long after since it came, and answers what is said, or nil past within. Each of quiet
// must say its own home answers meanwhile, and one unread three times over says nothing.
func waitHomeSaid(t *testing.T, env cli.Env, id string, since time.Time, within time.Duration,
	want []apiwire.HomeStorageStatus, quiet ...string,
) *api.HomeStorageState {
	t.Helper()

	last, unread := apiwire.HomeStorageStatus("unread"), map[string]int{}

	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		said, shown := homeSaid(t, env, id)
		if said != last {
			last = said
			t.Logf("MEASURED: +%s the home is said %q (%+v), the agent %+v", time.Since(since).Round(time.Second), said,
				shown.HomeStorage, shown.Agent)
		}

		for _, other := range quiet {
			if s, wrong := saysOther(t, env, other, apiwire.HomeStorageAnswering, unread); wrong {
				t.Errorf("the workspace that was not cut off says its home is %q", s)
			}
		}

		if slices.Contains(want, said) {
			return shown.HomeStorage
		}
	}

	return nil
}

// saysOther is what the workspace's home is said to be, and whether that is not want: one unread
// is that only the third time running, counted in unread.
func saysOther(t *testing.T, env cli.Env, id string, want apiwire.HomeStorageStatus, unread map[string]int,
) (apiwire.HomeStorageStatus, bool) {
	t.Helper()

	said, _ := homeSaid(t, env, id)
	if said != "" {
		unread[id] = 0

		return said, said != want
	}

	unread[id]++

	return said, unread[id]%3 == 0
}

// homeCutWays are the writer's three ways of writing.
var homeCutWays = []string{"reopened", "held", "synced"}

// homeCutLines is what the writer's record says of one way of writing.
type homeCutLines struct {
	Saved     int      `json:"saved"`
	Before    int      `json:"saved_before"`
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
		strconv.Itoa(int((lasts+homeCutGap).Seconds()))+" "+strconv.Itoa(int(homeCutKept.Seconds())))

	var lines map[string]homeCutLines
	if err := json.Unmarshal([]byte(out), &lines); status != "0" || err != nil || len(lines) != len(homeCutWays) {
		t.Fatalf("judge %s's lines (%s): %v: %s", writer.ws.Name, status, err, out)
	}

	t.Logf("MEASURED: %s's lines, times in seconds from the cut: %s", writer.ws.Name, out)

	for _, how := range homeCutWays {
		l, there := lines[how]
		if !there || l.Before == 0 {
			t.Errorf("%s saved no line (%s) before the cut, so nothing is said of what it kept", writer.ws.Name, how)
		}

		kept := -homeCutKept.Seconds()
		if how == "synced" {
			kept = 0
		}

		if l.Earliest != nil && *l.Earliest < kept {
			t.Errorf("%s lost a line (%s) saved %.3f s before the cut", writer.ws.Name, how, -*l.Earliest)
		}

		if l.After == 0 {
			t.Errorf("%s never saved a line again (%s) once its home was back", writer.ws.Name, how)
		}
	}
}

// toldOwner is what an owner was told of their home once it was back, and the attempt of the agent
// it was told under.
type toldOwner struct {
	api.HomeStorageState

	attempt string
}

// showsWords is whether what `billet ws show` prints for the workspace's owner holds words, asked
// three times, since a guest's answer can go unread once.
func showsWords(t *testing.T, env cli.Env, id, words string) bool {
	t.Helper()

	for range 3 {
		if shown, err := wsRun(t, env, "show", id); err != nil {
			t.Fatalf("ws show %s: %v\n%s", id, err, shown)
		} else if strings.Contains(shown, words) {
			return true
		}

		time.Sleep(3 * time.Second)
	}

	return false
}

// restartClears restarts the workspace's agent as its owner is told to, and holds the message to
// be there until then, and after it to be gone and an agent running.
func restartClears(t *testing.T, env cli.Env, g cutGuest, told toldOwner) {
	t.Helper()

	before := attemptIn(t, g.sh)
	if before == "" {
		t.Fatalf("which attempt %s's agent runs under could not be read before its restart", g.ws.Name)
	}

	if told.State == apiwire.HomeStorageReconnected {
		words := "Your home storage reconnected at " + told.At
		still := showsWords(t, env, g.ws.ID, words)

		// ONE STARTED AGAIN BY ITS OWN UNIT MEANWHILE clears it as an owner's restart does.
		switch now := attemptIn(t, g.sh); {
		case still:
		case now != told.attempt:
			t.Logf("MEASURED: %s's agent was started again by itself (%q, was %q) before its owner restarted it, "+
				"which cleared %q", g.ws.Name, now, told.attempt, words)
		default:
			t.Errorf("%s's owner was told %+v and, before the agent was restarted, ws show does not say %q", g.ws.Name,
				told.HomeStorageState, words)
		}
	}

	out, err := wsRun(t, env, "agent", "start", g.ws.ID, "--restart")
	if err != nil {
		t.Fatalf("restart %s's agent: %v\n%s", g.ws.Name, err, out)
	}

	waitUntilWithin(t, 2*time.Minute, "a new attempt of "+g.ws.Name+"'s agent, its process running", func() bool {
		now := attemptIn(t, g.sh)

		return now != "" && now != before && g.agentProcess(t) != ""
	})

	if waitHomeSaid(t, env, g.ws.ID, time.Now(), time.Minute,
		[]apiwire.HomeStorageStatus{apiwire.HomeStorageAnswering}) == nil {
		t.Errorf("%s's home is not said to answer once its agent was restarted", g.ws.Name)
	}
}

// clientReplaced says whether the guest's kernel says the cluster gave its client up and it came
// back as another: the lines internal/guesthome reads as a reconnection.
func (g cutGuest) clientReplaced(t *testing.T) bool {
	t.Helper()

	out, status := g.sh.run(t, "sudo dmesg >/tmp/homecut.dmesg && "+
		"{ grep -cE 'auto reconnect after blocklisted|reconnect denied' /tmp/homecut.dmesg || [ $? = 1 ]; }")

	lines, err := strconv.Atoi(out)
	if err != nil || status != "0" {
		t.Fatalf("read %s's kernel's log (%s): %s", g.ws.Name, status, out)
	}

	return lines > 0
}

// goThroughACut writes in g's home, cuts g off for lasts, and holds what its owner is told: not
// answering during the cut, after it reconnected where the guest's kernel says its client was
// replaced and answering where it does not, and nothing of a workspace that was not cut off. It
// answers the guest's clock just before the cut and what its owner was told after it. The agent is
// only watched: billet starts none again for a cut, and one that ends by itself is said with how.
func goThroughACut(t *testing.T, env cli.Env, g cutGuest, lasts time.Duration, during func(), quiet ...string) (string,
	toldOwner,
) {
	t.Helper()

	g.background(t, "write "+g.ws.Name)
	time.Sleep(40 * time.Second)

	for _, id := range append([]string{g.ws.ID}, quiet...) {
		if said, _ := homeSaid(t, env, id); said != apiwire.HomeStorageAnswering {
			t.Fatalf("before the cut workspace %s's home is said %q, want answering", id, said)
		}
	}

	if g.clientReplaced(t) {
		t.Fatalf("before the cut %s's kernel already replaced its client", g.ws.Name)
	}

	agent, attempt, dropped := g.agentProcess(t), attemptIn(t, g.sh), homeCutDropped(t)
	if agent == "" {
		t.Fatalf("%s's guest runs no Claude Code, so nothing is said of an agent through a cut", g.ws.Name)
	}

	began := time.Now()
	at := g.guestNow(t)
	cutHome(t, g.link, lasts)

	// A SAVE ANSWERED BETWEEN THE CLOCK'S READ AND THE CUT is judged as one after it.
	if gap := time.Since(began); gap > homeCutGap {
		t.Fatalf("%s was cut off %s after its clock was read, want within %s", g.ws.Name, gap, homeCutGap)
	}

	t.Logf("%s's link %s cut off for %s", g.ws.Name, g.link, lasts)
	during()

	if waitHomeSaid(t, env, g.ws.ID, began, lasts-time.Since(began),
		[]apiwire.HomeStorageStatus{apiwire.HomeStorageNotAnswering}, quiet...) == nil {
		t.Errorf("%s was cut off %s and its home was never said not to answer", g.ws.Name, lasts)
	} else if words := "Your home storage isn't answering."; !showsWords(t, env, g.ws.ID, words) {
		t.Errorf("%s's home is said not to answer, and ws show does not say %q", g.ws.Name, words)
	}

	// AND IT GOES ON SAYING SO until the cut ends: nothing else is said before it, nothing at all included.
	unread := map[string]int{}

	for ; lasts-time.Since(began) > 10*time.Second; time.Sleep(3 * time.Second) {
		if said, wrong := saysOther(t, env, g.ws.ID, apiwire.HomeStorageNotAnswering, unread); wrong &&
			time.Since(began) < lasts {
			t.Errorf("+%s %s's home is said %q while it is still cut off", time.Since(began).Round(time.Second),
				g.ws.Name, said)

			break
		}

		for _, other := range quiet {
			if s, wrong := saysOther(t, env, other, apiwire.HomeStorageAnswering, unread); wrong {
				t.Errorf("the workspace that was not cut off says its home is %q", s)
			}
		}
	}

	if now := homeCutDropped(t); now == dropped {
		t.Fatalf("the cut dropped nothing of %s's", g.ws.Name)
	}

	if left := lasts - time.Since(began); left > 0 {
		time.Sleep(left)
	}

	// THE ATTEMPT AS THE CUT ENDS: one started during it is told of a reconnection as any other.
	ending := g.attempt(t)

	told := waitHomeSaid(t, env, g.ws.ID, began, 5*time.Minute, []apiwire.HomeStorageStatus{
		apiwire.HomeStorageReconnected, apiwire.HomeStorageAnswering}, quiet...)

	// WHAT IS SAID AND THE ATTEMPT IT IS SAID UNDER, of one moment: an agent started again between
	// the two reads clears the message rightly, so both are read again until neither moved.
	under := g.attempt(t)

	for range 5 {
		if told == nil {
			break
		}

		_, shown := homeSaid(t, env, g.ws.ID)
		now := g.attempt(t)

		if shown.HomeStorage != nil && shown.HomeStorage.Read == apiwire.HomeStorageRead {
			if now == under && *shown.HomeStorage == *told {
				break
			}

			told = shown.HomeStorage
		}

		under = now

		time.Sleep(3 * time.Second)
	}

	said, _ := g.sh.run(t, "sudo dmesg | grep -i ceph | tail -20")

	t.Logf("%s's kernel said:\n%s", g.ws.Name, said)

	// NOTHING OF THE HOME IS TOUCHED PAST THIS: a command that waits on it would never return.
	if told == nil {
		t.Fatalf("%s's home never came back after a cut of %s, as its guest reports it", g.ws.Name, lasts)
	}

	// AN AGENT THAT ENDED ON ITS LOST FILES was started again by its unit, and one started since the
	// home came back has nothing to be told: so a new attempt may read as answering, and no other.
	replaced, started := g.clientReplaced(t), under != "" && ending != "" && under != ending

	if reconnected := told.State == apiwire.HomeStorageReconnected; reconnected != replaced && (reconnected || !started) {
		t.Errorf("%s's kernel replaced its client: %t, and its owner is told %q, its agent's attempt %q (%q as "+
			"the cut ended)", g.ws.Name, replaced, told.State, under, ending)
	}

	// LONG ENOUGH AFTER for each way of writing to save again.
	time.Sleep(30 * time.Second)

	_, shown := homeSaid(t, env, g.ws.ID)
	t.Logf("MEASURED: after the cut %s's agent is process %q (was %q), attempt %q (was %q), said %+v", g.ws.Name,
		g.agentProcess(t), agent, attemptIn(t, g.sh), attempt, shown.Agent)

	return at, toldOwner{HomeStorageState: *told, attempt: under}
}

// A WORKSPACE CUT OFF FROM ITS HOME TELLS ITS OWNER, KEEPS WHAT WAS FLUSHED, AND GOES ON (#1158):
// a 90 second cut while the owner's other workspace wants what the lost one held, and a 6 minute
// one alone. Each time the owner is told the home isn't answering and then what became of it, every
// line saved 15 seconds before the cut is there, the writer saves again, and restarting the
// agent as the message says clears it. Then a removal is refused and a discard carried out while the
// home is away (#1182). The image must carry this billet and Claude Code.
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

	at, told := goThroughACut(t, signed, a, short, func() {
		b.background(t, "want "+a.ws.Name)
		waitUntilWithin(t, 20*time.Second, "the owner's other workspace to begin reading during the cut", func() bool {
			_, status := b.sh.run(t, "test -e /tmp/homecut.wanting")

			return status == "0"
		})
	}, b.ws.ID)

	// EACH WAY'S READ ENDS ON ITS OWN, so they are waited for, a bounded while.
	waited, status := "", ""
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(3 * time.Second) {
		if waited, status = b.sh.run(t, "cat /tmp/homecut.wanted"); strings.Count(waited, "lines after") == len(homeCutWays) {
			break
		}
	}

	t.Logf("MEASURED: the owner's other workspace waited for what the lost one held: %s", waited)

	for _, how := range homeCutWays {
		if status != "0" || !regexp.MustCompile(how+`: [1-9]\d* lines`).MatchString(waited) {
			t.Errorf("the owner's other workspace never read what the lost one held (%s, %s)", how, status)
		}
	}

	judgeLines(t, a, b, at, short)
	restartClears(t, signed, a, told)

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
	at, told = goThroughACut(t, signed, c, long, func() {})

	// PAST THE CLUSTER'S AUTOCLOSE (300 s): a client gave up on, so the message of it is tried here
	// whatever the short cut came to.
	if !c.clientReplaced(t) {
		t.Errorf("after %s away %s's kernel never said its client was replaced", long, c.ws.Name)
	}

	if told.State != apiwire.HomeStorageReconnected {
		t.Logf("MEASURED: THE RECONNECTED MESSAGE WAS NOT SEEN: %s's owner is told %q",
			c.ws.Name, told.State)
	}

	judgeLines(t, c, c, at, long)
	restartClears(t, signed, c, told)
	removalsDuringACut(t, ts, signed, c)
}

// removalsDuringACut cuts g off again and asks its removal: without discard it is refused for the
// home, saying why and the way past it, nothing of the workspace ended (#1182), and with discard it
// is carried out while the home is still away.
func removalsDuringACut(t *testing.T, ts *taskStack, env cli.Env, g cutGuest) {
	t.Helper()

	const (
		lasts = 6 * time.Minute
		// room is what must be left of the test before its own bound for the cut to begin, the
		// condition this run was given its window on (fifteen), with the cleanup's own time added.
		room = 20 * time.Minute
	)

	if ends, bounded := t.Deadline(); bounded && time.Until(ends) < room {
		t.Logf("MEASURED: REMOVAL CHECKS SKIPPED: %s is left of the test, under %s", time.Until(ends).Round(time.Second), room)

		return
	}

	home := ts.provisioner.Name(ts.owners[g.ws.CurrentCompute])
	entity := ts.provisioner.Entity(home, g.ws.CurrentCompute)

	defer liftCuts(t)

	g.background(t, "write "+g.ws.Name+"-removed")
	time.Sleep(10 * time.Second)

	// WITH SOMETHING TO SAVE, or the guest has nothing to wait on and the removal is rightly not refused.
	if out, status := g.sh.run(t, "test -s /var/lib/billet/home/claude/cut-"+
		g.ws.Name+"-removed/held"); status != "0" {
		t.Fatalf("%s's writer is not writing (%s): %s", g.ws.Name, status, out)
	}

	began := time.Now()
	cutHome(t, g.link, lasts)

	if waitHomeSaid(t, env, g.ws.ID, began, 3*time.Minute,
		[]apiwire.HomeStorageStatus{apiwire.HomeStorageNotAnswering}) == nil {
		t.Fatalf("%s was cut off and its home was never said not to answer", g.ws.Name)
	}

	// AS IT IS NOW, the home away already: an agent a cut ended is not one the removal did.
	agent, attempt := g.agentProcess(t), attemptIn(t, g.sh)
	if agent == "" || attempt == "" {
		t.Logf("MEASURED: %s's agent is process %q under attempt %q once its home is away, so nothing is said of what a "+
			"removal leaves of it", g.ws.Name, agent, attempt)
	}

	asked := time.Now()
	if err := ts.alloc.RequestRemoval(t.Context(), g.ws.ID, "octocat", true); err != nil {
		t.Fatalf("request %s's removal without discard: %v", g.ws.Name, err)
	}

	waitUntilWithin(t, 2*time.Minute, "the removal of "+g.ws.Name+" to be answered", func() bool {
		now := workspaceIn(t, ts.stack, g.ws.ID)

		return !now.GuardedRemoval()
	})

	got := workspaceIn(t, ts.stack, g.ws.ID)
	t.Logf("MEASURED: %s after it was asked, a removal without discard left the workspace %s, refused %q",
		time.Since(asked).Round(time.Second), got.State, got.RemovalRefusal)

	if got.State != workspace.StateRunning || got.CurrentCompute != g.ws.CurrentCompute ||
		got.RemovalRefusal != workspace.RemovalHomeUnreachable {
		t.Fatalf("a removal with its home cut off left %s on %s, refused %q, want it running on %s, refused %q", got.State,
			got.CurrentCompute, got.RemovalRefusal, g.ws.CurrentCompute, workspace.RemovalHomeUnreachable)
	}

	if now, under := g.agentProcess(t), attemptIn(t, g.sh); agent != "" && attempt != "" &&
		(now != agent || under != attempt) {
		t.Errorf("the refused removal left %s's agent process %q under %q, want %q under %q", g.ws.Name, now, under, agent,
			attempt)
	}

	if shown, err := wsRun(t, env, "show", g.ws.ID); err != nil ||
		!strings.Contains(shown, workspace.RemovalHomeUnreachable.Describe()) {
		t.Errorf("ws show does not say why the removal was refused (%v):\n%s", err, shown)
	}

	discarded := time.Now()
	if err := ts.scheduler.Workspaces().Request(t.Context(), g.ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request %s's removal with discard: %v", g.ws.Name, err)
	}

	// WHAT IS REMOVED, BY NAME, for whoever reads the cluster after: the home outlives its workspace
	// and goes with this test's cleanup.
	t.Logf("REMOVED %s client.%s %s/%s", home, entity, ts.env.ceph.CachePool, g.ws.Volume)

	waitUntilWithin(t, 4*time.Minute, "workspace "+g.ws.Name+" to be destroyed", func() bool {
		return workspaceIn(t, ts.stack, g.ws.ID).State == workspace.StateDestroyed
	})

	// WHILE ITS HOME WAS STILL AWAY, or it says nothing of a discard through an outage.
	if away := time.Since(began); away >= lasts {
		t.Errorf("%s was destroyed %s after its cut of %s began, so not during it", g.ws.Name, away.Round(time.Second), lasts)
	} else {
		t.Logf("MEASURED: with discard it was destroyed in %s, its home still cut off",
			time.Since(discarded).Round(time.Second))
	}

	// BY BILLET, before this test's cleanup removes whatever it left: the key revoked, and the
	// checkout out of the pool. Its trash may hold it yet, for the node's sweep.
	waitUntilWithin(t, time.Minute, g.ws.Name+"'s key to be revoked", func() bool {
		return !keyThere(t, ts.homes, entity) && keysRevoked(t, ts.stack, g.ws.CurrentCompute)
	})

	if ts.env.volumeListed(t, g.ws.Volume) {
		t.Errorf("the discard left %s's checkout %s/%s", g.ws.Name, ts.env.ceph.CachePool, g.ws.Volume)
	}

	// NEVER RECORDED AS SAVED (#1316): a later resume is refused on this record.
	why := workspaceIn(t, ts.stack, g.ws.ID).HomeUnsettled
	switch why {
	case "":
		t.Errorf("%s was discarded with its home cut off, and its home is recorded as settled", g.ws.Name)
	case nodeapi.HomePending:
		// WRITTEN BEFORE THE NODE WAS ASKED, so it is no answer to what became of the home.
		t.Errorf("%s was discarded with its home cut off, and what its node said of the home is not recorded", g.ws.Name)
	}

	t.Logf("MEASURED: the discard recorded the home as unsettled for %q", why)
}
