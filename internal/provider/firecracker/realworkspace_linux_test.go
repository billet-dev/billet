//go:build linux

package firecracker

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/relay"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// TWO FORKS OF ONE GOLDEN, EACH IN A NETWORK NAMESPACE OF ITS OWN, THROUGH THE REAL
// JAILER (#510).
//
// A golden is captured with its network recorded from the bridge's DHCP, and restored twice
// at once as workspaces: each fork resumes holding the golden's MAC and address, which on one
// bridge would be the same guest twice, and each is reached here only through its own
// namespace. A workspace's guest runs no command, so each fork's reporter (an HTTP server on
// its preview port, and what only the guest can see) is started through its own terminal, as
// its owner would start a server (#1083). It proves what
// the issue is done on, with real guests: the relay (DialWorkspace) reaches a fork's
// preview port and nothing else, and another workspace, a peer routed to the workspace
// range through the host, and the host's own processes are each refused, the host's own
// rules counting the attempts. It then destroys both and finds no veth and no namespace
// left. Times are logged beside docs/reference/records/workspace-snapshots.md.
//
// It skips wherever requireRealHost does, and without BILLET_TEST_WORKSPACE_NETWORK, a
// range for the forks' veths that overlaps nothing on the host, and runs in the sandbox
// requireRealHost gives it: the forks' veths, its egress host and the workspace tables
// a restore makes are the sandbox's, never a production node's beside it (#1254).
func TestRealFirecrackerRestoresForksIntoNamespacesOfTheirOwn(t *testing.T) {
	pool := os.Getenv("BILLET_TEST_WORKSPACE_NETWORK")
	if pool == "" {
		t.Skip("set BILLET_TEST_WORKSPACE_NETWORK to a range for the forks' veths to run this")
	}

	env, ok := requireRealHost(t)
	if !ok {
		return
	}

	cfg := env.cfg
	cfg.WorkspaceNetwork = pool
	// A CHECKOUT OF A GIBIBYTE, which the guest's agent waits for before it runs anything (#976,
	// #1083): a fork launched as a workspace is given one, as a node gives every workspace.
	cfg.WorkspaceVolume = config.GiB

	host := egress.NewHost(t.TempDir(), slog.Default())
	t.Cleanup(host.Close)
	host.Prepare(t.Context())

	if err := host.Ready(); err != nil {
		t.Fatalf("this host cannot apply a workspace's list: %v", err)
	}

	disk := checkoutDisk{rbdDisk: env.disk}

	p, err := New(selftestDeployment, cfg, disk, WithBootWait(20*time.Second), WithEgress(host))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	builder := provider.InstanceName(env.lease)
	snapshot := "selftest-ws-" + env.lease[:12]
	published := filepath.Join(p.snapshotsDir(), snapshot)

	// THE GOLDEN'S DISK GOES LAST, after the builder and every fork (cleanups run in
	// reverse), because each holds a mapping or a clone of it.
	t.Cleanup(func() {
		if err := env.disk.removeGolden(context.WithoutCancel(t.Context()), goldenDiskPrefix+env.lease); err != nil {
			t.Errorf("remove the golden's system disk: %v", err)
		}
	})
	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		if _, err := p.Destroy(ctx, builder); err != nil {
			t.Errorf("cleanup the builder: %v", err)
		}
	})
	t.Cleanup(func() {
		if err := os.RemoveAll(published); err != nil {
			t.Errorf("remove the published snapshot: %v", err)
		}
	})

	// A GOLDEN BUILD, whose hold Capture waits for (#508): no command and no registration,
	// since every fork resumes holding what the golden held. EACH FORK is released from that
	// hold with its own metadata, which asks every workspace's guest for its terminal (#511).
	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the builder: %v", err)
	}

	evidence, err := p.Capture(t.Context(), builder, snapshot, "workspace:selftest")
	if err != nil {
		t.Fatalf("Capture the golden: %v", err)
	}

	record := publishedRecord(t, published)
	if record.Network == nil {
		t.Fatal("the capture recorded no network, so no fork can be a workspace")
	}

	t.Logf("the golden's network: %+v", *record.Network)

	policy, err := egress.Compile([]string{"example.com"})
	if err != nil {
		t.Fatal(err)
	}

	// EACH FORK A WORKSPACE OF ITS OWN, its id its lease's and its checkout the volume derived from it,
	// discarded after its fork is gone (cleanups run in reverse).
	ids := []string{freshLease(t), freshLease(t)}
	names := []string{provider.InstanceName(ids[0]), provider.InstanceName(ids[1])}

	t.Cleanup(func() {
		ctx, cancel := teardownContext(t)
		defer cancel()

		for _, id := range ids {
			if err := disk.DiscardWorkspaceVolume(ctx, workspaceVolumePrefix+id, p.owner); err != nil {
				t.Errorf("discard the checkout of %s: %v", id, err)
			}
		}
	})

	t.Cleanup(func() {
		for _, name := range names {
			destroyWithin(t, p, name, "cleanup the fork")
		}
	})

	errs := make([]error, len(names))
	took := make([]time.Duration, len(names))

	var wg sync.WaitGroup

	for i, name := range names {
		wg.Add(1)

		go func() {
			defer wg.Done()

			began := time.Now()
			_, errs[i] = p.LaunchWorkspace(t.Context(), provider.Spec{
				Name: name, Image: env.image, VCPU: 2, Memory: 1 * config.GiB,
				Trust: provider.TrustTrusted, Egress: policy, Workload: provider.WorkloadWorkspace,
				Workspace: &provider.WorkspaceSpec{
					WorkspaceID: ids[i], Volume: workspaceVolumePrefix + ids[i], PreviewPorts: []uint16{8080},
					Repository: "acme/widgets",
				},
			}, snapshot, evidence)
			took[i] = time.Since(began)
		}()
	}

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("LaunchWorkspace of fork %d (%s): %v", i, names[i], err)
		}
	}

	t.Logf("restored 2 forks into namespaces of their own concurrently, each from request to running: %s, %s",
		took[0].Round(time.Millisecond), took[1].Round(time.Millisecond))

	links := make([]workspacenet.Link, len(names))

	for i, name := range names {
		res, err := resourcesOf(p.jailFor(name))
		if err != nil || res.Workspace == nil {
			t.Fatalf("the record of %s: %+v, %v", name, res.Workspace, err)
		}

		if res.Workspace.Address != record.Network.Address || res.Workspace.MAC != record.Network.MAC {
			t.Errorf("%s holds %s (%s), want the golden's %s (%s)", name, res.Workspace.Address, res.Workspace.MAC,
				record.Network.Address, record.Network.MAC)
		}

		if links[i], err = workspacenet.LinkFor(p.pool, mustTapIndex(t, res.Tap)); err != nil {
			t.Fatal(err)
		}

		// ITS ALIAS CAME THROUGH THE RENAME FROM ITS PENDING NAME, and nothing is left
		// under that name.
		if alias, present, err := sysLinkAlias(links[i].Host); err != nil || !present ||
			alias != workspacenet.LinkAlias(names[i]) {
			t.Errorf("%s carries the alias %q (present %v, %v), want %q", links[i].Host, alias, present, err,
				workspacenet.LinkAlias(names[i]))
		}

		if _, present, err := sysLinkAlias(links[i].Pending); err != nil || present {
			t.Errorf("%s is still on the host (%v)", links[i].Pending, err)
		}

		// RELEASED, PROVED, AND ITS NAMESPACE OPENED ONLY THEN (#1070): the rules a launch put
		// in force held now let the guest out of its namespace.
		if !res.Released || !res.Unique.proved() {
			t.Errorf("%s is recorded released %t, proved %t", name, res.Released, res.Unique.proved())
		}

		ns, err := p.namespaceOfVMM(p.jailFor(name))
		if err != nil {
			t.Fatalf("reach %s's namespace: %v", name, err)
		}

		out, err := p.run(t.Context(), nsenterBinary, []string{"--net=" + ns.Path(), "--", nftBinary, "list", "chain",
			"inet", "billet_ws", "forward"})
		_ = ns.Close()

		if err != nil || !strings.Contains(string(out), "oifname \""+workspacenet.Uplink+"\" accept") {
			t.Errorf("%s's namespace does not let it out after its release (%v):\n%s", name, err, out)
		}
	}

	// WITH BOTH RUNNING, ANOTHER LAUNCH AND A RESTART ARE STILL ADMITTED: the routes and the
	// devices the kernel made for them are a workspace's own to the checks a restore and a
	// node's start run, and not something that takes the range.
	if err := p.checkPoolRoutes(t.Context()); err != nil {
		t.Errorf("with two workspaces running, the route check refuses the next: %v", err)
	}

	if err := checkWorkspacePool(p.pool, hostAddresses, sysLinkAlias); err != nil {
		t.Errorf("with two workspaces running, a node would not start: %v", err)
	}

	// A SERVER ON EACH FORK'S PREVIEW PORT, started through its terminal, since a workspace's guest
	// runs no command: its metadata carries none, and its start ends at its coding agent (#1083).
	// Without it the preview is refused for want of a server, so the first GET below, which needs an
	// answer, is the control for what the fork's reporter says; the namespace's refusals have their own,
	// a listener reached from inside it.
	for i, name := range names {
		began := time.Now()

		startReporter(t, p, name, ids[i][:8])
		t.Logf("%s's terminal started its reporter %s after it was asked", name, time.Since(began).Round(time.Millisecond))
	}

	// THE RELAY REACHES EACH FORK'S PREVIEW PORT, the same address in each, through its
	// own namespace.
	for _, name := range names {
		began := time.Now()

		if status, err := previewGet(t, p, name); err != nil || status != http.StatusOK {
			t.Fatalf("GET / through %s's preview port: %d, %v", name, status, err)
		}

		t.Logf("the relay's first answer from %s took %s", name, time.Since(began).Round(time.Millisecond))
	}

	// A NODE THAT RESTARTED HOLDS NOTHING OF A RUNNING FORK, and finds it again: the
	// second fork's namespace let go here (its VMM keeps it), KeepWorkspaces opens it
	// from the VMM between two pid proofs, never the host's, serves its DHCP and marks it
	// ready, and the relay reaches it through what it holds.
	p.workspaces.drop(names[1])
	p.KeepWorkspaces(t.Context(), []*provider.Instance{{Name: names[1], Running: true}})

	if again := p.workspaces.get(names[1]); again == nil || !again.serving() || !again.ready.Load() {
		t.Fatalf("a running fork was not found again after its namespace was let go: %+v", again)
	}

	if status, err := previewGet(t, p, names[1]); err != nil || status != http.StatusOK {
		t.Fatalf("GET / through a fork found again: %d, %v", status, err)
	}

	// WHAT THE FORK ITSELF SEES, read twice through the relay so the second is the fork's
	// own and not a page the golden left: its loop has gone round since, its address is
	// the golden's, its lease was renewed by the namespace (its lifetime refreshed, which
	// a lease left to run out would not be, and the namespace's DHCP rule counting the
	// reply), a name on its list resolved and was reached, and an address nothing
	// answered was refused.
	// THE SECOND READ WAITS, within a bound, for the fork's loop to have reached its listed
	// name: a fork released from a golden held early in its boot resolves nothing for its
	// first few seconds while its resolver starts (measured 2026-11-30: no answer at its
	// first round, 200 by its sixth), and each failed round costs its curl's timeouts.
	first := workspaceStatus(t, p, names[0])
	time.Sleep(25 * time.Second)

	second := workspaceStatus(t, p, names[0])
	for deadline := time.Now().Add(90 * time.Second); second["listed"] == "000" && time.Now().Before(deadline); {
		time.Sleep(5 * time.Second)
		second = workspaceStatus(t, p, names[0])
	}

	t.Logf("the fork reported %v, then %v", first, second)

	if first["n"] == "" || first["n"] == second["n"] {
		t.Errorf("the fork's loop did not go round between two reads (%q, then %q): these are not its own", first["n"],
			second["n"])
	}

	if !strings.HasPrefix(second["addr"], record.Network.Address+"/") {
		t.Errorf("the fork holds %q, want the golden's %s", second["addr"], record.Network.Address)
	}

	if lft, err := strconv.Atoi(second["lft"]); err != nil || lft < 3585 {
		t.Errorf("the fork's address has %q seconds left 25 s after its restore: its lease was not renewed", second["lft"])
	}

	if replies := namespaceDHCPReplies(t, p.workspaces.get(names[0])); replies == 0 {
		t.Error("the namespace's DHCP rule counted no reply to its guest")
	}

	if second["listed"] == "" || second["listed"] == "000" {
		t.Errorf("the fork reached its listed name with %q, want an HTTP answer", second["listed"])
	}

	if second["hard"] != "000" {
		t.Errorf("the fork reached an address nothing admitted with %q, want it refused", second["hard"])
	}

	// AND NOTHING ELSE: not another port, by DialWorkspace or by a socket the namespace's
	// own rule refuses.
	if _, err := p.DialWorkspace(t.Context(), names[0], 22); !errors.Is(err, provider.ErrPortNotPermitted) {
		t.Errorf("DialWorkspace to port 22: %v", err)
	}

	a := p.workspaces.get(names[0])
	if a == nil {
		t.Fatal("no namespace is held for the first fork")
	}

	guest := netip.MustParseAddr(record.Network.Address)
	if err := dialFrom(t, a.ns, netip.AddrPortFrom(guest, 22)); err == nil {
		t.Error("a socket opened in the namespace reached the guest's port 22")
	}

	// NOTHING ELSE REACHES A FORK: another workspace, a peer on the physical network, the
	// host's own process, each counted by the host's own rules.
	// AT A LISTENER THAT ANSWERS, inside the first fork's namespace on its end of the veth,
	// so each refusal is the rules' and not a port nobody holds; the control is a
	// connection to it from inside that namespace.
	target := netip.AddrPortFrom(links[0].NamespaceAddr.Addr(), 8080)
	stopListening := listenInNamespace(t, a.ns, target, "namespace")

	if err := dialFrom(t, a.ns, target); err != nil {
		t.Fatalf("control: the namespace's own listener from inside it: %v", err)
	}

	if b := p.workspaces.get(names[1]); b == nil {
		t.Fatal("no namespace is held for the second fork")
	} else if err := dialFrom(t, b.ns, target); err == nil {
		t.Error("the other workspace's namespace reached a listener in the first fork's namespace")
	}

	peer := newWorkspacePeer(t, env.lease[:6], p.pool)
	forward, output := hostCounter(t, "forward"), hostCounter(t, "output")

	if err := dialIn(t, peer, target); err == nil {
		t.Error("a peer on the physical network reached a listener in the first fork's namespace")
	}

	if got := hostCounter(t, "forward"); got <= forward {
		t.Errorf("the host's forward rule counted %d, then %d: it did not refuse the peer", forward, got)
	}

	if err := dialIn(t, "", target); err == nil {
		t.Error("the host's own process reached a listener in the first fork's namespace")
	}

	if got := hostCounter(t, "output"); got <= output {
		t.Errorf("the host's output rule counted %d, then %d: it did not refuse the host's own process", output, got)
	}

	// THE TEST'S OWN SOCKET HOLDS THE NAMESPACE, and goes before the teardown that is to
	// leave none.
	stopListening()

	// A DESTROYED FORK LEAVES NO VETH, AND THE NODE HOLDS NOTHING OF ITS NAMESPACE, which
	// then goes with its VMM.
	for i, name := range names {
		if _, err := p.Destroy(t.Context(), name); err != nil {
			t.Fatalf("Destroy %s: %v", name, err)
		}

		if _, present, err := sysLinkAlias(links[i].Host); err != nil || present {
			t.Errorf("after Destroy, %s is present %v (%v)", links[i].Host, present, err)
		}

		if p.workspaces.get(name) != nil {
			t.Errorf("after Destroy, the node still holds %s's namespace", name)
		}
	}
}

