package guest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/microvmegress"
	"github.com/billet-dev/billet/internal/relay/mux"
)

// asSessionEnv, set, makes this test binary a stand-in for a MicroVM's agent running a session:
// PID 1 of its own pid namespace, in a cgroup namespace whose root is a cgroup of the test's, as
// a MicroVM's agent is.
const asSessionEnv = "BILLET_TEST_MICROVM_SESSION"

// sessionStandIn is what the test hands its stand-in, as JSON in asSessionEnv.
type sessionStandIn struct {
	Passwd, Group, Bin, Root, Digest, HostCgroupNS string
	// Untrusted makes the layout's parent a directory any account may write, which the session's
	// proof of root's paths refuses.
	Untrusted bool
	// Validate runs a validation in place of a session's start and stop.
	Validate bool
}

// testMachineID is the machine id the stand-in's session is started with.
const testMachineID = "0123456789abcdef0123456789abcdef"

// testLimits are the limits the stand-in's session delegates its subtree with.
var testLimits = guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 256 << 20}

// runSessionStandIn is the stand-in: its own /proc, cgroup2 and accounts mounted privately, it
// starts a session over a layout under Root, says where its bridge listens and how its start
// went, and on SIGTERM stops it and says how that went and whether the subtree is gone.
func runSessionStandIn() int {
	var a sessionStandIn
	if err := json.Unmarshal([]byte(os.Getenv(asSessionEnv)), &a); err != nil {
		fmt.Println("stand-in:", err)

		return 2
	}

	// A CGROUP NAMESPACE OF ITS OWN, or nothing is mounted: a cgroup2 mount made from the host's
	// would be the host's root.
	if own, err := os.Readlink("/proc/self/ns/cgroup"); err != nil || own == a.HostCgroupNS {
		fmt.Println("stand-in: no cgroup namespace of its own:", err)

		return 2
	}

	cgroups := filepath.Join(a.Root, "cgroup")

	for _, m := range []struct {
		src, at, fstype string
		flags           uintptr
	}{
		{"", "/", "", unix.MS_REC | unix.MS_PRIVATE},
		{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC},
		{"cgroup2", cgroups, "cgroup2", 0},
		{a.Passwd, "/etc/passwd", "", unix.MS_BIND},
		{a.Group, "/etc/group", "", unix.MS_BIND},
	} {
		if err := unix.Mount(m.src, m.at, m.fstype, m.flags, ""); err != nil {
			fmt.Println("stand-in: mount", m.at+":", err)

			return 2
		}
	}

	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("stand-in:", err)

		return 2
	}

	fmt.Println("bridge:", l.Addr().String())

	// THE PROGRAMS THE ENGINE RUNS, stand-ins root owns in a directory of their own, and where the
	// proof of Chrome's taking goes.
	programs := filepath.Join(a.Root, "programs")

	for _, d := range []string{programs, filepath.Join(programs, "chrome"), filepath.Join(programs, "fonts"), filepath.Join(a.Root, "run")} {
		if err := os.Mkdir(d, 0o755); err != nil || os.Chmod(d, 0o755) != nil {
			fmt.Println("stand-in: the programs' directory:", err)

			return 2
		}
	}

	for _, prog := range []string{filepath.Join(programs, "chrome", "chrome"), filepath.Join(programs, "Xvfb")} {
		if err := forkSafeWriteFile(prog, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil || os.Chmod(prog, 0o755) != nil {
			fmt.Println("stand-in: a program:", err)

			return 2
		}
	}

	if a.Untrusted {
		if err := os.Chmod(a.Root, 0o777); err != nil {
			fmt.Println("stand-in:", err)

			return 2
		}
	}

	// THE AGENT'S OWN OUTPUT, its tail kept as the agent keeps it.
	out, err := newAgentOutput(os.Stderr)
	if err != nil {
		fmt.Println("stand-in:", err)

		return 2
	}

	// THE RUN'S STATE FIRST, AS THE AGENT'S /run MAKES IT, beside the egress directory under the
	// same parent, as /run/billet holds both in a MicroVM: whatever it makes of that parent, the
	// engine still reaches its forwarder through it. Short names, since the socket's whole path is
	// held to a Unix socket's 108 bytes.
	if err := guestmicrovm.MakeStateDir(filepath.Join(a.Root, "b", "agent")); err != nil {
		fmt.Println("stand-in: the agent's state:", err)

		return 2
	}

	s, err := newMicroVMSession(microvmLayout{
		Sockets: filepath.Join(a.Root, "sockets"), State: filepath.Join(a.Root, "state"),
		BrowserDir: filepath.Join(a.Root, "browser"), Policy: filepath.Join(a.Root, "policy"),
		Egress: filepath.Join(a.Root, "b", "e"), MachineID: filepath.Join(a.Root, "machine-id"),
		DmesgRestrict: filepath.Join(a.Root, "dmesg_restrict"), CgroupMount: cgroups, AgentLeaf: "billet-agent",
		Subtree: "billet-browser", ForwarderLeaf: "billet-egress",
		Chrome: filepath.Join(programs, "chrome", "chrome"), Xvfb: filepath.Join(programs, "Xvfb"),
		Marker: filepath.Join(a.Root, "run", "browser-path"), Scratch: []string{filepath.Join(a.Root, "scratch")},
		// FONTS OF ITS OWN, root's: a host's fonts are no guest's to prove.
		Fonts: []string{filepath.Join(programs, "fonts"), filepath.Join(programs, "no-fonts")},
	}, a.Bin, testLimits, l, out.engine, out.log)
	if err != nil {
		fmt.Println("stand-in:", err)

		return 2
	}

	s.logs = out.logs

	if a.Validate {
		return validateStandIn(s, a.Root, cgroups)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = s.Start(ctx, guestmicrovm.Started{Digest: a.Digest, MachineID: testMachineID})
	cancel()
	fmt.Println("start:", errText(err))

	<-stop

	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fmt.Println("stop:", errText(s.Stop(ctx)))

	_, err = os.Stat(filepath.Join(cgroups, "billet-browser"))
	fmt.Println("subtree gone:", errors.Is(err, os.ErrNotExist))

	_, err = os.Stat(filepath.Join(cgroups, "billet-egress"))
	fmt.Println("forwarder leaf gone:", errors.Is(err, os.ErrNotExist))

	return 0
}

// validateStandIn runs s's validation with what a Chrome would leave in its scratch directory
// beforehand, a file and a link of the browser's account's and a file of root's, and says what
// became of each, of the session's subtree and of its machine id.
func validateStandIn(s *microvmSession, root, cgroups string) int {
	browser, err := lookupAccount(defaultBrowserUser)
	if err != nil {
		fmt.Println("stand-in:", err)

		return 2
	}

	scratch := filepath.Join(root, "scratch")
	if err := os.Mkdir(scratch, 0o777); err != nil || os.Chmod(scratch, 0o1777) != nil {
		fmt.Println("stand-in: the scratch directory:", err)

		return 2
	}

	theirs, link, ours := filepath.Join(scratch, "chrome-leftover"), filepath.Join(scratch, "chrome-link"),
		filepath.Join(scratch, "root-file")

	for _, f := range []string{theirs, ours} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			fmt.Println("stand-in: a scratch file:", err)

			return 2
		}
	}

	if err := os.Symlink(ours, link); err != nil || os.Lchown(link, int(browser.UID), int(browser.GID)) != nil ||
		os.Chown(theirs, int(browser.UID), int(browser.GID)) != nil {
		fmt.Println("stand-in: the browser's leftovers:", err)

		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	fmt.Println("validate:", errText(s.Validate(ctx, guestmicrovm.Validation{MachineID: testMachineID})))

	exists := func(p string) bool {
		_, err := os.Lstat(p)

		return !errors.Is(err, os.ErrNotExist)
	}

	fmt.Println("browser's file gone:", !exists(theirs))
	fmt.Println("browser's link gone:", !exists(link))
	fmt.Println("root's file kept:", exists(ours))

	entries, err := os.ReadDir(filepath.Join(root, "browser"))
	fmt.Println("browser's directory empty:", err == nil && len(entries) == 0)

	fmt.Println("subtree gone:", !exists(filepath.Join(cgroups, "billet-browser")))

	id, _ := os.ReadFile(filepath.Join(root, "machine-id")) //nolint:errcheck // an unread one says so
	fmt.Println("machine id:", strings.TrimSpace(string(id)))

	fmt.Println("a second validation:", errText(s.Validate(ctx, guestmicrovm.Validation{MachineID: testMachineID})))

	return 0
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}

	return err.Error()
}

