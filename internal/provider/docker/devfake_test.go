package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
)

// fakeDaemon is a docker CLI a test answers through files in its directory: each call's argv is
// recorded in a file of its own, since calls run at once (a build beside a listing), `build`
// waits for a release and exits with the code written there, and each other subcommand prints
// what its file holds, or fails as its error file says.
type fakeDaemon struct {
	dir    string
	script string
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()

	dir := t.TempDir()
	f := &fakeDaemon{dir: dir, script: filepath.Join(dir, "docker")}

	body := `#!/bin/sh
D=` + dir + `
mkdir -p "$D/calls"
printf '%s\n' "$@" > "$(mktemp "$D/calls/call.XXXXXX")"
answer() { if [ -f "$D/$1.err" ]; then cat "$D/$1.err" >&2; exit 1; fi; [ -f "$D/$1" ] && cat "$D/$1"; exit 0; }
case "$1" in
version) answer version ;;
info) case "$*" in *NCPU*) answer ncpu ;; *) answer daemon ;; esac ;;
build) while [ ! -f "$D/release" ]; do sleep 0.02; done; exit "$(cat "$D/release")" ;;
image) case "$2" in inspect) answer image ;; *) exit 0 ;; esac ;;
container) for last; do :; done
  if [ -f "$D/container@$last.err" ]; then cat "$D/container@$last.err" >&2; exit 1; fi
  if [ -f "$D/container@$last" ]; then cat "$D/container@$last"; exit 0; fi
  if [ -f "$D/ran" ] && [ -f "$D/container.after" ]; then cat "$D/container.after"; exit 0; fi; answer container ;;
ps) answer ps ;;
run) : > "$D/ran"; n=0; for c in "$D"/calls/*; do [ "$(head -1 "$c")" = rm ] && n=$((n+1)); done; echo "$n" > "$D/rms-at-run"; echo 0123456789abcdef0123456789abcdef ;;
exec) exit 0 ;;
esac
exit 0
`
	if err := forkSafeWriteFile(f.script, []byte(body), 0o750); err != nil {
		t.Fatal(err)
	}

	f.set(t, "version", "amd64\n")
	f.set(t, "ncpu", "4\n")
	f.set(t, "container.err", "Error: No such container: billet-x\n")

	// A BUILD THE TEST NEVER RELEASED ENDS WITH IT, never outliving its directory.
	t.Cleanup(func() {
		if err := f.put("release", "1"); err != nil {
			t.Errorf("release the fake's build: %v", err)
		}
	})

	return f
}

// set writes what the fake answers name with.
func (f *fakeDaemon) set(t *testing.T, name, body string) {
	t.Helper()

	if err := f.put(name, body); err != nil {
		t.Fatal(err)
	}
}

// put gives the fake name's body whole: a running script finds the file with all of it or not
// at all. Written in place, `build` found release there and empty, and failed on `exit ""`. It
// is made under a hidden name, which nothing of the fake's reads.
func (f *fakeDaemon) put(name, body string) error {
	tmp, err := os.CreateTemp(f.dir, ".put-*")
	if err != nil {
		return err
	}

	if _, err := tmp.WriteString(body); err != nil {
		return errors.Join(err, tmp.Close())
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), filepath.Join(f.dir, name))
}

// clear stops the fake answering name with what it was set to, or forgets the calls it recorded.
func (f *fakeDaemon) clear(t *testing.T, name string) {
	t.Helper()

	if err := os.RemoveAll(filepath.Join(f.dir, name)); err != nil {
		t.Fatal(err)
	}
}

// calls is every call's argv, one call a slice, in no order.
func (f *fakeDaemon) calls(t *testing.T) [][]string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(f.dir, "calls", "call.*"))
	if err != nil {
		t.Fatal(err)
	}

	var out [][]string

	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		if call := strings.TrimSpace(string(b)); call != "" {
			out = append(out, strings.Split(call, "\n"))
		}
	}

	return out
}

// called is the calls whose subcommand is sub.
func (f *fakeDaemon) called(t *testing.T, sub string) [][]string {
	t.Helper()

	var out [][]string

	for _, c := range f.calls(t) {
		if c[0] == sub {
			out = append(out, c)
		}
	}

	return out
}