// workspaceReporter is what each fork's terminal starts: an HTTP server on the preview port over
// /tmp/ws, and a loop that renews the guest's DHCP lease and writes to /tmp/ws/status
// what the guest sees: a counter, its address and the seconds left on it, and the HTTP
// status of a name on its list (example.com) and of an address nothing answered
// (1.1.1.1), 000 when refused. As the runner account, which may sudo in the image.
//
// THE GUEST'S RESOLVER CACHE IS FLUSHED BEFORE EACH LOOKUP: a fork resumes with whatever
// the golden's resolver cached, and an address answered from that cache never passes
// the workspace's resolver, so its list never admits it.
const workspaceReporter = `mkdir -p /tmp/ws && cd /tmp/ws
python3 -m http.server 8080 --bind 0.0.0.0 >/dev/null 2>&1 &
n=0
while :; do
	n=$((n+1))
	sudo -n networkctl renew eth0 >/dev/null 2>&1
	sleep 1
	line=$(ip -4 -o addr show dev eth0)
	addr=$(printf '%s' "$line" | awk '{print $4}')
	lft=$(printf '%s' "$line" | sed -n 's/.*valid_lft \([0-9]*\)sec.*/\1/p')
	sudo -n resolvectl flush-caches >/dev/null 2>&1
	listed=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 https://example.com/ || true)
	hard=$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 https://1.1.1.1/ || true)
	dns=$(resolvectl dns eth0 2>&1 | tr -s ' \n' ' ')
	res=$(timeout 5 getent ahostsv4 example.com 2>&1 | awk 'NR==1{print $1}')
	printf 'n=%s\naddr=%s\nlft=%s\nlisted=%s\nhard=%s\ndns=%s\nres=%s\n' "$n" "$addr" "$lft" "$listed" "$hard" \
		"$dns" "$res" >.status
	mv .status status
	sleep 1
done`