// streamConn is a mux stream as the net.Conn a control call takes: its deadlines are the
// stream's context's, so they are taken and ignored, and each call is bounded by its own.
type streamConn struct{ *mux.Stream }

func (streamConn) LocalAddr() net.Addr              { return &net.UnixAddr{Net: "unix"} }
func (streamConn) RemoteAddr() net.Addr             { return &net.UnixAddr{Net: "unix"} }
func (streamConn) SetDeadline(time.Time) error      { return nil }
func (streamConn) SetReadDeadline(time.Time) error  { return nil }
func (streamConn) SetWriteDeadline(time.Time) error { return nil }

// sessionRun is a stand-in's session a root test started: the layout's root, the cgroup its
// namespace is rooted at, what the secret is, and what it said.
type sessionRun struct {
	t      *testing.T
	root   string
	ns     string
	secret [microvmbridge.SecretSize]byte
	cmd    *exec.Cmd
	lines  chan string
	said   map[string]string
	stderr string
}

func (r *sessionRun) log() string {
	b, _ := os.ReadFile(r.stderr) //nolint:errcheck // what could be read

	return string(b)
}

// next is what the stand-in said for key, waiting for it.
func (r *sessionRun) next(key string) string {
	r.t.Helper()

	for {
		if v, ok := r.said[key]; ok {
			return v
		}

		select {
		case line, ok := <-r.lines:
			if !ok {
				r.t.Fatalf("the stand-in ended before it said %s:\n%v\n%s", key, r.said, r.log())
			}

			k, v, _ := strings.Cut(line, ": ")
			r.said[k] = v
		case <-time.After(60 * time.Second):
			r.t.Fatalf("the stand-in never said %s:\n%v\n%s", key, r.said, r.log())
		}
	}
}

