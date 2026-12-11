package guest

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/guestcgroup"
	"github.com/billet-dev/billet/internal/guestmicrovm"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/relay/mux"
)

// asSessionEnv, set, makes this test binary a stand-in for a MicroVM's agent running a session:
// PID 1 of its own pid namespace, in a cgroup namespace whose root is a cgroup of the test's, as
// a MicroVM's agent is.
const asSessionEnv = "BILLET_TEST_MICROVM_SESSION"

// sessionStandIn is what the test hands its stand-in, as JSON in asSessionEnv.
type sessionStandIn struct {
	Passwd, Group, Bin, Root, Digest, HostCgroupNS string
}

// testMachineID is the machine id the stand-in's session is started with.
const testMachineID = "0123456789abcdef0123456789abcdef"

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

	s := &microvmSession{
		layout: microvmLayout{
			Sockets: filepath.Join(a.Root, "sockets"), State: filepath.Join(a.Root, "state"),
			BrowserDir: filepath.Join(a.Root, "browser"), Policy: filepath.Join(a.Root, "policy"),
			Egress: filepath.Join(a.Root, "egress"), MachineID: filepath.Join(a.Root, "machine-id"),
			DmesgRestrict: filepath.Join(a.Root, "dmesg_restrict"), CgroupMount: cgroups, AgentLeaf: "billet-agent",
			Subtree: "billet-browser",
		},
		bin:       a.Bin,
		limits:    guestcgroup.Limits{Pids: 64, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 256 << 20},
		bridge:    l,
		engineLog: os.Stderr,
		log:       slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)

	err = s.Start(context.Background(), guestmicrovm.Started{Digest: a.Digest, MachineID: testMachineID})
	fmt.Println("start:", errText(err))

	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fmt.Println("stop:", errText(s.Stop(ctx)))

	_, err = os.Stat(filepath.Join(cgroups, "billet-browser"))
	fmt.Println("subtree gone:", errors.Is(err, os.ErrNotExist))

	return 0
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}

	return err.Error()
}

// streamConn is a mux stream as the net.Conn a control call takes: its deadlines are the
// stream's context's, so they are taken and ignored.
type streamConn struct{ *mux.Stream }

func (streamConn) LocalAddr() net.Addr              { return &net.UnixAddr{Net: "unix"} }
func (streamConn) RemoteAddr() net.Addr             { return &net.UnixAddr{Net: "unix"} }
func (streamConn) SetDeadline(time.Time) error      { return nil }
func (streamConn) SetReadDeadline(time.Time) error  { return nil }
func (streamConn) SetWriteDeadline(time.Time) error { return nil }