// devBrowsersOn is a dev browser backend on the fake daemon f, with Chrome accepted.
func devBrowsersOn(t *testing.T, f *fakeDaemon) *DevBrowsers {
	t.Helper()

	billet := linuxBillet(t, "linux", "amd64")

	d, err := NewDevBrowsers(DevBrowsersOptions{Owner: "dev-deployment", Dir: t.TempDir(), ChromeAccepted: true,
		Billet: func() ([]byte, error) { return billet, nil }, Docker: f.script})
	if err != nil {
		t.Fatal(err)
	}

	return d
}

// waitFor waits for cond, failing the test past a bound.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen", what)
		}
	}
}

// A DEV GOLDEN'S BUILDER RUNS UNTIL IT IS DESTROYED, BUILT OR NOT, AND ENDS ONLY BY FAILING: a built
// image is a held builder, never one that ended by itself, which the plane fails its golden for.
// Find, List and GoldenHold say each state, the image's own record is captured, and a destroy
// forgets the builder.
func TestADevGoldensBuilderRunsUntilItIsDestroyed(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	f := newFakeDaemon(t)
	d := devBrowsersOn(t, f)
	ctx := t.Context()
	builder := strings.Repeat("a", 32)
	name := provider.InstanceName(builder)
	build := provider.Spec{Name: name, Workload: provider.WorkloadGoldenBuild, Trust: provider.TrustTrusted}

	if inst, err := d.Launch(ctx, build); err != nil || !inst.Running || inst.Ended {
		t.Fatalf("Launch = %+v, %v; want a running builder", inst, err)
	}

	state := func() (found, running, ended, listed bool, hold string) {
		t.Helper()

		inst, found, err := d.Find(ctx, name)
		if err != nil {
			t.Fatal(err)
		}

		all, err := d.List(ctx)
		if err != nil {
			t.Fatal(err)
		}

		for _, i := range all {
			listed = listed || i.Name == name
		}

		h, err := d.GoldenHold(ctx, name)
		if err != nil {
			t.Fatal(err)
		}

		if inst == nil {
			return found, false, false, listed, h.State
		}

		// RUNNING ONLY AS OBSERVED (#1403), which a build asked again is answered started on.
		return found, inst.Running && inst.RunningObserved, inst.Ended, listed, h.State
	}

	if found, running, ended, listed, hold := state(); !found || !running || ended || !listed || hold != provider.HoldNotYet {
		t.Errorf("building: found %v running %v ended %v listed %v hold %s", found, running, ended, listed, hold)
	}

	// BUILT: its image there, its labels this deployment's and its record.
	f.set(t, "image", "sha256:"+strings.Repeat("1", 64)+"\tdev-deployment\trecord-digest\n")
	f.set(t, "release", "0")

	waitFor(t, "the build's end", func() bool { b := d.built(name); return b.ended })

	if found, running, ended, listed, hold := state(); !found || !running || ended || !listed || hold != provider.HoldHeld {
		t.Errorf("built: found %v running %v ended %v listed %v hold %s, want a held builder", found, running, ended,
			listed, hold)
	}

	if again, err := d.Launch(ctx, build); err != nil || !again.Running || again.Ended {
		t.Errorf("a built builder's launch asked again: %+v, %v", again, err)
	}

	f.set(t, "ps", "")

	ev, err := d.Capture(ctx, name, "", "browsers")
	if err != nil || ev.Record != "record-digest" || ev.Disk != "sha256:"+strings.Repeat("1", 64) || ev.Missing() != "" {
		t.Errorf("Capture = %+v, %v; want the image's own record", ev, err)
	}

	build1 := f.called(t, "build")
	if len(build1) != 1 || !containsAll(build1[0], "--label", devImageLabel+"=dev-deployment",
		devBuilderLabel+"="+builder, devRecordLabel+"=") || containsPrefix(build1[0], ownerLabel) {
		t.Errorf("the build was asked %v, want this deployment's image labels and never a container owner's", build1)
	}

	if teardown, err := d.Destroy(ctx, name); err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("destroy the builder: %v, %v", teardown, err)
	}

	if _, found, err := d.Find(ctx, name); err != nil || found {
		t.Errorf("a destroyed builder: found %v, %v", found, err)
	}
}

