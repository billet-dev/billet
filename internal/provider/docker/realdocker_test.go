package docker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/usage"
)

// A real container, launched and destroyed through real docker.
//
// The stub tests assert what billet SAYS; this asserts that what it says works.
// Uses busybox rather than the runner image because the assertion is about the
// launch path, and a 2GB pull would turn a provider test into a network test.
func TestRealDockerLaunchAndDestroy(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	p := New("billet-selftest")

	// A unique name per run. Docker refuses to start a container whose name is
	// taken, so a previous failed run would otherwise block every later one —
	// which is exactly what happened while writing this. Runner names are
	// unique per launch in production for the same reason.
	name := fmt.Sprintf("billet-selftest-%d", os.Getpid())

	// Belt and braces: if an earlier run died between launch and cleanup, take
	// the leftover with us rather than failing on it.
	t.Cleanup(func() {
		//nolint:errcheck // best-effort sweep of a leftover from an earlier crash
		_ = exec.CommandContext(context.WithoutCancel(t.Context()),
			"docker", "rm", "-f", name).Run()
	})

	inst, err := p.Launch(t.Context(), provider.Spec{
		Name:      name,
		Image:     "busybox:latest",
		Command:   []string{"sleep", "300"},
		VCPU:      1,
		Memory:    256 * config.MiB,
		Trust:     provider.TrustTrusted,
		JITConfig: "not-a-real-registration",
	})
	if err != nil {
		t.Fatalf("Launch against real docker: %v", err)
	}

	t.Cleanup(func() {
		// WithoutCancel: the test context is already done by the time cleanup
		// runs, and a cleanup that cannot run leaves a container behind.
		if _, err := p.Destroy(context.WithoutCancel(t.Context()), inst.ID); err != nil {
			t.Logf("cleanup: %v", err)
		}
	})

	// The credential reached the container, and reached it as an env var rather
	// than as part of a command line.
	out, err := exec.CommandContext(t.Context(),
		"docker", "inspect", "--format", "{{.Config.Env}}", inst.ID).Output()
	if err != nil {
		t.Fatalf("docker inspect: %v", err)
	}

	if !strings.Contains(string(out), jitEnvVar) {
		t.Errorf("the container has no %s; the runner would register nothing:\n%s", jitEnvVar, out)
	}

	// And the label is on it, which is what makes orphan cleanup possible.
	label, err := exec.CommandContext(t.Context(), "docker", "inspect", "--format",
		"{{index .Config.Labels \""+ownerLabel+"\"}}", inst.ID).Output()
	if err != nil {
		t.Fatalf("docker inspect labels: %v", err)
	}

	if strings.TrimSpace(string(label)) != "billet-selftest" {
		t.Errorf("owner label is %q; orphans could not be found after a crash", label)
	}

	if _, err := p.Destroy(t.Context(), inst.ID); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	// Gone, and destroying again is still success.
	if _, err := p.Destroy(t.Context(), inst.ID); err != nil {
		t.Errorf("second Destroy reported an error: %v", err)
	}
}