// A MICROVM'S SESSION, AS ITS AGENT RUNS IT, SERVES THE ENGINE THROUGH THE BRIDGE AND ENDS WHOLE:
// as root, a stand-in agent that is PID 1 of its own pid namespace, in a cgroup namespace of its
// own, starts a session: the fork's machine id written, the kernel's log restricted, the layout
// made, the subtree vacated and delegated, the engine started in its own namespaces, and the
// bridge open. A node's connection on the session's secret, through a TLS endpoint as Lambda's,
// reaches the engine's control port; another secret is refused. A stop ends the engine and
// removes its subtree, proved empty.
func TestAMicroVMSessionServesTheEngineThroughTheBridgeAndEndsWhole(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the session's namespaces and delegates its subtree")
	}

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

	root := t.TempDir()
	openTree(t, root)

	for _, d := range []string{"cgroup"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "dmesg_restrict"), []byte("0\n"), 0o644); err != nil { //nolint:gosec // G306: a stand-in for a sysctl
		t.Fatal(err)
	}

	// THE CGROUP THE STAND-IN'S NAMESPACE IS ROOTED AT, removed with whatever it left.
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])

	ns := filepath.Join("/sys/fs/cgroup", "billet-test-"+hex.EncodeToString(suffix[:]))
	if err := os.Mkdir(ns, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(ns, "cgroup.kill"), []byte("1"), 0) //nolint:errcheck // gone already

		for _, d := range []string{"billet-browser/launches", "billet-browser/engine", "billet-browser", "billet-agent", ""} {
			for range 50 {
				if err := os.Remove(filepath.Join(ns, d)); err == nil || errors.Is(err, os.ErrNotExist) {
					break
				}

				time.Sleep(100 * time.Millisecond)
			}
		}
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

	var secret [microvmbridge.SecretSize]byte
	_, _ = rand.Read(secret[:])

	digest := sha256.Sum256(secret[:])
	passwd, group := testAccounts(t)

	standIn, err := json.Marshal(sessionStandIn{Passwd: passwd, Group: group, Bin: bin, Root: root,
		Digest: hex.EncodeToString(digest[:]), HostCgroupNS: host})
	if err != nil {
		t.Fatal(err)
	}

	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = stderr.Close() }()

	logOf := func() string {
		b, _ := os.ReadFile(stderr.Name()) //nolint:errcheck // what could be read

		return string(b)
	}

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

	t.Cleanup(func() {
		_ = cmd.Process.Kill() //nolint:errcheck // one that has ended has nothing to kill
		_ = cmd.Wait()         //nolint:errcheck // its status is the test's below
	})

	lines := make(chan string, 16)

	go func() {
		defer close(lines)

		sc := bufio.NewScanner(out)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()

	said := map[string]string{}

	next := func(key string) string {
		t.Helper()

		for {
			if v, ok := said[key]; ok {
				return v
			}

			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("the stand-in ended before it said %s:\n%v\n%s", key, said, logOf())
				}

				k, v, _ := strings.Cut(line, ": ")
				said[k] = v
			case <-time.After(60 * time.Second):
				t.Fatalf("the stand-in never said %s:\n%v\n%s", key, said, logOf())
			}
		}
	}

	addr := next("bridge")

	if got := next("start"); got != "ok" {
		t.Fatalf("the session's start: %s\n%s", got, logOf())
	}

	// WHAT THE START WROTE: the fork's machine id, and the kernel's log restricted.
	for path, want := range map[string]string{"machine-id": testMachineID + "\n", "dmesg_restrict": "1\n"} {
		if got, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v; want %q", path, got, err, want)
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

	var report guestbrowser.Report

	for deadline := time.Now().Add(30 * time.Second); ; {
		session, err := microvmbridge.Dial(t.Context(), wss, nil, endpoint.Client(), microvmbridge.Interactive, secret,
			microvmbridge.Options{})
		if err == nil {
			st, oerr := session.Open(t.Context(), []byte(microvmbridge.StreamControl))
			if oerr == nil {
				report, err = guestbrowser.Status(t.Context(), streamConn{st})
				_ = st.Close()
			} else {
				err = oerr
			}

			_ = session.Close()

			if err == nil {
				break
			}
		}

		if time.Now().After(deadline) {
			t.Fatalf("the engine never answered through the bridge: %v\n%s", err, logOf())
		}

		time.Sleep(200 * time.Millisecond)
	}

	if report.State != guestbrowser.StateIdle {
		t.Errorf("the engine reports %+v through the bridge, want idle", report)
	}

	// ANOTHER SECRET IS REFUSED.
	var other [microvmbridge.SecretSize]byte
	_, _ = rand.Read(other[:])

	if _, err := microvmbridge.Dial(t.Context(), wss, nil, endpoint.Client(), microvmbridge.Interactive, other,
		microvmbridge.Options{}); !errors.Is(err, microvmbridge.ErrRefused) {
		t.Errorf("another secret: %v, want it refused", err)
	}

	// THE STOP, which ends the engine and removes its subtree, proved empty.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	if got := next("stop"); got != "ok" {
		t.Errorf("the session's stop: %s\n%s", got, logOf())
	}

	if got := next("subtree gone"); got != "true" {
		t.Errorf("the engine's subtree after the stop: gone %s", got)
	}
}