// startReporter starts workspaceReporter in a fork through its terminal, as its owner would start a
// server, in a session of its own (setsid) so it outlives the terminal's, whose end hangs up on its
// shell's process group alone. The script is typed in base64, so nothing the terminal's echo does
// to a long line reaches it. The line it waits for ($((6*7)) answered 42) only the command's output
// holds, never the echo of what was typed; it says the script was written and forked, and the
// preview's first GET says it serves. The reporter lives in the terminal unit's cgroup, so a
// terminal server that failed and was restarted mid-test takes it with it.
func startReporter(t *testing.T, p *Provider, name, tag string) {
	t.Helper()

	session := awaitTerminal(t, p, name)
	defer session.Close()

	started := "started-42-" + tag
	line := "echo " + base64.StdEncoding.EncodeToString([]byte(workspaceReporter)) +
		" | base64 -d >/tmp/ws-reporter.sh && setsid -f bash /tmp/ws-reporter.sh </dev/null >/dev/null 2>&1 &&" +
		" echo started-$((6*7))-" + tag + "\n"

	if err := relay.WriteFrame(session, relay.KindData, []byte(line)); err != nil {
		t.Fatalf("type the reporter into %s's terminal: %v", name, err)
	}

	seen := make(chan bool, 1)

	go func() {
		var out strings.Builder

		for {
			f, err := relay.ReadFrame(session)
			if err != nil {
				seen <- false

				return
			}

			if f.Kind == relay.KindData {
				out.Write(f.Payload)

				if strings.Contains(out.String(), started) {
					seen <- true

					return
				}
			}
		}
	}()

	select {
	case ok := <-seen:
		if !ok {
			t.Fatalf("%s's terminal ended before it said the reporter started", name)
		}
	case <-time.After(time.Minute):
		t.Fatalf("%s's terminal did not say the reporter started within a minute", name)
	}
}

