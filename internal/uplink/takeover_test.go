package uplink

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// handedOver is an interface a run shaped under this test's own record, and the nic
// that run read. StateFile is the package's, so its tests are not parallel.
func handedOver(t *testing.T) (*fakeLink, nic) {
	t.Helper()

	old, oldNet := StateFile, sysNet
	StateFile, sysNet = filepath.Join(t.TempDir(), "interface"), t.TempDir()
	t.Cleanup(func() { StateFile, sysNet = old, oldNet })

	for name, index := range map[string]string{"eno1": "7", "ifb-eno1": "9"} {
		if err := os.MkdirAll(filepath.Join(sysNet, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sysNet, name, "ifindex"), []byte(index+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	f, at := newFakeLink("eno1", "mq"), nic{iface: "eno1", index: "7"}

	if _, err := establish(t.Context(), slog.New(&records{}), at, 80, 90, f.run); err != nil {
		t.Fatalf("the first run's install: %v", err)
	}
	if f.root != "cake" || f.device != "cake" || !f.redirect {
		t.Fatalf("the first run left root %s, device %s, redirect %v", f.root, f.device, f.redirect)
	}

	f.ran = nil

	return f, at
}

// A RUN THAT FINDS ITS PREDECESSOR'S SHAPING WHOLE TAKES IT OVER, changing the rates
// in place and removing nothing, so the line is never unshaped between them (#2439).
func TestARunTakesOverTheShapingLeftInPlace(t *testing.T) {
	f, at := handedOver(t)
	logs := &records{}

	s, err := establish(t.Context(), slog.New(logs), at, 100, 200, f.run)
	if err != nil {
		t.Fatal(err)
	}

	changed := f.changed()
	if len(changed) != 2 || !strings.HasPrefix(changed[0], "tc qdisc change dev eno1 root cake bandwidth 100000kbit") ||
		!strings.HasPrefix(changed[1], "tc qdisc change dev ifb-eno1 root cake bandwidth 200000kbit") {
		t.Fatalf("taking over ran:\n%s\nwant only the two rates changed in place", strings.Join(changed, "\n"))
	}

	if logs.count("took over the shaping") != 1 {
		t.Error("the run did not say it took the shaping over")
	}

	// AND IT IS THIS RUN'S TO REMOVE, by the same record.
	if !s.Owned {
		t.Error("the shaping taken over is not the shaper's own")
	}
	if _, cleared, err := clearRecorded(t.Context(), f.run); err != nil || !cleared || f.root != "mq" || f.redirect || f.ifb {
		t.Fatalf("the clear after a takeover answered %v, %v and left root %s, redirect %v, device %v",
			cleared, err, f.root, f.redirect, f.ifb)
	}
}

// ANYTHING BUT THE WHOLE OF IT, UNDER THIS INTERFACE'S RECORD, IS INSTALLED AFRESH.
func TestShapingThatIsNotWholeIsInstalledAfresh(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, f *fakeLink){
		"no redirect":                  func(_ *testing.T, f *fakeLink) { f.redirect = false },
		"a redirect to another device": func(_ *testing.T, f *fakeLink) { f.target = "ifb-eno2" },
		"no CAKE on the device":        func(_ *testing.T, f *fakeLink) { f.device = "fq_codel" },
		"no device":                    func(_ *testing.T, f *fakeLink) { f.ingress, f.redirect, f.ifb = false, false, false },
		"the device down":              func(_ *testing.T, f *fakeLink) { f.down = true },
		"no ingress qdisc":             func(_ *testing.T, f *fakeLink) { f.ingress = false },
		"no CAKE on the root":          func(_ *testing.T, f *fakeLink) { f.root, f.handle = "mq", "0:" },
		"rates that would not change": func(_ *testing.T, f *fakeLink) {
			f.fail = "tc qdisc change dev eno1"
		},
		"a layout another release made": func(t *testing.T, _ *fakeLink) {
			t.Helper()

			if err := writeRecord(Record{Iface: "eno1", Index: "7", IFB: "ifb-eno1", Layout: "0"}); err != nil {
				t.Fatal(err)
			}
		},
		"a record with no index": func(t *testing.T, _ *fakeLink) {
			t.Helper()

			// As a release from before indexes wrote it.
			if err := os.WriteFile(StateFile, []byte("eno1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, at := handedOver(t)
			spoil(t, f)

			if _, err := establish(t.Context(), slog.New(&records{}), at, 100, 200, f.run); err != nil {
				t.Fatal(err)
			}

			if !slices.ContainsFunc(f.ran, func(line string) bool {
				return strings.HasPrefix(line, "tc qdisc replace dev eno1 root cake bandwidth 100000kbit")
			}) || f.root != "cake" || f.device != "cake" || !f.ingress || !f.redirect || !f.ifb {
				t.Fatalf("the run left root %s, device %s, ingress %v, redirect %v after:\n%s",
					f.root, f.device, f.ingress, f.redirect, strings.Join(f.ran, "\n"))
			}
		})
	}
}

// CAKE WITH NO RECORD IS NEVER TAKEN OVER: it is somebody else's.
func TestShapingWithNoRecordIsNotTakenOver(t *testing.T) {
	f, at := handedOver(t)
	if err := os.Remove(StateFile); err != nil {
		t.Fatal(err)
	}

	if _, err := establish(t.Context(), slog.New(&records{}), at, 100, 200, f.run); err == nil ||
		!strings.Contains(err.Error(), "which billet did not install") {
		t.Fatalf("shaping with no record answered %v, want a refusal", err)
	}
	// AND CLAIMS NOTHING: a record written here would hand it to the next clear.
	if _, recorded, err := ReadRecord(); err != nil || recorded {
		t.Errorf("a refused run left a record (%v, %v)", recorded, err)
	}
	if changed := f.changed(); len(changed) != 0 {
		t.Fatalf("a refused run changed the interface:\n%s", strings.Join(changed, "\n"))
	}
}

// THE SAME NAME IS NOT THE SAME INTERFACE: a record of another device that had it, or
// one where neither side knows its index, takes nothing over.
func TestARunThatCannotTellItsInterfaceTakesNothingOver(t *testing.T) {
	for name, tc := range map[string]struct{ record, index string }{
		"another device by its name": {"eno1 8 ifb-eno1 " + layout, "7"},
		"a device of another name":   {"eno1 7 ifb-eno0 " + layout, "7"},
		"no index on either side":    {"eno1  ifb-eno1 " + layout, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f, at := handedOver(t)
			if err := os.WriteFile(StateFile, []byte(tc.record+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			at.index = tc.index

			if _, took, err := adoptRecorded(t.Context(), at, 100, 200, f.run); took || err != nil {
				t.Fatalf("adopting answered %v, %v; want nothing taken over", took, err)
			}
			if changed := f.changed(); len(changed) != 0 {
				t.Fatalf("nothing was taken over, and the interface was changed:\n%s", strings.Join(changed, "\n"))
			}
		})
	}
}

// THE RECORD IS THERE BEFORE ANYTHING IS INSTALLED, so a crash's cleanup finds it.
func TestTheRecordIsWrittenBeforeTheInstall(t *testing.T) {
	f, at := handedOver(t)
	if _, _, err := clearRecorded(t.Context(), f.run); err != nil {
		t.Fatal(err)
	}

	installs := 0
	f.before = func(line string) {
		if !strings.HasPrefix(line, "tc qdisc replace") {
			return
		}

		installs++

		if _, recorded, err := ReadRecord(); err != nil || !recorded {
			t.Errorf("%q ran with no record (%v)", line, err)
		}
	}

	if _, err := establish(t.Context(), slog.New(&records{}), at, 100, 200, f.run); err != nil || installs != 2 {
		t.Fatalf("the install answered %v after %d qdiscs, want 2", err, installs)
	}
}

// replacedBy is a successor whose installed file has been replaced, execing through run.
func replacedBy(t *testing.T, log *slog.Logger, run func(string, []string, []string) error) (*successor, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "billet")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Close() })

	info, err := held.Stat()
	if err != nil {
		t.Fatal(err)
	}

	return &successor{exe: executable{path: path, info: info}, exec: run, log: log, stops: make(chan os.Signal, 1)}, path
}

// A SHAPER BECOMES THE BILLET INSTALLED OVER ITS OWN, with its rates recorded first,
// its own arguments kept, and never while its unit is being stopped.
func TestAShaperBecomesTheInstalledBillet(t *testing.T) {
	t.Parallel()

	var did []string
	s, path := replacedBy(t, slog.New(&records{}), func(path string, argv, env []string) error {
		if !slices.Equal(env, os.Environ()) {
			t.Error("execed without the shaper's own environment, which has the PATH tc is found by")
		}

		did = append(did, "exec "+path)
		if !slices.Equal(argv, os.Args) {
			t.Errorf("execed with %v, want the shaper's own arguments %v", argv, os.Args)
		}

		return nil
	})
	record := func() { did = append(did, "record") }
	now := time.Now()

	// AS OFTEN AS AN UPGRADE NEEDS, whose transaction waits a few seconds for it.
	if exeEvery > 2*time.Second {
		t.Errorf("the shaper looks every %s", exeEvery)
	}

	s.takeOver(t.Context(), now, record)
	if len(did) != 0 {
		t.Fatalf("a billet nobody replaced did %v", did)
	}

	replaceAt(t, path)

	s.takeOver(t.Context(), now.Add(exeEvery/2), record)
	if len(did) != 0 {
		t.Fatalf("the shaper looked again before %s: %v", exeEvery, did)
	}

	stopped, cancel := context.WithCancel(t.Context())
	cancel()

	s.takeOver(stopped, now.Add(exeEvery), record)
	if slices.Contains(did, "exec "+path) {
		t.Fatal("a shaper being stopped became the installed billet, losing the stop")
	}

	did = nil
	s.takeOver(t.Context(), now.Add(2*exeEvery), record)
	if !slices.Equal(did, []string{"record", "exec " + path}) {
		t.Fatalf("the replaced shaper did %v, want its rates recorded and then the exec", did)
	}
}

// A BILLET THAT WILL NOT START LEAVES THE OLD ONE SHAPING, said once, and is tried again.
func TestAnInstalledBilletThatWillNotStartLeavesTheOldOneShaping(t *testing.T) {
	t.Parallel()

	logs, tries := &records{}, 0
	s, path := replacedBy(t, slog.New(logs), func(string, []string, []string) error {
		tries++

		return errors.New("text file busy")
	})
	replaceAt(t, path)

	records := 0
	for i := range 3 {
		s.takeOver(t.Context(), time.Now().Add(time.Duration(i+1)*exeEvery), func() { records++ })
	}

	// ONE FLUSH TO THE DISK, however often it is tried.
	if records != 1 {
		t.Errorf("recorded the rates %d times over three tries, want once", records)
	}

	if tries != 3 || logs.count("could not be started") != 1 || logs.count("was replaced") != 1 {
		t.Fatalf("tried %d times, said the failure %d times and the replacement %d; want 3, 1 and 1",
			tries, logs.count("could not be started"), logs.count("was replaced"))
	}
}

// A STOP THAT CAME FIRST IS NOT LOST TO THE EXEC, though nothing has cancelled the
// context yet; and one that comes after a failed exec still ends the loop. Not parallel:
// the signals are the process's.
func TestAStopIsNotExecedPast(t *testing.T) {
	execs := 0
	s := newSuccessor(slog.New(&records{}))
	t.Cleanup(func() { signal.Stop(s.stops) })

	path := filepath.Join(t.TempDir(), "billet")
	replaceAt(t, path)
	s.exe.path = path
	s.exec = func(string, []string, []string) error {
		execs++

		return errors.New("exec format error")
	}

	now := time.Now().Add(exeEvery)
	s.takeOver(t.Context(), now, func() {})

	if execs != 1 {
		t.Fatalf("execed %d times, want once", execs)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	// THE KILL RETURNS BEFORE THE RUNTIME HANDS THE SIGNAL OVER, and only a stop already
	// handed over is one that came first.
	for deadline := time.Now().Add(10 * time.Second); len(s.stops) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stop never reached the shaper's own registration")
		}
	}

	s.takeOver(t.Context(), now.Add(exeEvery), func() {})

	if execs != 1 {
		t.Fatal("a shaper sent a stop became the installed billet, losing the stop")
	}
	select {
	case <-s.stops:
	default:
		t.Fatal("the stop is not left for the loop to end on")
	}
}