// startSessionStandIn starts the stand-in, as root, into a cgroup of the test's with a cgroup,
// mount and pid namespace of its own, its session starting the engine from engine (this test
// binary when empty), the test's accounts all present unless without names one to leave out.
func startSessionStandIn(t *testing.T, engine string, without ...string) *sessionRun {
	t.Helper()

	return startSessionStandInWith(t, engine, false, without...)
}

// startSessionStandInWith is startSessionStandIn, its layout's parent any account's to write when
// untrusted.
func startSessionStandInWith(t *testing.T, engine string, untrusted bool, without ...string) *sessionRun {
	t.Helper()

	return startSessionStandInAs(t, engine, sessionStandIn{Untrusted: untrusted}, without...)
}

// startSessionStandInAs is startSessionStandIn with the stand-in's own choices as as names them.
func startSessionStandInAs(t *testing.T, engine string, as sessionStandIn, without ...string) *sessionRun {
	t.Helper()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	openTree(t, binDir)

	bin := filepath.Join(binDir, "billet")

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(bin, data, 0o755); err != nil {
		t.Fatal(err)
	}

	if engine == "" {
		engine = bin
	}

	root := t.TempDir()
	openTree(t, root)

	if err := os.Mkdir(filepath.Join(root, "cgroup"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, "dmesg_restrict"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// THE CGROUP THE STAND-IN'S NAMESPACE IS ROOTED AT, removed whole with whatever it left.
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	ns := "/sys/fs/cgroup/billet-test-" + hex.EncodeToString(suffix[:])
	if err := os.Mkdir(ns, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(ns, "cgroup.kill"), []byte("1"), 0) //nolint:errcheck // gone already

		for range 50 {
			if err := removeCgroupTree(ns); err == nil || errors.Is(err, os.ErrNotExist) {
				return
			}

			time.Sleep(100 * time.Millisecond)
		}

		t.Logf("the cgroup %s could not be removed", ns)
	})

	cg, err := os.Open(ns)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = cg.Close() }()

	host, err := os.Readlink("/proc/self/ns/cgroup")
	if err != nil {
		t.Fatal(err)
	}

	r := &sessionRun{t: t, root: root, ns: ns, said: map[string]string{}, lines: make(chan string, 16)}
	_, _ = rand.Read(r.secret[:])

	digest := sha256.Sum256(r.secret[:])
	passwd, group := testAccounts(t)

	for _, name := range without {
		for _, file := range []string{passwd, group} {
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}

			var kept []string

			for _, line := range strings.SplitAfter(string(b), "\n") {
				if !strings.HasPrefix(line, name+":") {
					kept = append(kept, line)
				}
			}

			if err := os.WriteFile(file, []byte(strings.Join(kept, "")), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	as.Passwd, as.Group, as.Bin, as.Root, as.Digest, as.HostCgroupNS = passwd, group, engine, root,
		hex.EncodeToString(digest[:]), host

	standIn, err := json.Marshal(as)
	if err != nil {
		t.Fatal(err)
	}

	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = stderr.Close() }()

	r.stderr = stderr.Name()

	cmd := exec.CommandContext(t.Context(), bin)
	cmd.Env = []string{asSessionEnv + "=" + string(standIn)}
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cg.Fd()),
		Cloneflags: unix.CLONE_NEWCGROUP | unix.CLONE_NEWNS | unix.CLONE_NEWPID}

	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	r.cmd = cmd

	t.Cleanup(func() {
		_ = cmd.Process.Kill() //nolint:errcheck // one that has ended has nothing to kill
		_ = cmd.Wait()         //nolint:errcheck // its status is the test's
	})

	go func() {
		defer close(r.lines)

		sc := bufio.NewScanner(out)
		for sc.Scan() {
			r.lines <- sc.Text()
		}
	}()

	return r
}

