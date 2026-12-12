package guest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// asReaperEnv, set, makes this test binary PID 1 of its own pid namespace running the agent's
// reaper beside a process it started itself.
const asReaperEnv = "BILLET_TEST_MICROVM_REAPER"

// runReaperStandIn starts a process of its own that ends with status 7 a moment later, and another
// that leaves an orphan and ends at once; reaps as the agent does for a while; then says how many
// orphans it reaped, the status its own process's wait answered, and the zombies left.
func runReaperStandIn() int {
	// ITS OWN /proc, as a MicroVM's agent has: the reaper reads processes as its namespace numbers
	// them.
	for _, m := range []struct {
		src, at, fstype string
		flags           uintptr
	}{
		{"", "/", "", unix.MS_REC | unix.MS_PRIVATE},
		{"proc", "/proc", "proc", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC},
	} {
		if err := unix.Mount(m.src, m.at, m.fstype, m.flags, ""); err != nil {
			fmt.Println("mount", m.at+":", err)

			return 2
		}
	}

	if err := holdNoFile(agentNoFile); err != nil {
		fmt.Println("limit:", err)

		return 2
	}

	procs := &procSet{}

	// A REAPER SPINNING while many children end at once: none is taken for an orphan, so every
	// one's own wait answers its status. (That none is taken before its start records it, in the
	// microseconds between the fork and the record, is held by construction, the start holding the
	// reaper's lock across both, rather than reached here.)
	spin, stopSpin := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(spin)

		for {
			select {
			case <-stopSpin:
				return
			default:
				_, _ = procs.reap() //nolint:errcheck // the waits below are the check
			}
		}
	}()

	lost := 0

	for range 100 {
		quick := exec.Command("/bin/true") //nolint:noctx // the stand-in's own short process
		if err := procs.start(quick); err != nil {
			fmt.Println("start:", err)

			return 2
		}

		if err := procs.wait(quick); err != nil {
			lost++
		}
	}

	close(stopSpin)
	<-spin

	fmt.Println("quick children lost:", lost)

	//nolint:noctx // the stand-in's own short processes
	owned := exec.Command("/bin/sh", "-c", "sleep 0.5; exit 7")
	//nolint:noctx // as above
	maker := exec.Command("/bin/sh", "-c", "(sleep 0.2; exit 0) & exit 0")

	for _, c := range []*exec.Cmd{owned, maker} {
		if err := procs.start(c); err != nil {
			fmt.Println("start:", err)

			return 2
		}
	}

	_ = procs.wait(maker) //nolint:errcheck // its status is not the test's

	// WHAT EVERY PROCESS IT STARTS INHERITS: the descriptors' limit it holds.
	limits, _ := os.ReadFile(fmt.Sprintf("/proc/%d/limits", owned.Process.Pid)) //nolint:errcheck // an unread one fails the check
	for _, line := range strings.Split(string(limits), "\n") {
		if strings.HasPrefix(line, "Max open files") {
			fmt.Println("child's open files:", strings.Join(strings.Fields(line)[3:5], " "))
		}
	}

	reaped := 0

	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		n, err := procs.reap()
		if err != nil {
			fmt.Println("reap:", err)

			return 2
		}

		reaped += n

		time.Sleep(50 * time.Millisecond)
	}

	status := -1

	err := procs.wait(owned)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		status = exit.ExitCode()
	} else if err != nil {
		fmt.Println("owned wait:", err)

		return 2
	}

	zombies := 0

	entries, _ := os.ReadDir("/proc") //nolint:errcheck // an unread /proc counts no zombie, failing the test
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}

		raw, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}

		if state, ppid, ok := parseStat(raw); ok && state == 'Z' && ppid == os.Getpid() {
			zombies++
		}
	}

	fmt.Printf("reaped: %d\nowned status: %d\nzombies left: %d\n", reaped, status, zombies)

	return 0
}

// THE AGENT, AS PID 1, REAPS THE ORPHANS THE KERNEL HANDS IT AND NEVER A PROCESS IT STARTED: as
// root, this binary runs as PID 1 of its own pid namespace; an orphan left by a process it
// started is reaped, and a process it started itself is left to its own wait, which answers its
// status.
func TestTheAgentAsPID1ReapsOrphansAndNeverItsOwn(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which makes the pid namespace")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), self)
	cmd.Env = []string{asReaperEnv + "=1", "PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the stand-in: %v\n%s", err, out)
	}

	said := map[string]string{}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, ": ")
		said[k] = v
	}

	for key, want := range map[string]string{
		"reaped": "1", "owned status": "7", "zombies left": "0", "quick children lost": "0", "child's open files": "65536 65536",
	} {
		if said[key] != want {
			t.Errorf("%s: %q, want %q\n%s", key, said[key], want, out)
		}
	}
}