// A FAILED BUILD'S BUILDER HAS ENDED: unfit, found ended, and no longer listed.
func TestAFailedDevBuildHasEnded(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	f := newFakeDaemon(t)
	d := devBrowsersOn(t, f)
	ctx := t.Context()
	name := provider.InstanceName(strings.Repeat("b", 32))

	if _, err := d.Launch(ctx, provider.Spec{Name: name, Workload: provider.WorkloadGoldenBuild,
		Trust: provider.TrustTrusted}); err != nil {
		t.Fatal(err)
	}

	f.set(t, "release", "1")
	waitFor(t, "the build's end", func() bool { b := d.built(name); return b.ended })

	inst, found, err := d.Find(ctx, name)
	if err != nil || !found || inst.Running || !inst.Ended {
		t.Errorf("a failed build: %+v found %v, %v; want ended", inst, found, err)
	}

	all, err := d.List(ctx)
	if err != nil || len(all) != 0 {
		t.Errorf("a failed build is listed: %v, %v", all, err)
	}

	if h, err := d.GoldenHold(ctx, name); err != nil || h.State != provider.HoldUnfit {
		t.Errorf("a failed build's hold: %+v, %v; want unfit", h, err)
	}
}

// A DAEMON THAT CANNOT SAY IS NEVER A GOLDEN ABSENT: a hold, a capture and a session's launch whose
// image could not be read answer could-not-tell, and only the daemon's "no such image", or an image
// another deployment made, is absent.
func TestADevDaemonThatCannotSayIsNeverAGoldenAbsent(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	f := newFakeDaemon(t)
	d := devBrowsersOn(t, f)
	ctx := t.Context()
	name := provider.InstanceName(strings.Repeat("c", 32))
	want := provider.SnapshotEvidence{Disk: "sha256:" + strings.Repeat("2", 64)}

	f.set(t, "image.err", "Cannot connect to the Docker daemon at unix:///var/run/docker.sock\n")

	if _, err := d.GoldenHold(ctx, name); err == nil {
		t.Error("a hold the daemon could not answer was answered")
	}

	if _, err := d.LaunchBrowser(ctx, devSessionSpec(t, nil), "", want); err == nil || errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("a session whose image could not be read: %v, want could-not-tell, never absent", err)
	}

	if err := d.ReclaimGolden(ctx, strings.Repeat("c", 32)); err == nil {
		t.Error("a reclaim whose image could not be read answered reclaimed")
	}

	f.set(t, "image.err", "Error: No such image: "+want.Disk+"\n")

	if _, err := d.LaunchBrowser(ctx, devSessionSpec(t, nil), "", want); !errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("a session whose image the daemon holds none of: %v, want ErrGoldenAbsent", err)
	}

	if h, err := d.GoldenHold(ctx, name); err != nil || h.State != provider.HoldUnfit {
		t.Errorf("a builder whose image the daemon holds none of: %+v, %v; want unfit", h, err)
	}

	f.clear(t, "image.err")
	f.set(t, "image", want.Disk+"\tanother-deployment\trecord\n")

	if err := d.FetchGolden(ctx, "", want); !errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("another deployment's image: %v, want ErrGoldenAbsent", err)
	}
}