// workspaceStatus reads /status from a fork's preview port through the relay.
//
// A FORK WHOSE LOOP HAS NOT WRITTEN IT YET answers 404: the loop starts once startReporter
// started it, so a 404 is asked again, up to a bound that fails the test.
func workspaceStatus(t *testing.T, p *Provider, name string) map[string]string {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)

	for {
		if time.Now().After(deadline) {
			t.Fatalf("%s wrote no status within 30s of its restore", name)
		}

		code, body := readWorkspaceStatus(t, p, name)

		switch {
		case code == http.StatusOK:
			status := map[string]string{}

			for line := range strings.SplitSeq(body, "\n") {
				if k, v, ok := strings.Cut(line, "="); ok {
					status[k] = v
				}
			}

			return status
		case code != http.StatusNotFound:
			t.Fatalf("%s's status: %d %q", name, code, body)
		}

		time.Sleep(time.Second)
	}
}

// readWorkspaceStatus is one read of /status, its HTTP status and its body.
func readWorkspaceStatus(t *testing.T, p *Provider, name string) (int, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	conn, err := p.DialWorkspace(ctx, name, 8080)
	if err != nil {
		t.Fatalf("DialWorkspace(%s): %v", name, err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // the read fails without it

	if _, err := fmt.Fprint(conn, "GET /status HTTP/1.0\r\nHost: preview\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read %s's status: %v", name, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s's status: %v", name, err)
	}

	return resp.StatusCode, string(body)
}

// namespaceDHCPReplies is how many DHCP replies a workspace's namespace has counted
// toward its guest.
func namespaceDHCPReplies(t *testing.T, w *workspaceNet) int64 {
	t.Helper()

	if w == nil {
		t.Fatal("no namespace is held for the fork")
	}

	out, err := exec.CommandContext(t.Context(), nsenterBinary, "--net="+w.ns.Path(), "--", "nft", "-j", "list",
		"chain", "inet", "billet_ws", "output").Output()
	if err != nil {
		t.Fatalf("list the namespace's output chain: %v", err)
	}

	var doc struct {
		Nftables []struct {
			Rule *struct {
				Expr []map[string]any `json:"expr"`
			} `json:"rule"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}

	for _, entry := range doc.Nftables {
		if entry.Rule == nil || !strings.Contains(fmt.Sprint(entry.Rule.Expr), "68") {
			continue
		}

		for _, expr := range entry.Rule.Expr {
			if c, ok := expr["counter"].(map[string]any); ok {
				if packets, ok := c["packets"].(float64); ok {
					return int64(packets)
				}
			}
		}
	}

	t.Fatalf("the namespace's output chain has no counted DHCP reply rule: %s", out)

	return 0
}

// publishedRecord reads a published snapshot's compatibility record.
func publishedRecord(t *testing.T, published string) compatibility {
	t.Helper()

	dir, err := os.Open(published)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()

	record, _, err := readCompatibility(dir, filepath.Join(published, compatibilityFile))
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}

	return record
}

// previewGet is GET / on a fork's preview port, through the relay, retried for a few
// seconds while the restored guest settles.
func previewGet(t *testing.T, p *Provider, name string) (int, error) {
	t.Helper()

	deadline := time.Now().Add(60 * time.Second)

	for {
		status, err := previewGetOnce(t, p, name)
		if err == nil || time.Now().After(deadline) {
			return status, err
		}

		time.Sleep(250 * time.Millisecond)
	}
}

func previewGetOnce(t *testing.T, p *Provider, name string) (int, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	conn, err := p.DialWorkspace(ctx, name, 8080)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck // the read fails without it

	if _, err := fmt.Fprint(conn, "GET / HTTP/1.0\r\nHost: preview\r\n\r\n"); err != nil {
		return 0, err
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	return resp.StatusCode, nil
}

// newWorkspacePeer is a namespace on a veth of its own to the host, routed to the
// workspace range through it: a peer on the physical network, as far as the host can
// tell. Removed when the test ends.
func newWorkspacePeer(t *testing.T, tag string, pool netip.Prefix) string {
	t.Helper()

	ns, hostEnd := "wspeer-"+tag, "wsp"+tag

	// EACH NAME TAKEN AWAY ONLY ONCE THIS RUN HAS MADE IT: an add refused because the name is
	// held fails, and leaves what holds it alone.
	sh(t, "ip", "netns", "add", ns)
	t.Cleanup(func() { _ = run("ip", "netns", "del", ns) }) //nolint:errcheck // this run's, if it is still there

	sh(t, "ip", "link", "add", hostEnd, "type", "veth", "peer", "name", "eth0", "netns", ns)
	t.Cleanup(func() { _ = run("ip", "link", "del", hostEnd) }) //nolint:errcheck // this run's, if it is still there
	sh(t, "ip", "addr", "add", "198.18.231.1/30", "dev", hostEnd)
	sh(t, "ip", "link", "set", hostEnd, "up")
	sh(t, "ip", "-n", ns, "addr", "add", "198.18.231.2/30", "dev", "eth0")
	sh(t, "ip", "-n", ns, "link", "set", "eth0", "up")
	sh(t, "ip", "-n", ns, "route", "add", pool.String(), "via", "198.18.231.1")

	return ns
}

// checkoutDisk is the real tests' root disk with a workspace's checkout volumes beside it (#1083), in the
// throwaway cluster's cache pool, through the same rbd the root disk drives. A LOCAL TYPE RATHER THAN
// internal/store/ceph, as rbdDisk is: a provider does not import the store. A volume is labelled for the
// deployment that claimed it and marked once its guest is told it, in its image metadata.
type checkoutDisk struct {
	rbdDisk
}

// A CHECKOUT DISK IS A NODE'S WORKSPACE VOLUMES, or LaunchWorkspace refuses it for keeping none.
var _ WorkspaceVolumes = checkoutDisk{}

// Keys of a checkout volume's image metadata.
const (
	checkoutOwnerKey    = "billet.test.deployment"
	checkoutAttachedKey = "billet.test.attached"
)

// noBlocklist keeps a write that breaks an image's lock from blocklisting its holder, as the store's client
// passes on every such write: a blocklisted kernel client fails every rbd device on this shared host.
func noBlocklist(args ...string) []string {
	return append([]string{"--rbd_blocklist_on_break_lock", "false"}, args...)
}

// rbdOut runs rbd against the throwaway cluster, answering its output and an error naming what it said.
func (d checkoutDisk) rbdOut(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, d.bin, d.args(args...)...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("rbd %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}

	return string(out), nil
}

// ClaimWorkspaceVolume creates the volume at sizeBytes, labelled for deployment, and refuses one labelled
// for another.
func (d checkoutDisk) ClaimWorkspaceVolume(ctx context.Context, name, deployment string, sizeBytes int64) error {
	spec := d.cache + "/" + name

	if out, err := d.rbdOut(ctx, "info", spec); err != nil {
		if !strings.Contains(out, "No such file or directory") {
			return err
		}

		if _, err := d.rbdOut(ctx, "create", "--size", strconv.FormatInt((sizeBytes+(1<<20)-1)>>20, 10)+"M",
			spec); err != nil {
			return err
		}

		_, err := d.rbdOut(ctx, noBlocklist("image-meta", "set", spec, checkoutOwnerKey, deployment)...)

		return err
	}

	owner, err := d.rbdOut(ctx, "image-meta", "get", spec, checkoutOwnerKey)
	if err != nil {
		return err
	}

	if strings.TrimSpace(owner) != deployment {
		return fmt.Errorf("the checkout %s is another deployment's", spec)
	}

	return nil
}

// mappedAt answers the devices the volume is mapped at here, as `rbd device list` says.
func (d checkoutDisk) mappedAt(ctx context.Context, name string) ([]string, error) {
	out, err := exec.CommandContext(ctx, d.bin, d.args("device", "list", "--format", "json")...).Output()
	if err != nil {
		return nil, fmt.Errorf("rbd device list: %w", err)
	}

	var mapped []struct {
		Pool, Name, Snap, Device string
	}

	if err := json.Unmarshal(out, &mapped); err != nil {
		return nil, fmt.Errorf("rbd device list's answer: %w", err)
	}

	var devices []string

	for _, m := range mapped {
		if m.Pool == d.cache && m.Name == name && (m.Snap == "" || m.Snap == "-") {
			devices = append(devices, m.Device)
		}
	}

	return devices, nil
}

// MapWorkspaceVolume answers the device the volume is mapped at here, mapping it only where it is not, as
// the store's client does: the provider asks again to read which device is its, and a second `rbd device
// map` makes a second mapping beside the first.
func (d checkoutDisk) MapWorkspaceVolume(ctx context.Context, name, _ string) (string, error) {
	devices, err := d.mappedAt(ctx, name)
	if err != nil {
		return "", err
	}

	switch len(devices) {
	case 0:
	case 1:
		return devices[0], nil
	default:
		return "", fmt.Errorf("the checkout %s is mapped at %d devices", name, len(devices))
	}

	out, err := exec.CommandContext(ctx, d.bin, d.args("device", "map", d.cache+"/"+name)...).Output()
	if err != nil {
		return "", fmt.Errorf("rbd device map %s: %w", name, err)
	}

	return strings.TrimSpace(string(out)), nil
}

// UnmapWorkspaceVolume lets go of every mapping of the volume here, waiting out the kernel client's moment
// of holding one after its VMM exits, as rbdDisk.DiscardRoot does, and answers nil only once none is left.
func (d checkoutDisk) UnmapWorkspaceVolume(ctx context.Context, name, _ string) error {
	spec := d.cache + "/" + name

	for attempt := 0; ; attempt++ {
		devices, err := d.mappedAt(ctx, name)
		if err != nil {
			return err
		}

		if len(devices) == 0 {
			return nil
		}

		// NOT KILLED BY ITS CALLER'S CANCELLATION, each attempt bounded, as the store's client unmaps
		// (internal/store/ceph's unmapDevice): a killed unmap leaves the image's lock with the host's
		// kernel client, and the next command that breaks it blocklists that client, failing every rbd
		// device on this shared host.
		attemptCtx, cancelAttempt := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		out, err := d.rbdOut(attemptCtx, "device", "unmap", devices[0])

		cancelAttempt()

		if err == nil {
			continue
		}

		if !strings.Contains(out, "Device or resource busy") || attempt == 19 {
			return fmt.Errorf("unmap %s at %s: %w", spec, devices[0], err)
		}

		timer := time.NewTimer(250 * time.Millisecond)

		select {
		case <-ctx.Done():
			timer.Stop()

			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}

// DiscardWorkspaceVolume unmaps and removes the volume; one already gone is done.
func (d checkoutDisk) DiscardWorkspaceVolume(ctx context.Context, name, deployment string) error {
	if err := d.UnmapWorkspaceVolume(ctx, name, deployment); err != nil {
		return err
	}

	if out, err := d.rbdOut(ctx, noBlocklist("rm", d.cache+"/"+name)...); err != nil &&
		!strings.Contains(out, "No such file or directory") {
		return err
	}

	return nil
}

// MarkWorkspaceVolumeAttached records that the volume's guest is about to be told it.
func (d checkoutDisk) MarkWorkspaceVolumeAttached(ctx context.Context, name, _ string) error {
	_, err := d.rbdOut(ctx, noBlocklist("image-meta", "set", d.cache+"/"+name, checkoutAttachedKey, "1")...)

	return err
}

// WorkspaceVolumeAttached says whether the volume was ever marked: false for one never marked or gone.
func (d checkoutDisk) WorkspaceVolumeAttached(ctx context.Context, name, _ string) (bool, error) {
	out, err := d.rbdOut(ctx, "image-meta", "get", d.cache+"/"+name, checkoutAttachedKey)
	if err != nil {
		// ONLY AN ABSENCE IS NEVER MARKED: the key or the image not there. Anything else is could-not-tell.
		if strings.Contains(out, "(2) No such file or directory") {
			return false, nil
		}

		return false, err
	}

	return strings.TrimSpace(out) == "1", nil
}