// Find and List against real docker, because both rest on assumptions about
// how the CLI behaves that no stub can check.
//
// The one that matters: `--filter name=X` is a SUBSTRING match, not an exact
// one. Measured, not assumed — a lookup for `billet-abc` really does return
// `billet-abcdef` too, which is why Find compares names exactly afterwards. Get
// that wrong and reconciliation destroys a container belonging to another lease
// whose id happens to start with the same characters.
func TestRealDockerFindAndList(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	owner := fmt.Sprintf("billet-findtest-%d", os.Getpid())
	p := New(owner)

	// Two names where one is a prefix of the other. This is the whole point.
	short := fmt.Sprintf("billet-%dabc", os.Getpid())
	long := short + "def"

	for _, name := range []string{short, long} {
		t.Cleanup(func() {
			//nolint:errcheck // best-effort
			_ = exec.CommandContext(context.WithoutCancel(t.Context()),
				"docker", "rm", "-f", name).Run()
		})

		if _, err := p.Launch(t.Context(), provider.Spec{
			Name:      name,
			Image:     "busybox:latest",
			Command:   []string{"sleep", "300"},
			VCPU:      1,
			Memory:    256 * config.MiB,
			Trust:     provider.TrustTrusted,
			JITConfig: "not-a-real-registration",
		}); err != nil {
			t.Fatalf("Launch %s: %v", name, err)
		}
	}

	inst, found, err := p.Find(t.Context(), short)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}

	if !found {
		t.Fatal("Find missed a container that is running")
	}

	if inst.Name != short {
		t.Errorf("Find(%q) returned %q — the substring filter was not narrowed to an exact match",
			short, inst.Name)
	}

	// A name nothing carries. Must be a clean miss rather than an error or a
	// near-match: the caller's next move on a hit is to destroy.
	if _, found, err := p.Find(t.Context(), short+"-nonexistent"); err != nil {
		t.Fatalf("Find for an absent name: %v", err)
	} else if found {
		t.Error("Find claimed to have found a container that does not exist")
	}

	// A DECOY, carrying a DIFFERENT owner label. Without one this assertion
	// passes on an otherwise-empty daemon even if the owner filter is deleted
	// entirely — which is the difference between testing the filter and testing
	// that the developer had no other containers running.
	decoy := fmt.Sprintf("billet-decoy-%d", os.Getpid())
	other := New(owner + "-someone-else")

	t.Cleanup(func() {
		//nolint:errcheck // best-effort
		_ = exec.CommandContext(context.WithoutCancel(t.Context()),
			"docker", "rm", "-f", decoy).Run()
	})

	if _, err := other.Launch(t.Context(), provider.Spec{
		Name:      decoy,
		Image:     "busybox:latest",
		Command:   []string{"sleep", "300"},
		VCPU:      1,
		Memory:    256 * config.MiB,
		Trust:     provider.TrustTrusted,
		JITConfig: "not-a-real-registration",
	}); err != nil {
		t.Fatalf("Launch the decoy: %v", err)
	}

	// Find must not see it either, even though its name starts with billet-.
	if _, found, err := p.Find(t.Context(), decoy); err != nil {
		t.Fatalf("Find the decoy: %v", err)
	} else if found {
		t.Error("Find returned a container belonging to another billet deployment")
	}

	// List sees both of ours, and only ours.
	all, err := p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(all) != 2 {
		t.Fatalf("List returned %d containers, want the 2 this deployment started "+
			"(a third exists under a different owner label): %v", len(all), all)
	}

	for _, got := range all {
		if got.Name != short && got.Name != long {
			t.Errorf("List returned %q, which this test did not start", got.Name)
		}

		if got.ID == "" {
			t.Errorf("List returned %q with no id, so nothing can be destroyed by it", got.Name)
		}
	}
}

// A stopped container still holds its name and its disk, and still blocks a
// relaunch under that name — so reconciliation has to be able to see it. `docker
// ps` without --all does not, which is the mistake this guards.
func TestRealDockerListSeesStoppedContainers(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	owner := fmt.Sprintf("billet-stoptest-%d", os.Getpid())
	p := New(owner)
	name := fmt.Sprintf("billet-stopped-%d", os.Getpid())

	t.Cleanup(func() {
		//nolint:errcheck // best-effort
		_ = exec.CommandContext(context.WithoutCancel(t.Context()),
			"docker", "rm", "-f", name).Run()
	})

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name:      name,
		Image:     "busybox:latest",
		Command:   []string{"sleep", "300"},
		VCPU:      1,
		Memory:    256 * config.MiB,
		Trust:     provider.TrustTrusted,
		JITConfig: "not-a-real-registration",
	}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := exec.CommandContext(t.Context(), "docker", "stop", "-t", "0", name).Run(); err != nil {
		t.Fatalf("stop the container: %v", err)
	}

	all, err := p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(all) != 1 {
		t.Fatalf("List returned %d containers, want the 1 stopped one: %v", len(all), all)
	}
}