// A DEV SESSION'S CONTAINER IS THIS DEPLOYMENT'S BY ITS OWN LABEL, under the seccomp profile, its
// CPUs pinned, started with an init, from the golden's image by id; its listing asks by that label
// alone; a session asking more CPUs than the daemon runs is refused before anything is started.
func TestADevSessionsContainerIsLabelledAndPinned(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	f := newFakeDaemon(t)
	d := devBrowsersOn(t, f)
	ctx := t.Context()
	want := provider.SnapshotEvidence{Disk: "sha256:" + strings.Repeat("3", 64)}

	f.set(t, "image", want.Disk+"\tdev-deployment\trecord\n")

	spec := devSessionSpec(t, nil)
	spec.VCPU = 8

	if _, err := d.LaunchBrowser(ctx, spec, "", want); err == nil || !strings.Contains(err.Error(), "the daemon runs 4") {
		t.Errorf("a session asking 8 CPUs of a daemon with 4: %v, want refused", err)
	}

	if runs := f.called(t, "run"); len(runs) != 0 {
		t.Fatalf("a refused session started a container: %v", runs)
	}

	// AS MANY CPUS AS THE DAEMON RUNS is no more than it runs, and is started.
	spec.VCPU = 4

	if _, err := d.LaunchBrowser(ctx, spec, "", want); !errors.Is(err, provider.ErrNotWorkspace) {
		t.Errorf("a session asking the daemon's 4 CPUs: %v, want it started", err)
	}

	if runs := f.called(t, "run"); len(runs) != 1 || !containsAll(runs[0], "0-3") {
		t.Fatalf("a session asking the daemon's 4 CPUs was run as %v", runs)
	}

	f.clear(t, "calls")

	spec.VCPU = 2

	// THE CONTAINER IS NEVER SEEN AGAIN, so the launch ends at once, as one gone, never waiting out
	// its engine's bound.
	began := time.Now()

	if _, err := d.LaunchBrowser(ctx, spec, "", want); !errors.Is(err, provider.ErrNotWorkspace) {
		t.Errorf("a session whose container is gone at once: %v, want ErrNotWorkspace", err)
	}

	if took := time.Since(began); took > devReadyWithin/2 {
		t.Errorf("a session whose container is gone took %s to say so, waiting on its engine", took)
	}

	runs := f.called(t, "run")
	if len(runs) != 1 {
		t.Fatalf("runs: %v", runs)
	}

	run := runs[0]
	if !containsAll(run, "--init", "--cpuset-cpus", "0-1", devOwnerLabel+"=dev-deployment",
		devSessionLabel+"="+spec.Browser.SessionID, "seccomp="+d.profile) || run[len(run)-1] != want.Disk ||
		containsPrefix(run, ownerLabel+"=") {
		t.Errorf("the container was run as %v", run)
	}

	if _, err := d.List(ctx); err != nil {
		t.Fatal(err)
	}

	ps := f.called(t, "ps")
	if len(ps) == 0 {
		t.Fatal("nothing was listed")
	}

	for _, call := range ps {
		if !containsAll(call, "label="+devOwnerLabel+"=dev-deployment") || containsPrefix(call, "label="+ownerLabel) {
			t.Errorf("a listing asked %v, want this deployment's dev label alone", call)
		}
	}

	// A CONTAINER THAT HAS STOPPED is said at once too, ended and restarted afresh by the launch,
	// whose container then never runs.
	f.clear(t, "container.err")
	f.set(t, "container", "0123456789abcdef\tdev-deployment\t"+spec.Browser.SessionID+"\tfalse\t\t1\n")

	began = time.Now()

	if _, err := d.LaunchBrowser(ctx, spec, "", want); !errors.Is(err, provider.ErrWorkspaceNotRunning) {
		t.Errorf("a session whose container stopped: %v, want ErrWorkspaceNotRunning", err)
	}

	if took := time.Since(began); took > devReadyWithin/2 {
		t.Errorf("a session whose container stopped took %s to say so, waiting on its engine", took)
	}
}

// containsAll says whether args hold every one of want: exactly, or, for a want ending in "=",
// as an argument beginning with it.
func containsAll(args []string, want ...string) bool {
	for _, w := range want {
		found := false

		for _, a := range args {
			if a == w || strings.HasSuffix(w, "=") && strings.HasPrefix(a, w) {
				found = true

				break
			}
		}

		if !found {
			return false
		}
	}

	return true
}

// containsPrefix says whether an argument begins with prefix.
func containsPrefix(args []string, prefix string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}

	return false
}

// AN EXEC'S CONNECTION HALF-CLOSES AS A SOCKET DOES: its input ended tells the far end nothing more
// comes, a deadline set after asks nothing of the closed half, and what the far end still says is
// read to its end.
func TestAnExecsConnectionHalfClosesAsASocketDoes(t *testing.T) {
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "cat")
	cmd.Stdin, cmd.Stdout = inR, outW

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	_, _ = inR.Close(), outW.Close()

	c := newExecConn(cmd, inW, outR, slog.New(slog.DiscardHandler))

	t.Cleanup(func() { _ = c.Close() })

	if _, err := c.Write([]byte("echo")); err != nil {
		t.Fatal(err)
	}

	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Errorf("a deadline after the half-close: %v", err)
	}

	got, err := io.ReadAll(c)
	if err != nil || string(got) != "echo" {
		t.Errorf("read after the half-close: %q, %v; want what the far end said, to its end", got, err)
	}
}

// recordingGate is a SessionGate recording what it was asked, in order, refusing an Admit while
// refuse is set: each ask with how many of the fake daemon's calls of a kind had run, an admission
// the engine's dials and a forget the removals (counted, since the daemon's log of its calls is not
// in the order they ran).
type recordingGate struct {
	mu     sync.Mutex
	asked  []string
	refuse error
	ran    func(verb string) int
	// held is the one container it admitted under a name, which a forget lets go; holders the
	// container a test says holds an address.
	held    map[string]string
	heldAt  netip.Addr
	holders map[netip.Addr]string
}