// stop stops the stand-in's session and holds it to a stop that removed the subtree.
func (r *sessionRun) stop() {
	r.t.Helper()

	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		r.t.Fatal(err)
	}

	if got := r.next("stop"); got != "ok" {
		r.t.Errorf("the session's stop: %s\n%s", got, r.log())
	}

	if got := r.next("subtree gone"); got != "true" {
		r.t.Errorf("the engine's subtree after the stop: gone %s", got)
	}

	if got := r.next("forwarder leaf gone"); got != "true" {
		r.t.Errorf("the forwarder's leaf after the stop: gone %s", got)
	}
}

// A MICROVM'S SESSION, AS ITS AGENT RUNS IT, SERVES THE ENGINE THROUGH THE BRIDGE AND ENDS WHOLE:
// as root, a stand-in agent that is PID 1 of its own pid namespace, in a cgroup namespace of its
// own, starts a session, which answers only once the engine serves: the fork's machine id
// written, the kernel's log restricted, the subtree delegated with its limits, the engine in its
// leaf and a network namespace of its own. A node's connection on the session's secret, through
// a TLS endpoint as Lambda's, reaches each of the engine's ports and its control port answers;
// another secret is refused. A stop ends the engine and removes its subtree, proved empty.
func TestAMicroVMSessionServesTheEngineThroughTheBridgeAndEndsWhole(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the session's namespaces and delegates its subtree")
	}

	r := startSessionStandIn(t, "")
	addr := r.next("bridge")

	if got := r.next("start"); got != "ok" {
		t.Fatalf("the session's start: %s\n%s", got, r.log())
	}

	// WHAT THE START WROTE: the fork's machine id, and the kernel's log restricted.
	for path, want := range map[string]string{"machine-id": testMachineID + "\n", "dmesg_restrict": "1\n"} {
		if got, err := os.ReadFile(filepath.Join(r.root, path)); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v; want %q", path, got, err, want)
		}
	}

	// THE ENGINE, AS THE HOST SEES IT: alone in its leaf of the subtree, in a network namespace of
	// its own, the launches held to the session's limits.
	subtree := filepath.Join(r.ns, "billet-browser")

	procs := strings.Fields(readFileOrEmpty(filepath.Join(subtree, guestcgroup.EngineLeaf, "cgroup.procs")))
	if len(procs) != 1 {
		t.Fatalf("the engine's leaf holds %v, want the engine alone\n%s", procs, r.log())
	}

	pid, err := strconv.Atoi(procs[0])
	if err != nil {
		t.Fatal(err)
	}

	if got, want := strings.TrimSpace(readFileOrEmpty(fmt.Sprintf("/proc/%d/cgroup", pid))),
		"0::"+strings.TrimPrefix(filepath.Join(subtree, guestcgroup.EngineLeaf), "/sys/fs/cgroup"); got != want {
		t.Errorf("the engine's cgroup: %q, want %q", got, want)
	}

	theirs, terr := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", pid))
	ours, oerr := os.Readlink("/proc/self/ns/net")

	if terr != nil || oerr != nil || theirs == ours {
		t.Errorf("the engine's network namespace %q (%v) is the host's %q (%v)", theirs, terr, ours, oerr)
	}

	for file, want := range map[string]string{
		"pids.max": strconv.Itoa(testLimits.Pids), "memory.max": strconv.FormatInt(testLimits.MemoryBytes, 10),
	} {
		if got := strings.TrimSpace(readFileOrEmpty(filepath.Join(subtree, guestcgroup.Launches, file))); got != want {
			t.Errorf("the launches' %s: %q, want %q", file, got, want)
		}
	}

	// THE NODE'S WAY IN, through a TLS endpoint, as Lambda's terminates the MicroVM's.
	target, err := url.Parse("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}

	endpoint := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(target))
	t.Cleanup(endpoint.Close)

	wss := "wss://" + strings.TrimPrefix(endpoint.URL, "https://") + microvmbridge.Path

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	session, err := microvmbridge.Dial(ctx, wss, nil, endpoint.Client(), microvmbridge.Interactive, r.secret,
		microvmbridge.Options{})
	if err != nil {
		t.Fatalf("the node's connection: %v\n%s", err, r.log())
	}

	defer func() { _ = session.Close() }()

	// EACH PORT IS REACHED THROUGH THE BRIDGE BY ITS NAME, and the control port answers as the
	// engine: the others are proved to reach a socket of their name, not held to their protocols.
	cdp, err := session.Open(ctx, []byte(microvmbridge.StreamCDP))
	if err != nil {
		t.Errorf("the engine's CDP port through the bridge: %v", err)
	} else {
		_ = cdp.Close()
	}

	st, err := session.Open(ctx, []byte(microvmbridge.StreamControl))
	if err != nil {
		t.Fatalf("the engine's control port through the bridge: %v\n%s", err, r.log())
	}

	report, err := guestbrowser.Status(ctx, streamConn{st})
	_ = st.Close()

	if err != nil || report.State != guestbrowser.StateIdle {
		t.Errorf("the engine through the bridge: %+v, %v; want idle", report, err)
	}

	bulk, err := microvmbridge.Dial(ctx, wss, nil, endpoint.Client(), microvmbridge.Bulk, r.secret, microvmbridge.Options{})
	if err != nil {
		t.Fatalf("the node's bulk connection: %v", err)
	}

	defer func() { _ = bulk.Close() }()

	for _, s := range []microvmbridge.Stream{microvmbridge.StreamView, microvmbridge.StreamInput} {
		if bs, err := bulk.Open(ctx, []byte(s)); err != nil {
			t.Errorf("the engine's %s port through the bridge: %v", s, err)
		} else {
			_ = bs.Close()
		}
	}

	// THE NODE HANDS THE GRANT on the agent's own stream, answered once the forwarder is started;
	// the same grant asked again is answered again while its forwarder serves (a node whose answer
	// was lost asks again), and any other grant is refused.
	gateway, identity, named := pinnedGateway(t)

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	grant, err := microvmegress.AppendGrant(nil, microvmegress.Grant{Credential: cred, Gateway: gateway, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}

	hand := func() string {
		t.Helper()

		es, err := session.Open(ctx, []byte(microvmbridge.StreamEgress))
		if err != nil {
			t.Fatalf("the egress stream: %v", err)
		}

		defer func() { _ = es.Close() }()

		if _, err := es.Write(grant); err != nil {
			t.Fatal(err)
		}

		answer, err := bufio.NewReader(es).ReadString('\n')
		if err != nil {
			t.Fatalf("the agent's answer on the egress stream: %v\n%s", err, r.log())
		}

		return answer
	}

	// A GRANT THAT IS NOT ONE, of another version, is refused, and spends nothing: the grant after
	// it is taken.
	whole := grant
	grant = bytes.Clone(whole)
	grant[0]++

	if got := hand(); got != egressRefused {
		t.Errorf("a grant of another version was answered %q, want it refused", got)
	}

	grant = whole

	if got := hand(); got != egressStarted {
		t.Fatalf("the grant was answered %q\n%s", got, r.log())
	}

	// THE FORWARDER, AS THE HOST SEES IT: alone in its own leaf, held to its limits.
	leaf := filepath.Join(r.ns, "billet-egress")

	fprocs := strings.Fields(readFileOrEmpty(filepath.Join(leaf, "cgroup.procs")))
	if len(fprocs) != 1 {
		t.Fatalf("the forwarder's leaf holds %v, want the forwarder alone", fprocs)
	}

	if got, want := strings.TrimSpace(readFileOrEmpty("/proc/"+fprocs[0]+"/cgroup")),
		"0::"+strings.TrimPrefix(leaf, "/sys/fs/cgroup"); got != want {
		t.Errorf("the forwarder's cgroup: %q, want %q", got, want)
	}

	for file, want := range map[string]string{
		"pids.max": strconv.Itoa(forwarderPids), "memory.max": strconv.Itoa(forwarderMemoryBytes), "memory.swap.max": "0",
	} {
		if got := strings.TrimSpace(readFileOrEmpty(filepath.Join(leaf, file))); got != want {
			t.Errorf("the forwarder's %s: %q, want %q", file, got, want)
		}
	}

	if got := hand(); got != egressStarted {
		t.Errorf("the grant asked again was answered %q, want it answered again", got)
	}

	otherCred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	served := grant

	grant, err = microvmegress.AppendGrant(nil, microvmegress.Grant{Credential: otherCred, Gateway: gateway, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}

	if got := hand(); got != egressRefused {
		t.Errorf("another grant was answered %q, want it refused", got)
	}

	grant = served

	// THE WHOLE WAY OUT: from the engine's network namespace, the relay, the forwarder, and the
	// gateway the grant pins, named the session's credential, the bytes coming back unread.
	inNetns(t, pid, func() {
		var c net.Conn

		for deadline := time.Now().Add(10 * time.Second); ; {
			c, err = (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:9223")
			if err == nil || time.Now().After(deadline) {
				break
			}

			time.Sleep(50 * time.Millisecond)
		}

		if err != nil {
			t.Errorf("the relay: %v", err)

			return
		}

		defer func() { _ = c.Close() }()

		sent := []byte("CONNECT example.com:443 HTTP/1.1\r\n\r\n")
		if _, err := c.Write(sent); err != nil {
			t.Error(err)

			return
		}

		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck // a read past it fails below

		got := make([]byte, len(sent))
		if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, sent) {
			t.Errorf("the way out: %q, %v; want %q\n%s", got, err, sent, r.log())
		}
	})

	select {
	case n := <-named:
		if !n.Equal(cred) {
			t.Error("the gateway was named another credential")
		}
	case <-time.After(10 * time.Second):
		t.Error("the gateway was named no credential")
	}

	// THE LOG THE NODE MAY READ HOLDS NO CREDENTIAL, once the grant was handed, the forwarder
	// served and a connection was carried: neither its bytes nor any encoding the grant uses.
	ls, err := session.Open(ctx, []byte(microvmbridge.StreamLog))
	if err != nil {
		t.Fatalf("the log stream: %v", err)
	}

	logged, err := io.ReadAll(io.LimitReader(ls, microvmbridge.MaxLog+1))
	_ = ls.Close()

	switch {
	case err != nil:
		t.Errorf("read the log stream: %v", err)
	case len(logged) == 0:
		t.Error("the session's log is empty")
	}

	raw := cred.Reveal()
	for _, secret := range [][]byte{raw, []byte(base64.RawURLEncoding.EncodeToString(raw)),
		[]byte(base64.StdEncoding.EncodeToString(raw)), []byte(hex.EncodeToString(raw)), grant} {
		if bytes.Contains(logged, secret) {
			t.Errorf("the session's log holds its credential:\n%s", logged)
		}
	}

	// ANOTHER SECRET IS REFUSED.
	var other [microvmbridge.SecretSize]byte
	_, _ = rand.Read(other[:])

	if _, err := microvmbridge.Dial(ctx, wss, nil, endpoint.Client(), microvmbridge.Interactive, other,
		microvmbridge.Options{}); !errors.Is(err, microvmbridge.ErrRefused) {
		t.Errorf("another secret: %v, want it refused", err)
	}

	// THE ENGINE ENDS ON ITS OWN, asked: well within the bound past which its subtree is killed.
	began := time.Now()

	r.stop()

	if took := time.Since(began); took > microvmEngineStop-time.Second {
		t.Errorf("the session's stop took %s: the engine did not end when it was asked", took)
	}
}

// A SESSION WHOSE ENGINE ENDS BEFORE IT SERVES FAILS ITS START, and its stop still removes the
// subtree: a node is never told a session started that serves nothing.
func TestAMicroVMSessionWhoseEngineEndsAtOnceFailsItsStart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the session's namespaces and delegates its subtree")
	}

	r := startSessionStandIn(t, "/bin/true")
	began := time.Now()

	if got := r.next("start"); !strings.Contains(got, "ended before it served") {
		t.Errorf("a session whose engine ended at once: start %q, want it failed for that\n%s", got, r.log())
	}

	// AT ONCE, not past the start's bound: the end is seen between asks.
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("a session whose engine ended at once took %s to fail its start", took)
	}

	r.stop()
}

