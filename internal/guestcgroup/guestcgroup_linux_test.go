//go:build linux

package guestcgroup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The engine's account in the root test, and the variable that makes the test binary the engine.
const (
	engineUID, engineGID = 65530, 65529
	asEngine             = "BILLET_GUESTCGROUP_ENGINE"
)

func TestMain(m *testing.M) {
	if dir := os.Getenv(asEngine); dir != "" {
		engine(dir)
		os.Exit(0)
	}

	os.Exit(m.Run())
}

func errText(err error) string {
	if err == nil {
		return "ok"
	}

	if errors.Is(err, os.ErrPermission) {
		return "permission denied"
	}

	return err.Error()
}

// engine is the test binary as the engine, in its leaf: it makes a launch, starts a fork loop
// into it, and prints what it found and could do.
func engine(subtree string) {
	l, err := NewLaunch(subtree, "launch-1")
	fmt.Println("new launch:", errText(err))

	if err != nil {
		return
	}

	loop := exec.Command("/bin/sh", "-c", "while :; do sleep 100 & done")
	loop.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: l.FD(), Setsid: true}
	fmt.Println("start into the launch:", errText(loop.Start()))

	time.Sleep(time.Second)

	populated, err := l.Populated()
	fmt.Println("populated while running:", populated, errText(err))

	// THE LIMIT IS THE LAUNCHES', so its events are counted there, not in the leaf.
	events, _ := os.ReadFile(filepath.Join(subtree, Launches, "pids.events"))
	fmt.Println("pids.events:", strings.Join(strings.Fields(string(events)), " "))

	// WHAT THE ENGINE MUST NOT CHANGE.
	for name, path := range map[string]string{
		"write launches pids.max":        filepath.Join(subtree, Launches, "pids.max"),
		"write launches memory.max":      filepath.Join(subtree, Launches, "memory.max"),
		"write subtree subtree_control":  filepath.Join(subtree, "cgroup.subtree_control"),
		"write launches subtree_control": filepath.Join(subtree, Launches, "cgroup.subtree_control"),
	} {
		fmt.Println(name+":", errText(write(path, "max")))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	fmt.Println("end:", errText(l.End(ctx)))
	_ = loop.Wait()

	populated, err = l.Populated()
	fmt.Println("populated after end:", populated, errText(err))
	fmt.Println("remove:", errText(l.Remove()))
}

// THE AGENT DELEGATES, THE ENGINE LAUNCHES AND ENDS: as root, a subtree is delegated with its
// launches limited; the test binary, started as an unprivileged engine into its leaf, makes a
// launch's leaf, starts a fork loop into it, which reaches the launches' pids.max, ends it whole
// and removes the leaf; and it can change neither the launches' limits nor any subtree_control.
func TestTheAgentDelegatesAndTheEngineEndsALaunchWhole(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which delegates the subtree")
	}

	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	name := "billet-test-" + hex.EncodeToString(suffix[:])

	dir, err := Delegate("/sys/fs/cgroup", name, engineUID, engineGID, Limits{Pids: 20, MemoryBytes: 256 << 20})
	if err != nil {
		t.Fatal(err)
	}

	// WHATEVER THE TEST LEFT RUNNING IS KILLED, then the subtree removed.
	t.Cleanup(func() {
		_ = write(filepath.Join(dir, Launches, "launch-1", "cgroup.kill"), "1")
		time.Sleep(200 * time.Millisecond)

		for _, d := range []string{filepath.Join(dir, Launches, "launch-1"), filepath.Join(dir, Launches),
			filepath.Join(dir, EngineLeaf), dir} {
			_ = os.Remove(d)
		}
	})

	if _, err := Delegate("/sys/fs/cgroup", name, engineUID, engineGID, Limits{Pids: 20, MemoryBytes: 1}); !errors.Is(err, ErrNotDelegable) {
		t.Errorf("a subtree already there was delegated again: %v", err)
	}

	leaf, err := os.Open(filepath.Join(dir, EngineLeaf))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = leaf.Close() }()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// THE TEST BINARY AS THE ENGINE: copied where its account can run it.
	copied := filepath.Join(t.TempDir(), "engine")
	for _, d := range []string{filepath.Dir(copied), filepath.Dir(filepath.Dir(copied))} {
		_ = os.Chmod(d, 0o755)
	}

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(copied, data, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), copied)
	cmd.Env = []string{asEngine + "=" + dir}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: engineUID, Gid: engineGID, Groups: []uint32{}},
		UseCgroupFD: true, CgroupFD: int(leaf.Fd())}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the engine: %v\n%s", err, out)
	}

	got := map[string]string{}

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, ": ")
		got[k] = v
	}

	for key, want := range map[string]string{
		"new launch": "ok", "start into the launch": "ok", "populated while running": "true ok",
		"write launches pids.max": "permission denied", "write launches memory.max": "permission denied",
		"write subtree subtree_control": "permission denied", "write launches subtree_control": "permission denied",
		"end": "ok", "populated after end": "false ok", "remove": "ok",
	} {
		if got[key] != want {
			t.Errorf("%s: %q, want %q\n%s", key, got[key], want, out)
		}
	}

	// THE LIMIT REACHED: the fork loop met the launches' pids.max.
	if events := got["pids.events"]; !strings.HasPrefix(events, "max ") || events == "max 0" {
		t.Errorf("pids.events %q, want the launches' limit reached", events)
	}

	if max := strings.TrimSpace(readFile(t, filepath.Join(dir, Launches, "pids.max"))); max != strconv.Itoa(20) {
		t.Errorf("the launches' pids.max is %q", max)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// A SUBTREE IS DELEGATED ONLY WITH ITS LIMITS AND ON CGROUP V2: no limits, a name that is a path,
// or a mount that is not cgroup v2 refuse before anything is made.
func TestASubtreeIsNotDelegatedWithoutItsLimits(t *testing.T) {
	t.Parallel()

	// A NAME OF ITS OWN, never made: a refusal comes before anything is.
	var suffix [4]byte
	_, _ = rand.Read(suffix[:])
	name := "billet-never-" + hex.EncodeToString(suffix[:])

	// A REFUSAL THAT MADE SOMETHING AFTER ALL is removed, whatever the test says of it.
	t.Cleanup(func() {
		for _, d := range []string{Launches, EngineLeaf, ""} {
			_ = os.Remove(filepath.Join("/sys/fs/cgroup", name, d))
		}
	})

	for why, c := range map[string]struct {
		mount, name string
		lim         Limits
		says        string
	}{
		"no pids limit":     {"/sys/fs/cgroup", name, Limits{MemoryBytes: 1}, "limits"},
		"no memory limit":   {"/sys/fs/cgroup", name, Limits{Pids: 1}, "limits"},
		"a path for a name": {"/sys/fs/cgroup", "../x", Limits{Pids: 1, MemoryBytes: 1}, "not a cgroup name"},
		"not cgroup v2":     {t.TempDir(), name, Limits{Pids: 1, MemoryBytes: 1}, "not a cgroup v2 mount"},
	} {
		_, err := Delegate(c.mount, c.name, 1, 1, c.lim)
		if !errors.Is(err, ErrNotDelegable) || !strings.Contains(fmt.Sprint(err), c.says) {
			t.Errorf("%s: %v, want ErrNotDelegable saying %q", why, err, c.says)
		}
	}

	if _, err := os.Stat(filepath.Join("/sys/fs/cgroup", name)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused delegation left %s: %v", name, err)
	}
}
