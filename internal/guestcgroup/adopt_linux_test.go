//go:build linux

package guestcgroup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// asAdopter makes the test binary an engine started by systemd, which adopts its unit's cgroup, and
// asBusyAdopter one that first moves a process of its own into its unit's cgroup.
// asNestedAdopter moves itself into an engine subgroup of a unit systemd delegated nothing, and
// asForgedAdopter marks that unit's cgroup as systemd never does.
const (
	asAdopter       = "BILLET_GUESTCGROUP_ADOPTER"
	asBusyAdopter   = "BILLET_GUESTCGROUP_BUSY_ADOPTER"
	asNestedAdopter = "BILLET_GUESTCGROUP_NESTED_ADOPTER"
	asForgedAdopter = "BILLET_GUESTCGROUP_FORGED_ADOPTER"
	// asUnboundAdopter adopts with no limits at all, which only a delegation found may judge.
	asUnboundAdopter = "BILLET_GUESTCGROUP_UNBOUND_ADOPTER"
)

// adoptLimits are the adopter's: a launch of 20 processes, the engine 64 more.
var adoptLimits = Limits{Pids: 20, MemoryBytes: 256 << 20, EnginePids: 64, EngineMemoryBytes: 64 << 20}

// adopter is the test binary as an engine its unit started: it adopts its unit's cgroup and prints
// what became of it, then makes a launch, starts a fork loop into it that reaches the launches'
// pids.max, ends it whole and removes it.
func adopter() {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		fmt.Println("read cgroup:", err)

		return
	}

	// A PROCESS IN THE UNIT'S OWN CGROUP, beside the engine's subgroup, where none may be.
	if os.Getenv(asBusyAdopter) != "" {
		sleeper := exec.CommandContext(context.Background(), "sleep", "30")
		if err := sleeper.Start(); err != nil {
			fmt.Println("start a sleeper:", err)

			return
		}

		defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }() //nolint:errcheck // the sleeper ends with the test

		own := strings.TrimPrefix(strings.TrimSpace(string(raw)), "0::")
		if err := write(filepath.Join(mount, filepath.Dir(own), "cgroup.procs"),
			fmt.Sprint(sleeper.Process.Pid)); err != nil {
			fmt.Println("move the sleeper:", err)

			return
		}
	}

	// AN ENGINE SUBGROUP OF A UNIT SYSTEMD DELEGATED NOTHING: the name alone is no delegation. Root
	// makes it and moves the engine there, and with asForgedAdopter marks the unit's cgroup with a
	// value systemd never writes.
	if os.Getenv(asNestedAdopter) != "" || os.Getenv(asForgedAdopter) != "" {
		unit := filepath.Join(mount, strings.TrimPrefix(strings.TrimSpace(string(raw)), "0::"))
		if err := os.Mkdir(filepath.Join(unit, EngineLeaf), 0o755); err != nil {
			fmt.Println("make the subgroup:", err)

			return
		}

		if err := write(filepath.Join(unit, EngineLeaf, "cgroup.procs"), "0"); err != nil {
			fmt.Println("move into the subgroup:", err)

			return
		}

		if os.Getenv(asForgedAdopter) != "" {
			if err := unix.Setxattr(unit, delegateMarker, []byte("yes"), 0); err != nil {
				fmt.Println("mark the unit:", err)

				return
			}
		}

		if raw, err = os.ReadFile("/proc/self/cgroup"); err != nil {
			fmt.Println("read cgroup again:", err)

			return
		}
	}

	lim := adoptLimits
	if os.Getenv(asUnboundAdopter) != "" {
		lim = Limits{}
	}

	subtree, err := Adopt(mount, string(raw), lim)

	switch {
	case errors.Is(err, ErrNotDelegated):
		fmt.Println("adopt: not delegated")

		return
	case errors.Is(err, ErrNotDelegable):
		fmt.Println("adopt: not delegable")

		return
	case err != nil:
		fmt.Println("adopt:", err)

		return
	}

	fmt.Println("adopt: ok", strings.TrimPrefix(subtree, mount))

	limits := func(when string) {
		for _, f := range []string{"cgroup.subtree_control", "pids.max", "memory.max", "memory.swap.max",
			Launches + "/cgroup.subtree_control", Launches + "/pids.max", Launches + "/memory.max"} {
			v, err := os.ReadFile(filepath.Join(subtree, f))
			fmt.Printf("%s%s: %s %s\n", when, f, strings.TrimSpace(string(v)), errText(err))
		}
	}

	limits("")

	// THE ENGINE IS IN ITS LEAF, moved there from the subgroup systemd started it in.
	if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		fmt.Println("engine cgroup:", strings.TrimPrefix(strings.TrimSpace(string(raw)), "0::"))
	}

	// SYSTEMD PUTS ITS UNIT'S OWN LIMITS BACK, AND LEAVES THE SUBTREE'S: a set-property on the unit
	// re-applies its own.
	unit := filepath.Base(filepath.Dir(subtree))
	if out, err := exec.CommandContext(context.Background(), "systemctl", "set-property", "--runtime", unit,
		"TasksMax=1000").CombinedOutput(); err != nil {
		fmt.Printf("set-property: %v %s\n", err, out)
	}

	limits("after set-property: ")

	v, err := os.ReadFile(filepath.Join(filepath.Dir(subtree), "pids.max"))
	fmt.Printf("the unit's pids.max after set-property: %s %s\n", strings.TrimSpace(string(v)), errText(err))

	l, err := NewLaunch(subtree, "launch-1")
	fmt.Println("new launch:", errText(err))

	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	loop := exec.CommandContext(ctx, "/bin/sh", "-c", "while :; do sleep 100 & done")
	loop.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: l.FD(), Setsid: true}
	fmt.Println("start into the launch:", errText(loop.Start()))

	time.Sleep(time.Second)

	raw, err = os.ReadFile(filepath.Join(subtree, Launches, "pids.events"))
	fmt.Println("limit reached:", err == nil && strings.HasPrefix(string(raw), "max ") &&
		!strings.HasPrefix(string(raw), "max 0\n"))

	fmt.Println("end:", errText(l.End(ctx)))
	_ = loop.Wait() //nolint:errcheck // the loop was killed; its status is the kill's

	populated, err := l.Populated()
	fmt.Println("populated after end:", populated, errText(err))
	fmt.Println("remove:", errText(l.Remove()))
}