func (g *recordingGate) Admit(name, container string, addr netip.Addr, session string, hosts []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.asked = append(g.asked, fmt.Sprintf("admit %s %s %v by %s as %s with %d execs", addr, session, hosts, container,
		name, g.ran("exec")))

	if g.refuse == nil {
		g.held = map[string]string{name: container}
	}

	return g.refuse
}

func (g *recordingGate) Holder(addr netip.Addr) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	container, ok := g.holders[addr]

	return container, ok
}

func (g *recordingGate) Admitted(name string) (string, netip.Addr, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	container, ok := g.held[name]

	return container, g.heldAt, ok
}

func (g *recordingGate) Forget(container string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.asked = append(g.asked, fmt.Sprintf("forget %s with %d rms", container, g.ran("rm")))
	g.held = nil

	for addr, holder := range g.holders {
		if holder == container {
			delete(g.holders, addr)
			g.refuse = nil
		}
	}
}

func (g *recordingGate) got() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.asked)
}

// A GATED SESSION'S ONE WAY OUT IS THE GATEWAY (#1031): its container is started on the dev network
// with Chrome told the gateway, its address admitted with its list before its engine is asked
// anything; an address another session holds is refused and the container ended; and a destroy
// forgets the session's address before the container leaves the network.
func TestAGatedSessionsOneWayOutIsTheGateway(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	f := newFakeDaemon(t)
	d := devBrowsersOn(t, f)
	ctx := t.Context()
	want := provider.SnapshotEvidence{Disk: "sha256:" + strings.Repeat("4", 64)}
	gate := &recordingGate{ran: func(verb string) int { return len(f.called(t, verb)) }}

	d.UseGate("billet-dev-browser-net", "http://172.18.0.1:8412", gate)

	f.set(t, "image", want.Disk+"\tdev-deployment\trecord\n")

	spec := devSessionSpec(t, []string{"example.com"})
	spec.VCPU = 2

	// NO CONTAINER YET; ONCE ONE IS RUN, the daemon describes it on the dev network at 172.18.0.5.
	f.set(t, "container.after", "0123456789abcdef\tdev-deployment\t"+spec.Browser.SessionID+"\ttrue\t172.18.0.5\t1\n")

	// ITS ENGINE NEVER ANSWERS HERE (the fake's exec says nothing), so the launch waits out its bound;
	// what is asked of the gate before that is the test's.
	launched := make(chan error, 1)

	lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	go func() {
		_, err := d.LaunchBrowser(lctx, spec, "", want)
		launched <- err
	}()

	<-launched

	runs := f.called(t, "run")
	if len(runs) != 1 || !containsAll(runs[0], "--network", "billet-dev-browser-net", "--proxy", "http://172.18.0.1:8412") {
		t.Fatalf("the gated session was run as %v", runs)
	}

	asked := gate.got()
	if len(asked) == 0 || !strings.HasPrefix(asked[0], "admit 172.18.0.5 "+spec.Browser.SessionID+" [example.com]") {
		t.Fatalf("the gate was asked %v, want the container's address admitted with its list", asked)
	}

	execs := f.called(t, "exec")
	if len(execs) == 0 {
		t.Fatal("the engine was never dialled")
	}

	// ADMITTED BEFORE ITS ENGINE WAS ASKED: the admission came while no exec had run.
	if !strings.HasSuffix(asked[0], " by 0123456789abcdef as "+spec.Name+" with 0 execs") {
		t.Errorf("the gate was asked %q, want the container admitted before its engine was dialled", asked[0])
	}

	// A DESTROY FORGETS FIRST, then the container goes.
	if _, err := d.Destroy(ctx, "0123456789abcdef"); err != nil {
		t.Fatal(err)
	}

	// FORGOTTEN BEFORE THE CONTAINER WENT: the forget came while no removal had run.
	asked = gate.got()
	if last := asked[len(asked)-1]; last != "forget 0123456789abcdef with 0 rms" {
		t.Errorf("a destroy asked the gate %v, want the container's admission forgotten before its removal", asked)
	}

	rms := f.called(t, "rm")
	if len(rms) == 0 {
		t.Fatal("the container was not removed")
	}

	// AN ADDRESS ANOTHER SESSION HOLDS: refused, and the container it was started in goes.
	gate.mu.Lock()
	gate.refuse = errors.New("held")
	gate.mu.Unlock()

	f.clear(t, "calls")
	f.clear(t, "ran")

	if _, err := d.LaunchBrowser(ctx, spec, "", want); err == nil || !strings.Contains(err.Error(), "held") {
		t.Errorf("a session whose address another holds: %v, want the gate's refusal", err)
	}

	if rms := f.called(t, "rm"); len(rms) != 1 || !containsAll(rms[0], "0123456789abcdef") {
		t.Errorf("a refused session's container was left: removals %v", rms)
	}
}