// A SESSION WHOSE FORWARDER CANNOT SERVE ANSWERS ITS GRANT REFUSED, and leaves nothing of it
// running: the node is told the session's egress is up only on the forwarder's own word, which
// one that refused (here, an image with no billet-egress account) never gives.
func TestAMicroVMSessionWhoseForwarderCannotServeRefusesItsGrant(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the session's namespaces and delegates its subtree")
	}

	r := startSessionStandIn(t, "", microvmForwarderUser)
	addr := r.next("bridge")

	if got := r.next("start"); got != "ok" {
		t.Fatalf("the session's start: %s\n%s", got, r.log())
	}

	target, err := url.Parse("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}

	endpoint := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(target))
	t.Cleanup(endpoint.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	session, err := microvmbridge.Dial(ctx, "wss://"+strings.TrimPrefix(endpoint.URL, "https://")+microvmbridge.Path, nil,
		endpoint.Client(), microvmbridge.Interactive, r.secret, microvmbridge.Options{})
	if err != nil {
		t.Fatalf("the node's connection: %v\n%s", err, r.log())
	}

	defer func() { _ = session.Close() }()

	gateway, identity, _ := pinnedGateway(t)

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	grant, err := microvmegress.AppendGrant(nil, microvmegress.Grant{Credential: cred, Gateway: gateway, Identity: identity})
	if err != nil {
		t.Fatal(err)
	}

	es, err := session.Open(ctx, []byte(microvmbridge.StreamEgress))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = es.Close() }()

	if _, err := es.Write(grant); err != nil {
		t.Fatal(err)
	}

	asked := time.Now()

	answer, err := bufio.NewReader(es).ReadString('\n')

	// AT ONCE: a forwarder that ended without saying it serves is seen at its pipe's end, not
	// waited out.
	if took := time.Since(asked); took > 5*time.Second {
		t.Errorf("a grant whose forwarder could not serve was answered after %s", took)
	}

	if err != nil || answer != egressRefused {
		t.Errorf("a grant whose forwarder could not serve was answered %q, %v; want it refused\n%s", answer, err, r.log())
	}

	if procs := strings.Fields(readFileOrEmpty(filepath.Join(r.ns, "billet-egress", "cgroup.procs"))); len(procs) != 0 {
		t.Errorf("the forwarder that could not serve left %v running", procs)
	}

	// WHY IS THE NODE'S TO READ, on the session's log stream: the agent's own line and the
	// forwarder's, which it wrote to the pipe the agent drains.
	ls, err := session.Open(ctx, []byte(microvmbridge.StreamLog))
	if err != nil {
		t.Fatalf("the log stream: %v", err)
	}

	got, err := io.ReadAll(io.LimitReader(ls, microvmbridge.MaxLog+1))
	_ = ls.Close()

	if err != nil {
		t.Fatalf("read the log stream: %v", err)
	}

	for _, want := range []string{"the session's egress grant was refused", "the " + microvmForwarderUser + " account"} {
		if !bytes.Contains(got, []byte(want)) {
			t.Errorf("the session's log holds no %q:\n%s", want, got)
		}
	}

	r.stop()
}