// THE ENGINE ADOPTS ITS UNIT'S DELEGATION, AND ONLY THAT (#2156): run by systemd as a transient
// unit, the test binary adopts the cgroup systemd delegated with the engine in its own subgroup,
// laying out its subtree below the unit with the launches' limits and the subtree's each read
// back and moving itself into its leaf there, the limits outliving systemd's re-applying its
// unit's own, and a launch in it reaches its pids.max and is ended and removed whole; a unit delegated with no subgroup, or holding a process
// beside it, is refused, never taken for none; and a unit systemd delegated nothing keeps its sweep.
func TestAnEngineAdoptsItsUnitsDelegation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which starts a transient unit")
	}

	if _, err := exec.LookPath("systemd-run"); err != nil {
		t.Skip("no systemd-run here")
	}

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	run := func(env string, props ...string) string {
		t.Helper()

		args := []string{"--quiet", "--wait", "--pipe", "--collect", "-u", uniqueName("billet-adopt-"),
			"--setenv=" + asAdopter + "=1"}
		if env != "" {
			args = append(args, "--setenv="+env+"=1")
		}
		for _, p := range props {
			args = append(args, "-p", p)
		}

		out, err := exec.CommandContext(t.Context(), "systemd-run", append(args, bin, "-test.run=^$")...).
			CombinedOutput()
		if err != nil {
			t.Fatalf("systemd-run %v: %v\n%s", props, err, out)
		}

		return string(out)
	}

	out := run("", "Delegate=yes", "DelegateSubgroup="+EngineLeaf)
	t.Logf("delegated with its subgroup:\n%s", out)

	for _, want := range []string{
		"adopt: ok /system.slice/billet-adopt-",
		".service/" + AdoptedSubtree + "\n",
		// EACH AS IT WAS LAID OUT, a line of its own, apart from what follows a set-property.
		"\ncgroup.subtree_control: memory pids ok",
		"\npids.max: 84 ok",
		fmt.Sprintf("\nmemory.max: %d ok", adoptLimits.MemoryBytes+adoptLimits.EngineMemoryBytes),
		"\nmemory.swap.max: 0 ok",
		"\n" + Launches + "/cgroup.subtree_control: memory pids ok",
		"\n" + Launches + "/pids.max: 20 ok",
		fmt.Sprintf("\n%s/memory.max: %d ok", Launches, adoptLimits.MemoryBytes),
		"/" + AdoptedSubtree + "/" + EngineLeaf + "\n",
		// THE SUBTREE'S LIMITS OUTLIVE SYSTEMD'S RE-APPLYING ITS UNIT'S, which it did.
		"after set-property: pids.max: 84 ok",
		fmt.Sprintf("after set-property: memory.max: %d ok", adoptLimits.MemoryBytes+adoptLimits.EngineMemoryBytes),
		"after set-property: memory.swap.max: 0 ok",
		"after set-property: " + Launches + "/pids.max: 20 ok",
		"the unit's pids.max after set-property: 1000 ok",
		"new launch: ok",
		"start into the launch: ok",
		"limit reached: true",
		"end: ok",
		"populated after end: false ok",
		"remove: ok",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("a unit delegated with its subgroup did not say %q", want)
		}
	}

	if out := run("", "Delegate=yes"); !strings.Contains(out, "adopt: not delegable") {
		t.Errorf("a unit delegated with no subgroup answered:\n%s\nwant refused", out)
	}

	// A PROCESS IN THE UNIT'S OWN CGROUP refuses it: no controller is enabled where one runs.
	if out := run(asBusyAdopter, "Delegate=yes", "DelegateSubgroup="+EngineLeaf); !strings.Contains(out,
		"adopt: not delegable") {
		t.Errorf("a unit holding a process beside its subgroup answered:\n%s\nwant refused", out)
	}

	// A SUBGROUP NAMED FOR THE ENGINE in a unit systemd delegated nothing is no delegation, and one
	// whose unit is marked with a value systemd never writes is refused.
	if out := run(asNestedAdopter); !strings.Contains(out, "adopt: not delegated") {
		t.Errorf("an engine subgroup of an undelegated unit answered:\n%s\nwant not delegated", out)
	}

	if out := run(asForgedAdopter); !strings.Contains(out, "adopt: not delegable") {
		t.Errorf("an engine subgroup of a unit marked as systemd never does answered:\n%s\nwant refused", out)
	}

	// LIMITS ARE JUDGED ONLY ONCE A DELEGATION IS FOUND: none at all keep an undelegated engine's
	// sweep, and refuse a delegated one.
	if out := run(asUnboundAdopter); !strings.Contains(out, "adopt: not delegated") {
		t.Errorf("an undelegated unit with no limits answered:\n%s\nwant not delegated", out)
	}

	if out := run(asUnboundAdopter, "Delegate=yes", "DelegateSubgroup="+EngineLeaf); !strings.Contains(out,
		"adopt: not delegable") {
		t.Errorf("a delegated unit with no limits answered:\n%s\nwant refused", out)
	}

	if out := run(""); !strings.Contains(out, "adopt: not delegated") {
		t.Errorf("a unit delegated nothing answered:\n%s\nwant not delegated", out)
	}
}

// WHAT IS NO DELEGATION KEEPS THE SWEEP, AND WHAT CANNOT BE READ REFUSES (#2156): a mount that is
// not cgroup v2 and a host on cgroup v1 alone are no delegation; a cgroup path that is not one is
// refused, never taken for none.
func TestWhatIsNoDelegationIsSaidApartFromWhatCannotBeRead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for name, c := range map[string]struct {
		mount, self string
		want        error
	}{
		"not a cgroup v2 mount": {dir, "0::/system.slice/a.service/engine\n", ErrNotDelegated},
		"cgroup v1 alone":       {dir, "12:pids:/x\n", ErrNotDelegated},
		"a path that is none":   {dir, "0::a/engine\n", ErrNotDelegable},
		"two paths":             {dir, "0::/a/engine\n0::/b/engine\n", ErrNotDelegable},
		"a mount not there":     {filepath.Join(dir, "gone"), "0::/a/engine\n", ErrNotDelegable},
	} {
		if _, err := Adopt(c.mount, c.self, adoptLimits); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}