// becomeEnv names the path a copy of this test binary runs from, when the copy is the
// helper below.
const becomeEnv = "BILLET_UPLINK_BECOME_HELPER"

// THE PROCESS IS THE SAME ONE, so systemd sees no end and starts nothing. Not parallel,
// for TestTheRecordedIdentityIsTheRunningFileWithItsPathGone's reason.
func TestBecomingTheInstalledBilletKeepsTheProcess(t *testing.T) {
	if _, err := os.Stat("/proc/self/exe"); err != nil {
		t.Skip("no /proc/self/exe on this platform")
	}

	self, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "billet")
	if err := forkSafeWriteFile(path, self, 0o700); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder

	cmd := exec.CommandContext(t.Context(), path, "-test.run=^TestBecomeHelper$")
	cmd.Env = append(os.Environ(), becomeEnv+"="+path)
	cmd.Stdout, cmd.Stderr = &out, &out

	if err := cmd.Run(); err != nil {
		t.Fatalf("the helper: %v\n%s", err, out.String())
	}

	want := "became the new one as " + strconv.Itoa(cmd.Process.Pid) + " with -test.run=^TestBecomeHelper$"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("the helper said %q, want %q", out.String(), want)
	}
}

// TestBecomeHelper is the helper above, and does nothing in an ordinary run.
func TestBecomeHelper(t *testing.T) {
	path := os.Getenv(becomeEnv)
	if path == "" {
		t.Skip("run only as the helper of TestBecomingTheInstalledBilletKeepsTheProcess")
	}

	s := newSuccessor(slog.New(&records{}))

	script := []byte("#!/bin/sh\necho became the new one as $$ with \"$1\"\n")
	if err := forkSafeWriteFile(path+".next", script, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}

	s.takeOver(t.Context(), time.Now().Add(exeEvery), func() {})
	t.Fatal("the helper went on as the binary that was replaced")
}

// THE LOOP LOOKS ON EVERY TICK, outside the minute's work, through one successor made
// before it: one made every tick would never have waited exeEvery. Run needs root and tc,
// so this reads it.
func TestTheLoopLooksForAnInstalledBilletEveryTick(t *testing.T) {
	t.Parallel()

	parsed, err := parser.ParseFile(token.NewFileSet(), "run.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	made, found := false, false

	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "loop" {
			continue
		}

		for _, stmt := range fn.Body.List {
			if assign, ok := stmt.(*ast.AssignStmt); ok && len(assign.Rhs) == 1 && isName(assign.Lhs[0], "next") &&
				types.ExprString(assign.Rhs[0]) == "newSuccessor(log)" {
				made = true
			}

			loop, ok := stmt.(*ast.ForStmt)
			if !ok || !made {
				continue
			}

			for _, stmt := range loop.Body.List {
				if expr, ok := stmt.(*ast.ExprStmt); ok &&
					types.ExprString(expr.X) == "next.takeOver(ctx, time.Now(), st.record)" {
					found = true
				}
			}
		}
	}

	if !found {
		t.Error("the loop does not look for an installed billet on every tick")
	}
}