// A GATED SESSION'S ADDRESS IS FORGOTTEN HOWEVER IT IS DESTROYED (#1031): by the short id `docker ps`
// prints, which a node destroys by, the gate is asked to forget the container's whole id; and a
// container removed some other way, which a node then asks no destroy of, is forgotten once its
// Find says it is gone, and only once the daemon says the container admitted there is gone.
func TestAGatedSessionsAddressIsForgottenHoweverItGoes(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	f := newFakeDaemon(t)
	d := devBrowsersOn(t, f)
	ctx := t.Context()
	whole := "0123456789abcdef" + strings.Repeat("0", 48)
	gate := &recordingGate{ran: func(verb string) int { return len(f.called(t, verb)) },
		held: map[string]string{"billet-cccccccccccccccccccccccccccccccc": whole}}

	d.UseGate("billet-dev-browser-net", "http://172.18.0.1:8412", gate)

	// BY ITS SHORT ID: the daemon describes it whole.
	f.clear(t, "container.err")
	f.set(t, "container", whole+"\tdev-deployment\tbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\ttrue\t172.18.0.5\t1\n")

	if _, err := d.Destroy(ctx, whole[:12]); err != nil {
		t.Fatal(err)
	}

	if asked := gate.got(); len(asked) != 1 || asked[0] != "forget "+whole+" with 0 rms" {
		t.Errorf("a destroy by its short id asked the gate %v, want its whole id forgotten first", asked)
	}

	// GONE SOME OTHER WAY: its Find says so, and the daemon says the container admitted there is gone.
	gate.mu.Lock()
	gate.asked, gate.held = nil, map[string]string{"billet-cccccccccccccccccccccccccccccccc": whole}
	gate.mu.Unlock()

	f.set(t, "ps", "")
	f.set(t, "container.err", "Error: No such container: "+whole+"\n")

	if _, found, err := d.Find(ctx, "billet-cccccccccccccccccccccccccccccccc"); err != nil || found {
		t.Fatalf("Find a removed container: %v, %v", found, err)
	}

	if asked := gate.got(); len(asked) != 1 || !strings.HasPrefix(asked[0], "forget "+whole+" ") {
		t.Errorf("a removed container's Find asked the gate %v, want it forgotten", asked)
	}

	// COULD-NOT-TELL FORGETS NOTHING: the daemon cannot say whether the container is gone.
	gate.mu.Lock()
	gate.asked, gate.held = nil, map[string]string{"billet-cccccccccccccccccccccccccccccccc": whole}
	gate.mu.Unlock()

	f.set(t, "container.err", "Cannot connect to the Docker daemon\n")

	if _, _, err := d.Find(ctx, "billet-cccccccccccccccccccccccccccccccc"); err == nil {
		t.Error("a Find that could not tell what became of its container answered no error")
	}

	if asked := gate.got(); len(asked) != 0 {
		t.Errorf("a Find that could not tell asked the gate %v, want nothing", asked)
	}
}