// A SESSION WHOSE PATHS ARE NOT ROOT'S ALONE STARTS NO ENGINE: a layout whose parent any account
// may write is refused by the session's proof of root's paths, before the engine starts.
func TestAMicroVMSessionWhosePathsAreNotRootsStartsNoEngine(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the session's namespaces and delegates its subtree")
	}

	r := startSessionStandInWith(t, "", true)

	if got := r.next("start"); !strings.Contains(got, "not proved root's") || !strings.Contains(got, "may be written by another account") {
		t.Errorf("a session whose layout's parent any account may write: start %q, want it refused for that\n%s", got, r.log())
	}

	if procs := strings.Fields(readFileOrEmpty(filepath.Join(r.ns, "billet-browser", "engine", "cgroup.procs"))); len(procs) != 0 {
		t.Errorf("an engine started: %v", procs)
	}

	// NOTHING MADE UNDER IT, refused before anything was: no machine id written, no directory made.
	for _, made := range []string{"machine-id", "sockets", "state"} {
		if _, err := os.Lstat(filepath.Join(r.root, made)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was made under a directory not proved: %v", made, err)
		}
	}

	r.stop()
}

// A VALIDATION THAT CANNOT START CHROME STILL ENDS WHOLE AND LEAVES NOTHING OF THE BROWSER'S: the
// session begun as a run's is (its machine id written, its engine started), Chrome's learning
// start refused by a stand-in Chrome that is no browser, and then the session stopped, its subtree
// removed, the browser's directory emptied and every name the browser's account made in a scratch
// directory removed, a link as itself, while root's file is kept; a second validation starts
// nothing. (Real Chrome's validation is the image's test's.)
func TestAMicroVMValidationThatCannotStartChromeEndsWholeAndScrubs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the session's namespaces and delegates its subtree")
	}

	r := startSessionStandInAs(t, "", sessionStandIn{Validate: true})

	if got := r.next("validate"); !strings.Contains(got, "the validation's start of Chrome") {
		t.Errorf("a validation with no browser: %q, want its start of Chrome refused\n%s", got, r.log())
	}

	for key, want := range map[string]string{
		"browser's file gone": "true", "browser's link gone": "true", "root's file kept": "true",
		"browser's directory empty": "true", "subtree gone": "true", "machine id": testMachineID,
	} {
		if got := r.next(key); got != want {
			t.Errorf("%s: %q, want %q\n%s", key, got, want, r.log())
		}
	}

	if got := r.next("a second validation"); !strings.Contains(got, errSessionUsed.Error()) {
		t.Errorf("a second validation: %q, want it refused as a session used", got)
	}
}