// A REAL CONTAINER'S OWN eth0 IS READ FROM THE HOST, through the target the
// provider makes and the reader the sampler uses, without entering its
// namespace; and it is that container's eth0, counted from inside. The
// container pings its gateway with 1000-byte payloads first, so its eth0 has
// sent and received bytes no idle interface (and no loopback) has, and the
// host's reading must fall between two the container takes of its own eth0,
// one just before and one just after, on all four counters. Linux only, since
// the host's /proc is what is read.
func TestRealDockerContainerNetworkIsMeasured(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if runtime.GOOS != "linux" {
		t.Skip("the host's /proc is read, and only Linux has one with the container in it")
	}

	p := New("billet-selftest")
	name := fmt.Sprintf("billet-nettest-%d", os.Getpid())
	t.Cleanup(func() {
		//nolint:errcheck // best-effort sweep of a leftover from an earlier crash
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "rm", "-f", name).Run()
	})

	inst, err := p.Launch(t.Context(), provider.Spec{
		Name: name, Image: "busybox:latest", Command: []string{"sleep", "300"},
		VCPU: 1, Memory: 256 * config.MiB, Trust: provider.TrustTrusted,
		JITConfig: "not-a-real-registration",
	})
	if err != nil {
		t.Fatalf("Launch against real docker: %v", err)
	}

	gateway, err := exec.CommandContext(t.Context(), "docker", "inspect", "--format",
		"{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}", inst.ID).Output()
	if err != nil || strings.TrimSpace(string(gateway)) == "" {
		t.Fatalf("the container's gateway: %q, %v", gateway, err)
	}
	if out, err := exec.CommandContext(t.Context(), "docker", "exec", inst.ID, "ping", "-c", "5", "-s", "1000",
		strings.TrimSpace(string(gateway))).CombinedOutput(); err != nil {
		t.Fatalf("ping the gateway from the container: %v\n%s", err, out)
	}

	inside := func() [4]int64 {
		t.Helper()

		out, err := exec.CommandContext(t.Context(), "docker", "exec", inst.ID, "cat", "/proc/net/dev").Output()
		if err != nil {
			t.Fatalf("read eth0 inside the container: %v", err)
		}
		for line := range strings.SplitSeq(string(out), "\n") {
			iface, counters, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(iface) != "eth0" {
				continue
			}
			fields := strings.Fields(counters)
			var v [4]int64
			for i, field := range []int{0, 8, 1, 9} {
				if v[i], err = strconv.ParseInt(fields[field], 10, 64); err != nil {
					t.Fatalf("eth0 inside the container: %v", err)
				}
			}

			return v
		}
		t.Fatalf("the container has no eth0:\n%s", out)

		return [4]int64{}
	}

	before := inside()
	// AS AN ADOPTION ASKS IT, by the id a listing gives.
	found, ok, err := p.Find(t.Context(), inst.Name)
	if err != nil || !ok {
		t.Fatalf("Find = %v, %v", ok, err)
	}
	target, err := p.UsageTarget(t.Context(), found.ID)
	if err != nil {
		t.Fatalf("UsageTarget: %v", err)
	}
	s := usage.Reader{Root: "/"}.Read(usage.Target{CgroupDir: target.CgroupDir, PID: target.PID,
		PIDStart: target.PIDStart, NetDevice: target.NetDevice, NetNamespace: target.NetNamespace})
	after := inside()

	if !s.NetOK || !s.CPUOK {
		t.Fatalf("a live container read net %v cpu %v, want both measured (target %+v)", s.NetOK, s.CPUOK, target)
	}
	host := [4]int64{s.NetRx, s.NetTx, s.NetRxPackets, s.NetTxPackets}
	for i, counter := range []string{"rx bytes", "tx bytes", "rx packets", "tx packets"} {
		if host[i] < before[i] || host[i] > after[i] {
			t.Errorf("%s read %d from the host, outside the container's own %d..%d", counter, host[i], before[i], after[i])
		}
	}
	if s.NetTx < 5*1000 || s.NetRx < 5*1000 {
		t.Errorf("rx %d tx %d after five 1000-byte pings each way; not the interface that carried them", s.NetRx, s.NetTx)
	}
}