// WHAT A GATE HOLDS FOR A CONTAINER STILL RUNNING IS KEPT, AND ONE GONE OR STOPPED IS LET GO (#1031):
// a Find that finds no container under a name keeps what the gate holds there while the container
// it admitted still runs; a launch whose address the gate holds for another container that has
// stopped lets that one go and is admitted; and one whose holder still runs is refused, and its own
// container ended.
func TestADevGateLetsGoOnlyOfAContainerThatLeftItsNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	f := newFakeDaemon(t)
	d := devBrowsersOn(t, f)
	ctx := t.Context()
	name := "billet-cccccccccccccccccccccccccccccccc"
	other := "ffffffffffff" + strings.Repeat("0", 52)
	gate := &recordingGate{ran: func(verb string) int { return len(f.called(t, verb)) },
		held: map[string]string{name: other}}

	d.UseGate("billet-dev-browser-dev-deployment", "http://172.18.0.1:8412", gate)

	// STILL RUNNING: the name's container is not listed, but the one the gate holds there runs.
	f.set(t, "ps", "")
	f.set(t, "container@"+other, other+"\tdev-deployment\tsession-x\ttrue\t172.18.0.9\t1\n")

	if _, found, err := d.Find(ctx, name); err != nil || found {
		t.Fatalf("Find: %v, %v", found, err)
	}

	if asked := gate.got(); len(asked) != 0 {
		t.Errorf("a Find whose gate's container still runs asked the gate %v, want nothing", asked)
	}

	// STOPPED, AT THE ADDRESS A NEW CONTAINER WAS GIVEN: let go, and the new one admitted.
	want := provider.SnapshotEvidence{Disk: "sha256:" + strings.Repeat("4", 64)}
	f.set(t, "image", want.Disk+"\tdev-deployment\trecord\n")

	spec := devSessionSpec(t, nil)
	spec.VCPU = 2

	gate.mu.Lock()
	gate.held = nil
	gate.holders = map[netip.Addr]string{netip.MustParseAddr("172.18.0.5"): other}
	gate.refuse = errors.New("held")
	gate.mu.Unlock()

	f.set(t, "container@"+other, other+"\tdev-deployment\tsession-x\tfalse\t\t1\n")
	f.set(t, "container.after", "0123456789abcdef\tdev-deployment\t"+spec.Browser.SessionID+"\ttrue\t172.18.0.5\t1\n")

	lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	_, _ = d.LaunchBrowser(lctx, spec, "", want) //nolint:errcheck // its engine never answers here; the gate's asks are the test's

	asked := gate.got()
	if len(asked) != 3 || !strings.HasPrefix(asked[1], "forget "+other+" ") || !strings.HasPrefix(asked[2], "admit 172.18.0.5 ") {
		t.Errorf("a launch at a stopped container's address asked the gate %v, want it let go and the launch admitted", asked)
	}

	// STILL RUNNING THERE: refused, nothing let go, and the new container ended.
	gate.mu.Lock()
	gate.asked = nil
	gate.holders = map[netip.Addr]string{netip.MustParseAddr("172.18.0.5"): other}
	gate.refuse = errors.New("held")
	gate.mu.Unlock()

	f.set(t, "container@"+other, other+"\tdev-deployment\tsession-x\ttrue\t172.18.0.5\t1\n")
	f.clear(t, "ran")
	f.clear(t, "calls")

	if _, err := d.LaunchBrowser(ctx, spec, "", want); err == nil || !strings.Contains(err.Error(), "held") {
		t.Errorf("a launch at a running container's address: %v, want refused", err)
	}

	for _, ask := range gate.got() {
		if strings.HasPrefix(ask, "forget "+other) {
			t.Errorf("a running holder was let go: %v", gate.got())
		}
	}

	if rms := f.called(t, "rm"); len(rms) != 1 {
		t.Errorf("a refused launch's container was removed %d times, want once", len(rms))
	}
}

// A DEV CONTAINER NOT WHERE IT SHOULD BE IS STARTED AFRESH, AND ANOTHER DEPLOYMENT'S IS NEVER REMOVED
// (#1031): a running container on a second network beside the dev one, or, with no gate, one on the
// dev network, is ended and started afresh; and a destroy of a container another deployment's
// labels name removes nothing.
func TestADevContainerNotWhereItShouldBeIsStartedAfresh(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	for _, c := range []struct {
		name  string
		gated bool
		desc  string
	}{
		{"on a second network", true, "\ttrue\t172.18.0.5\t2\n"},
		{"on the dev network with no gate", false, "\ttrue\t172.18.0.5\t1\n"},
		{"stopped with no gate", false, "\tfalse\t\t1\n"},
		{"stopped behind the gate", true, "\tfalse\tinvalid IP\t1\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeDaemon(t)
			d := devBrowsersOn(t, f)
			ctx := t.Context()
			want := provider.SnapshotEvidence{Disk: "sha256:" + strings.Repeat("4", 64)}

			if c.gated {
				d.UseGate("billet-dev-browser-dev-deployment", "http://172.18.0.1:8412",
					&recordingGate{ran: func(verb string) int { return len(f.called(t, verb)) }})
			}

			f.set(t, "image", want.Disk+"\tdev-deployment\trecord\n")

			spec := devSessionSpec(t, nil)
			spec.VCPU = 2

			f.clear(t, "container.err")
			f.set(t, "container", "0123456789abcdef\tdev-deployment\t"+spec.Browser.SessionID+c.desc)

			// THE FRESH ONE, ONCE RUN, WHERE IT SHOULD BE.
			fresh := "\ttrue\t\t1\n"
			if c.gated {
				fresh = "\ttrue\t172.18.0.6\t1\n"
			}

			f.set(t, "container.after", "0123456789abcdef\tdev-deployment\t"+spec.Browser.SessionID+fresh)

			lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()

			_, _ = d.LaunchBrowser(lctx, spec, "", want) //nolint:errcheck // its engine never answers here

			if rms, runs := f.called(t, "rm"), f.called(t, "run"); len(rms) != 1 || len(runs) != 1 {
				t.Errorf("a running container %s was removed %d times and a fresh one run %d times, want once each",
					c.name, len(rms), len(runs))
			}
		})
	}

	t.Run("another deployment's", func(t *testing.T) {
		f := newFakeDaemon(t)
		d := devBrowsersOn(t, f)

		f.clear(t, "container.err")
		f.set(t, "container", "0123456789abcdef\tanother-deployment\tsession\ttrue\t\t1\n")

		if teardown, err := d.Destroy(t.Context(), "0123456789ab"); !errors.Is(err, provider.ErrNotWorkspace) ||
			teardown != provider.TeardownRequested {
			t.Errorf("destroying another deployment's container answered %v, %v; want refused", teardown, err)
		}

		if rms := f.called(t, "rm"); len(rms) != 0 {
			t.Errorf("another deployment's container was removed: %v", rms)
		}
	})
}