// A RENAMED CONTAINER IS STILL FOUND BY ITS ID, and another that takes its old name is not it.
func TestRealDockerFindsARenamedContainerByItsID(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	p := New(fmt.Sprintf("billet-idtest-%d", os.Getpid()))
	name := fmt.Sprintf("billet-id-%d", os.Getpid())
	renamed := name + "-by-hand"

	start := func() *provider.Instance {
		inst, err := p.Launch(t.Context(), provider.Spec{
			Name: name, Image: "busybox:latest", Command: []string{"sleep", "300"}, VCPU: 1, Memory: 256 * config.MiB,
			Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration",
		})
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}

		t.Cleanup(func() {
			//nolint:errcheck // best-effort
			_ = exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "rm", "-f", inst.ID).Run()
		})

		return inst
	}

	first := start()
	if out, err := exec.CommandContext(t.Context(), "docker", "rename", name, renamed).CombinedOutput(); err != nil {
		t.Fatalf("docker rename: %v: %s", err, out)
	}

	// BY ITS OLD NAME IT CANNOT BE TOLD, as a process that never saw its id asks.
	if _, found, err := p.Find(t.Context(), name); err == nil || found || !strings.Contains(err.Error(), renamed) {
		t.Errorf("Find of the old name = %v, %v, want that it cannot be told, by the name it has now", found, err)
	}

	second := start()

	if out, err := exec.CommandContext(t.Context(), "docker", "run", "--detach", "--name", name+"-linker",
		"--link", name+":x", "busybox:latest", "sleep", "300").CombinedOutput(); err != nil {
		t.Fatalf("docker run --link: %v: %s", err, out)
	}

	t.Cleanup(func() {
		//nolint:errcheck // best-effort
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "rm", "-f", name+"-linker").Run()
	})

	if inst, found, err := p.Find(t.Context(), name); err != nil || !found || inst.ID != second.ID || inst.Name != name {
		t.Errorf("Find of a container that another links to = %+v, %v, %v, want it under its own name", inst, found, err)
	}

	for id, want := range map[string]string{first.ID: renamed, second.ID: name} {
		if inst, found, err := p.FindMachine(t.Context(), id); err != nil || !found || inst.ID != id || inst.Name != want {
			t.Errorf("FindMachine = %+v, %v, %v, want it as %s", inst, found, err, want)
		}
	}

	if _, err := p.Destroy(t.Context(), first.ID); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if _, found, err := p.FindMachine(t.Context(), first.ID); err != nil || found {
		t.Errorf("FindMachine after its stop = %v, %v, want that it is not there", found, err)
	}

	if _, err := p.Destroy(t.Context(), second.ID); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if _, found, err := p.Find(t.Context(), name); err != nil || found {
		t.Errorf("Find once both are gone = %v, %v, want that it is not there", found, err)
	}
}

// A CONTAINER OF AN OLDER BILLET HAS NO LABEL OF ITS NAME, and is this node's all the same: listed, found and stopped by
// its name and its id. Only once it is renamed does its old name find nothing, as it always did.
func TestRealDockerFindsAContainerStartedWithoutTheNameLabel(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}

	owner := fmt.Sprintf("billet-oldtest-%d", os.Getpid())
	p := New(owner)
	name := fmt.Sprintf("billet-old-%d", os.Getpid())

	// AS AN OLDER BILLET STARTS ONE.
	out, err := exec.CommandContext(t.Context(), "docker", "run", "--detach", "--name", name,
		"--label", ownerLabel+"="+owner, "busybox:latest", "sleep", "300").Output()
	if err != nil {
		t.Fatalf("docker run: %v", err)
	}

	id := strings.TrimSpace(string(out))

	t.Cleanup(func() {
		//nolint:errcheck // best-effort
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "docker", "rm", "-f", id).Run()
	})

	listed, err := p.List(t.Context())
	if err != nil || len(listed) != 1 || listed[0].ID != id || listed[0].Name != name || !listed[0].Running {
		t.Errorf("List = %+v, %v, want the container, running", listed, err)
	}

	if inst, found, err := p.Find(t.Context(), name); err != nil || !found || inst.ID != id {
		t.Errorf("Find = %+v, %v, %v, want the container", inst, found, err)
	}

	if inst, found, err := p.FindMachine(t.Context(), id); err != nil || !found || inst.Name != name {
		t.Errorf("FindMachine = %+v, %v, %v, want the container", inst, found, err)
	}

	if out, err := exec.CommandContext(t.Context(), "docker", "rename", name, name+"-by-hand").CombinedOutput(); err != nil {
		t.Fatalf("docker rename: %v: %s", err, out)
	}

	if _, found, err := p.Find(t.Context(), name); err != nil || found {
		t.Errorf("Find of its old name = %v, %v, want nothing, as before the label", found, err)
	}

	if stopped, err := p.Destroy(t.Context(), id); err != nil || stopped != provider.TeardownStopped {
		t.Errorf("Destroy = %v, %v, want it stopped", stopped, err)
	}
}