// WHAT THE GATE HOLDS UNDER A SESSION'S NAME FOR ANOTHER CONTAINER IS LET GO ONLY ONCE IT IS NOT THERE
// (#1031): a launch finding its name's container under another id than the gate's keeps the gate's
// while that one runs at the address it was admitted at, and lets it go once it runs elsewhere,
// which a restart gives it; and a stopped container's address, which its network's entry renders
// "invalid IP", is read as none, so its destroy goes ahead.
func TestALaunchLetsGoOfItsNamesLastContainerOnlyOnceItIsNotThere(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}

	other := "eeeeeeeeeeee" + strings.Repeat("0", 52)

	for _, c := range []struct {
		name   string
		at     string
		forget bool
	}{
		{"running where it was admitted", "172.18.0.9", false},
		{"running elsewhere since a restart", "172.18.0.7", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeDaemon(t)
			d := devBrowsersOn(t, f)
			gate := &recordingGate{ran: func(verb string) int { return len(f.called(t, verb)) },
				held:   map[string]string{"billet-cccccccccccccccccccccccccccccccc": other},
				heldAt: netip.MustParseAddr("172.18.0.9")}

			d.UseGate("billet-dev-browser-dev-deployment", "http://172.18.0.1:8412", gate)

			want := provider.SnapshotEvidence{Disk: "sha256:" + strings.Repeat("4", 64)}
			f.set(t, "image", want.Disk+"\tdev-deployment\trecord\n")

			spec := devSessionSpec(t, nil)
			spec.VCPU = 2

			f.clear(t, "container.err")
			f.set(t, "container", "0123456789abcdef\tdev-deployment\t"+spec.Browser.SessionID+"\tfalse\tinvalid IP\t1\n")
			f.set(t, "container@"+other, other+"\tdev-deployment\tsession-x\ttrue\t"+c.at+"\t1\n")

			lctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			_, _ = d.LaunchBrowser(lctx, spec, "", want) //nolint:errcheck // its engine never answers here; the gate's asks are the test's

			forgot := false

			for _, ask := range gate.got() {
				forgot = forgot || strings.HasPrefix(ask, "forget "+other+" ")
			}

			if forgot != c.forget {
				t.Errorf("a name's last container %s: forgotten %v, want %v (%v)", c.name, forgot, c.forget, gate.got())
			}

			// THE STOPPED CONTAINER UNDER THE NAME, ITS ADDRESS "invalid IP", was ended for the fresh one,
			// before it was run.
			rmsAtRun, err := os.ReadFile(filepath.Join(f.dir, "rms-at-run"))
			if err != nil || strings.TrimSpace(string(rmsAtRun)) != "1" ||
				!containsAll(f.called(t, "rm")[0], "0123456789abcdef") {
				t.Errorf("a stopped container whose address reads invalid IP: %q removals before the fresh run (%v), "+
					"want its own one", rmsAtRun, err)
			}
		})
	}
}
