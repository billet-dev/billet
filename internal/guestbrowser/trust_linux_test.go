//go:build linux

package guestbrowser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/guestmicrovm"
)

// A MICROVM'S ENGINE'S NAMESPACE IS JUDGED EXACTLY: each map is two lines, the engine's own id
// and the browser account's, each to itself, the two different, neither root's nor the overflow
// id; the initial namespace's maps, or anything more or else, is not the namespace its agent
// makes.
func TestAMicroVMEnginesMapsAreJudgedExactly(t *testing.T) {
	t.Parallel()

	const (
		uids = "     65530      65530          1\n     65532      65532          1\n"
		gids = "     65529      65529          1\n     65531      65531          1\n"
	)

	self, browser, overflow := ids{65530, 65529}, ids{65532, 65531}, ids{65534, 65534}

	if err := engineMaps(uids, gids, self, browser, overflow); err != nil {
		t.Errorf("the agent's namespace: %v", err)
	}

	for why, c := range map[string]struct {
		uids, gids    string
		self, browser ids
		overflow      ids
	}{
		"root":                         {uids, gids, ids{0, 65529}, browser, overflow},
		"the initial namespace":        {"         0          0 4294967295\n", gids, self, browser, overflow},
		"an empty map":                 {"", gids, self, browser, overflow},
		"one line":                     {"     65530      65530          1\n", gids, self, browser, overflow},
		"three lines":                  {uids + "     65533      65533          1\n", gids, self, browser, overflow},
		"an id mapped elsewhere":       {"     65530      65530          1\n     65532      65533          1\n", gids, self, browser, overflow},
		"a range":                      {"     65530      65530          1\n     65532      65532          2\n", gids, self, browser, overflow},
		"root mapped":                  {"     65530      65530          1\n         0          0          1\n", gids, self, browser, overflow},
		"root mapped in the gids only": {uids, "     65529      65529          1\n         0          0          1\n", self, browser, overflow},
		"its own id unmapped":          {uids, gids, ids{65533, 65529}, browser, overflow},
		"its group unmapped":           {uids, gids, ids{65530, 65533}, browser, overflow},
		"the other not the browser's":  {"     65530      65530          1\n     65533      65533          1\n", gids, self, browser, overflow},
		"itself as the browser":        {uids, gids, self, self, overflow},
		"the overflow id mapped":       {"     65530      65530          1\n     65534      65534          1\n", gids, self, ids{65534, 65531}, overflow},
		"the engine as the overflow":   {"     65534      65534          1\n     65532      65532          1\n", gids, ids{65534, 65529}, browser, overflow},
		"an id not as written":         {"     65530      65530          1\n     065532     065532          1\n", gids, self, browser, overflow},
		"a map that is not one":        {"x\ny\n", gids, self, browser, overflow},
		"its group the browser's":      {uids, "     65531      65531          1\n     65529      65529          1\n", ids{65530, 65531}, browser, overflow},
		"the overflow group mapped":    {uids, "     65529      65529          1\n     65533      65533          1\n", self, ids{65532, 65533}, ids{65534, 65533}},
		"the group's map wrong":        {uids, "     65529      65529          1\n", self, browser, overflow},
	} {
		if err := engineMaps(c.uids, c.gids, c.self, c.browser, c.overflow); !errors.Is(err, errNotEngineNamespace) {
			t.Errorf("%s: %v, want errNotEngineNamespace", why, err)
		}
	}
}

// AN ENGINE'S OWN DIRECTORY IS ITS ALONE: a directory its account owns that no other may write,
// reached through no link, and never made; anything else refuses.
func TestAnEnginesOwnDirectoryIsItsAlone(t *testing.T) {
	t.Parallel()

	self := uint32(os.Geteuid())
	browser := ids{4242, 4242}
	dir := t.TempDir()

	if err := ownDir(dir, self, browser); err != nil {
		t.Errorf("the engine's own directory: %v", err)
	}

	if err := ownDir(dir, self+1, browser); !errors.Is(err, errUntrustedDir) {
		t.Errorf("another account's: %v, want errUntrustedDir", err)
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(link, self, browser); !errors.Is(err, errUntrustedDir) {
		t.Errorf("a link to it: %v, want errUntrustedDir", err)
	}

	inner := filepath.Join(dir, "inner")
	if err := os.Mkdir(inner, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(filepath.Join(link, "inner"), self, browser); !errors.Is(err, errUntrustedDir) {
		t.Errorf("one through a link above it: %v, want errUntrustedDir", err)
	}

	for _, mode := range []os.FileMode{0o775, 0o757} {
		writable := t.TempDir()
		if err := os.Chmod(writable, mode); err != nil {
			t.Fatal(err)
		}

		if err := ownDir(writable, self, browser); !errors.Is(err, errUntrustedDir) {
			t.Errorf("one with mode %o: %v, want errUntrustedDir", mode, err)
		}
	}

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(file, self, browser); !errors.Is(err, errUntrustedDir) {
		t.Errorf("a file: %v, want errUntrustedDir", err)
	}

	missing := filepath.Join(t.TempDir(), "missing")
	if err := ownDir(missing, self, browser); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("one absent: %v, want it absent", err)
	}

	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ownDir made %s: %v", missing, err)
	}

	if err := ownDir("relative", self, browser); err == nil {
		t.Error("a relative path was taken as the engine's own")
	}

	if err := ownDir(dir+"/inner/..", self, browser); err == nil {
		t.Error("an unclean path was taken as the engine's own")
	}

	// AN ANCESTOR THE BROWSER ACCOUNT COULD CHANGE: one it owns (the test's account here), and
	// one any account may write without its sticky bit.
	if err := ownDir(inner, self, ids{self, 4242}); !errors.Is(err, errUntrustedDir) {
		t.Errorf("under a directory the browser account owns: %v, want errUntrustedDir", err)
	}

	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}

	under := filepath.Join(open, "under")
	if err := os.Mkdir(under, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(under, self, browser); !errors.Is(err, errUntrustedDir) {
		t.Errorf("under a directory any account may write: %v, want errUntrustedDir", err)
	}

	// ONE THE BROWSER ACCOUNT'S GROUP MAY WRITE, and the control, one it may only read.
	group := t.TempDir()
	member := filepath.Join(group, "member")

	if err := os.Mkdir(member, 0o700); err != nil {
		t.Fatal(err)
	}

	byGroup := ids{4242, uint32(os.Getegid())}

	if err := os.Chmod(group, 0o770); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(member, self, byGroup); !errors.Is(err, errUntrustedDir) {
		t.Errorf("under a directory the browser account's group may write: %v, want errUntrustedDir", err)
	}

	if err := os.Chmod(group, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(member, self, byGroup); err != nil {
		t.Errorf("under a directory its group may only read: %v", err)
	}
}

// A MICROVM'S ENGINE LEAVES ROOT'S PATHS AND THE BARRIER TO ITS AGENT, AND ONLY ONCE SERVEON
// PROVED ITS NAMESPACE: a Chrome in a directory another account may write, which a Firecracker
// guest's engine refuses, is no matter in a MicroVM, nor a missing marker or hardening proof; but
// an engine whose namespace was not proved starts nothing, a Chrome absent is still said absent,
// and a policy directory the agent did not make is refused and never made. Nothing is run.
func TestAMicroVMEngineLeavesRootsPathsAndTheBarrierToItsAgent(t *testing.T) {
	// AS ROOT the browser account could read the policy this test makes unreadable to it, and a
	// launch would go on past where this test stops it.
	if os.Geteuid() == 0 {
		t.Skip("run as an account other than root")
	}

	e, marker, ran := testEngine(t)

	// A CHROME ANOTHER ACCOUNT COULD REPLACE, proved taken and past the barrier.
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}

	chrome := filepath.Join(open, "chrome")
	if err := os.Link(e.cfg.Chrome, chrome); err != nil {
		t.Fatal(err)
	}

	e.cfg.Chrome = chrome
	if err := os.WriteFile(e.hardened, proofOf(chrome), 0o644); err != nil || os.WriteFile(marker, nil, 0o644) != nil {
		t.Fatal(err)
	}

	digest, err := FontDigest([]string{})
	if err != nil {
		t.Fatal(err)
	}

	id := validIdentity()
	id.Fonts = digest

	// THE POSITIVE CONTROL: a Firecracker guest's engine refuses that Chrome.
	if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrChromeAbsent) {
		t.Fatalf("a Firecracker guest's engine: %v, want ErrChromeAbsent", err)
	}

	// A MICROVM'S ENGINE, NOT PROVED IN ITS NAMESPACE, starts nothing: not even its policy is
	// written, which a proved one writes before it finds its account cannot read it here.
	e.cfg.Launches = t.TempDir()
	e.cfg.MicroVM = true

	if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrInternal) {
		t.Errorf("unproved, Start = %v, want ErrInternal", err)
	}

	if entries, err := os.ReadDir(e.cfg.PolicyDir); err != nil || len(entries) != 0 {
		t.Errorf("an unproved engine wrote its policy: %v, %v", entries, err)
	}

	nobody, ngroup, err := e.account()
	if err != nil {
		t.Fatal(err)
	}

	// PROVED FOR ANOTHER BROWSER ACCOUNT than the one it now finds, by its uid or its group alone,
	// it starts nothing either.
	e.namespaced = true

	for _, other := range []ids{{nobody + 1, ngroup}, {nobody, ngroup + 1}} {
		e.browser = other

		if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrInternal) {
			t.Errorf("proved for %v, Start = %v, want ErrInternal", other, err)
		}

		if entries, err := os.ReadDir(e.cfg.PolicyDir); err != nil || len(entries) != 0 {
			t.Errorf("an engine proved for %v wrote its policy: %v, %v", other, entries, err)
		}
	}

	e.browser = ids{nobody, ngroup}

	if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrInternal) {
		t.Errorf("proved, with a policy its account cannot read, Start = %v, want ErrInternal", err)
	}

	if _, err := os.Stat(filepath.Join(e.cfg.PolicyDir, policyFile)); err != nil {
		t.Errorf("a proved engine did not write its policy: %v", err)
	}

	e.cfg.PolicyDir = filepath.Join(t.TempDir(), "absent")

	// PROVED, with no marker or hardening proof, it goes past the programs' paths and the
	// fonts to the policy directory, which the agent did not make, and refuses there.
	for _, p := range []string{marker, e.hardened} {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrInternal) {
		t.Errorf("with no policy directory, Start = %v, want ErrInternal", err)
	}

	if _, err := os.Stat(e.cfg.PolicyDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the engine made the policy directory: %v", err)
	}

	// A HEADFUL LAUNCH WITH NO DISPLAY TO RUN fails to start.
	xvfb := e.cfg.Xvfb
	e.cfg.Xvfb = filepath.Join(open, "no-xvfb")

	if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrStartFailed) {
		t.Errorf("with no Xvfb, Start = %v, want ErrStartFailed", err)
	}

	e.cfg.Xvfb = xvfb

	// A CHROME ABSENT, OR NO PROGRAM, IS STILL ABSENT; ONE NAMED BY A RELATIVE PATH IS NONE TOLD.
	plain := filepath.Join(open, "plain")
	if err := os.WriteFile(plain, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []string{filepath.Join(open, "missing"), plain} {
		e.cfg.Chrome = c

		if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrChromeAbsent) {
			t.Errorf("with %s, Start = %v, want ErrChromeAbsent", filepath.Base(c), err)
		}
	}

	// ONE THAT CANNOT BE TOLD, under a directory the engine cannot search, or named relative, is
	// could-not-tell, refused before any policy is written.
	locked := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(locked, 0o700); err != nil || os.Chmod(locked, 0) != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:errcheck // so the test's directory can go

	e.cfg.PolicyDir = t.TempDir()

	for _, c := range []string{filepath.Join(locked, "chrome"), "chrome"} {
		e.cfg.Chrome = c

		if _, err := e.Start(t.Context(), id, false, nil, false, nil); !errors.Is(err, ErrInternal) {
			t.Errorf("with %s, Start = %v, want ErrInternal", c, err)
		}

		if entries, err := os.ReadDir(e.cfg.PolicyDir); err != nil || len(entries) != 0 {
			t.Errorf("with %s, the policy was written: %v, %v", c, entries, err)
		}
	}

	notRun(t, ran, "in a MicroVM's engine")
}

// A MICROVM'S ENGINE OUTSIDE ITS AGENT'S NAMESPACE SERVES NOTHING: the test's process is in the
// initial namespace, so ServeOn refuses, closes every listener it was handed, and proves nothing.
func TestAMicroVMEngineOutsideItsNamespaceServesNothing(t *testing.T) {
	t.Parallel()

	var ls [4]net.Listener

	for i := range ls {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		ls[i] = l
		t.Cleanup(func() { _ = l.Close() })
	}

	e := NewEngine(Config{User: "billet-no-such-account", State: t.TempDir(), MicroVM: true, Launches: t.TempDir(), DevToolsPort: 9222,
		EgressPort: 9223, EgressSocket: "/run/billet/forwarder.sock"})

	err := ServeOn(t.Context(), e, Listeners{Control: ls[0], CDP: ls[1], View: ls[2], Input: ls[3]})
	if !errors.Is(err, errNotEngineNamespace) {
		t.Fatalf("ServeOn = %v, want errNotEngineNamespace", err)
	}

	if e.namespaced || e.stateOwner != 0 {
		t.Errorf("a refused namespace was recorded: %v, %d", e.namespaced, e.stateOwner)
	}

	for i, l := range ls {
		if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("listener %d: %v, want it closed", i, err)
		}
	}
}

// asNamespacedEngine makes the test binary an engine that proves its own namespace and prints
// what it found.
const asNamespacedEngine = "BILLET_GUESTBROWSER_NS_ENGINE"

// asHelper is the first argument that makes the test binary the engine's helper.
const asHelper = "billet-guestbrowser-helper"

func TestMain(m *testing.M) {
	// THE ENGINE'S HELPER, started with an empty environment, so known by its argv: "leave"
	// starts a process of its own and exits, as a helper that left one would.
	if len(os.Args) == 5 && os.Args[1] == asHelper {
		if os.Args[3] == "leave" {
			// WHAT IT LEAVES HOLDS ITS STANDARD OUTPUT, so a wait for that pipe's end never ends.
			leave := exec.Command("/bin/sh", "-c", "setsid sleep 1000 </dev/null 2>/dev/null &") //nolint:noctx // the helper's own short life
			leave.Stdout = os.Stdout
			_ = leave.Run() //nolint:errcheck // what it left is the point

			os.Exit(0)
		}

		os.Exit(HelperExitCode(os.Args[3], RunHelper(os.Args[2], os.Args[3], os.Args[4], os.Stdin, os.Stdout)))
	}

	if mode := os.Getenv(asNamespacedEngine); mode != "" {
		// IN A NETWORK NAMESPACE OF ITS OWN, its loopback raised first, as the engine's first stage
		// does with the capability its agent gave it over that namespace alone.
		if mode == "network" {
			if err := guestmicrovm.RaiseLoopback(); err != nil {
				fmt.Println("raise:", err)
				os.Exit(0)
			}
		}

		// SERVED, in the agent's namespace but the host's network: refused for its network, after
		// its namespace was proved, with nothing served.
		if mode == "serve" {
			var ls [4]net.Listener

			for i := range ls {
				l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
				if err != nil {
					fmt.Println("listen:", err)
					os.Exit(0)
				}

				ls[i] = l
			}

			e := NewEngine(Config{User: "daemon", State: os.TempDir(), MicroVM: true, Launches: os.TempDir(), DevToolsPort: 9222,
				EgressPort: 9223, EgressSocket: "/run/billet-test-none.sock"})
			err := ServeOn(context.Background(), e, Listeners{Control: ls[0], CDP: ls[1], View: ls[2], Input: ls[3]})
			fmt.Println(e.namespaced, errors.Is(err, errNotEngineNetwork))
			os.Exit(0)
		}

		e := NewEngine(Config{User: "daemon", State: os.TempDir(), MicroVM: true, Launches: os.TempDir()})
		err := e.proveNamespace()
		netErr := e.proveNetwork()
		fmt.Println(e.namespaced, e.stateOwner, errors.Is(err, errNotEngineNamespace), err == nil, e.browser.uid,
			e.browser.gid, netErr == nil)
		os.Exit(0)
	}

	os.Exit(m.Run())
}

// AN ENGINE IN THE NAMESPACE ITS AGENT MAKES IS PROVED, AND ONLY THERE: as root, the test binary
// is started as the engine's account in a user namespace mapping exactly it and the browser
// account (here daemon's, as this host has it), each to itself, as the agent makes it with
// guestmicrovm.NamespacedAttr, and ServeOn's proof records it, with its own account as its
// state's owner and daemon's as the browser account; the same account in the initial namespace
// is refused, and records nothing.
func TestAnEngineInItsAgentsNamespaceIsProved(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which maps the namespace")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	copied := filepath.Join(t.TempDir(), "engine")
	for _, d := range []string{filepath.Dir(copied), filepath.Dir(filepath.Dir(copied))} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(copied, data, 0o755); err != nil {
		t.Fatal(err)
	}

	run := func(attr *syscall.SysProcAttr, mode string) string {
		cmd := exec.CommandContext(t.Context(), copied)
		cmd.Env = []string{asNamespacedEngine + "=" + mode}
		cmd.SysProcAttr = attr

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("the engine: %v\n%s", err, out)
		}

		return strings.TrimSpace(string(out))
	}

	daemon, err := user.Lookup("daemon")
	if err != nil {
		t.Skipf("no daemon account to stand for the browser's: %v", err)
	}

	duid, dgid, err := parseIDs(daemon.Uid, daemon.Gid)
	if err != nil {
		t.Skipf("daemon's ids: %v", err)
	}

	// THE AGENT'S OWN NAMESPACE, as it makes it for the engine.
	attr, err := guestmicrovm.NamespacedAttr(guestmicrovm.Account{UID: 65530, GID: 65529},
		guestmicrovm.Account{UID: duid, GID: dgid})
	if err != nil {
		t.Fatal(err)
	}

	// ITS NETWORK IS THE HOST'S here, which is no engine's own loopback alone.
	namespaced := run(attr, "1")
	if want := fmt.Sprintf("true 65530 false true %d %d false", duid, dgid); namespaced != want {
		t.Errorf("in its agent's namespace: %q, want it proved, its state its own, its network refused", namespaced)
	}

	initial := run(&syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65530, Gid: 65529, Groups: []uint32{}}}, "1")
	if initial != "false 0 true false 0 0 false" {
		t.Errorf("in the initial namespace: %q, want it refused", initial)
	}

	// WITH A NETWORK NAMESPACE OF ITS OWN, its loopback raised: its network proved too.
	networked, err := guestmicrovm.NamespacedNetworkAttr(guestmicrovm.Account{UID: 65530, GID: 65529},
		guestmicrovm.Account{UID: duid, GID: dgid})
	if err != nil {
		t.Fatal(err)
	}

	if got, want := run(networked, "network"), fmt.Sprintf("true 65530 false true %d %d true", duid, dgid); got != want {
		t.Errorf("in its agent's namespace with a network of its own: %q, want %q", got, want)
	}

	if served := run(attr, "serve"); served != "true true" {
		t.Errorf("served in its agent's namespace on the host's network: %q, want it refused for its network", served)
	}
}

// A PACK'S WRITER REFUSES PAST ITS BOUND, and says so, whatever it was given before.
func TestAPacksWriterRefusesPastItsBound(t *testing.T) {
	t.Parallel()

	var got bytes.Buffer

	w := &packLimit{w: &got, n: 4}

	if n, err := w.Write([]byte("abc")); n != 3 || err != nil || w.over {
		t.Errorf("within the bound: %d, %v, over %v", n, err, w.over)
	}

	if _, err := w.Write([]byte("de")); !errors.Is(err, ErrPackTooLarge) || !w.over {
		t.Errorf("past the bound: %v, over %v", err, w.over)
	}

	if got.String() != "abc" {
		t.Errorf("written: %q", got.String())
	}
}

// A MICROVM'S ENGINE NEVER READS CHROME'S DEVTOOLSACTIVEPORT, which is in the browser account's
// profile, even where one is there to read.
func TestAMicroVMEngineReadsNoPortFile(t *testing.T) {
	t.Parallel()

	profile := t.TempDir()
	if err := os.WriteFile(filepath.Join(profile, portFileName), []byte("9222\n/devtools/browser/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(Config{MicroVM: true, Launches: t.TempDir()})
	b := &browser{profile: profile}

	if err := e.readPortFile(t.Context(), b); !errors.Is(err, errNoPortFile) {
		t.Errorf("a MicroVM's engine read the port file: %v", err)
	}

	if b.port != 0 {
		t.Errorf("its port is %d", b.port)
	}
}

// A HELPER'S EXIT SAYS A PACK'S REFUSAL ONLY FOR A RESTORE OR A PACK: 3 and 4 from either are a
// pack invalid and too large; from anything else, and a helper killed, are could-not-tell; a
// helper's own failure exits 1 whatever its operation; and a helper that cannot run at all is
// could-not-tell, never the pack's.
func TestAHelpersExitSaysAPacksRefusalOnlyForARestoreOrAPack(t *testing.T) {
	t.Parallel()

	exit := func(script string) error {
		return exec.CommandContext(t.Context(), "/bin/sh", "-c", script).Run()
	}

	for _, c := range []struct {
		op, script string
		want       error
	}{
		{HelperRestore, "exit 3", ErrPackInvalid},
		{HelperRestore, "exit 4", ErrPackTooLarge},
		{HelperRestore, "exit 1", ErrInternal},
		{HelperRestore, "kill -9 $$", ErrInternal},
		{HelperMake, "exit 3", ErrInternal},
		{HelperPack, "exit 4", ErrPackTooLarge},
		{HelperPack, "exit 3", ErrPackInvalid},
		{HelperPack, "exit 1", ErrInternal},
		{HelperRemove, "exit 4", ErrInternal},
	} {
		if got := helperErr(c.op, exit(c.script)); !errors.Is(got, c.want) {
			t.Errorf("%s, %q: %v, want %v", c.op, c.script, got, c.want)
		}
	}

	for op, want := range map[string]int{HelperRestore: helperExitTooLarge, HelperPack: helperExitTooLarge, HelperMake: helperExitFailed} {
		if got := HelperExitCode(op, ErrPackTooLarge); got != want {
			t.Errorf("%s's exit for a pack too large: %d, want %d", op, got, want)
		}
	}

	for _, c := range []struct {
		err  error
		want int
	}{
		{ErrPackInvalid, helperExitInvalid},
		{errors.New("its own"), helperExitFailed},
		{local(syscall.EIO), helperExitFailed},
		{&os.PathError{Op: "open", Path: "profile", Err: os.ErrPermission}, helperExitFailed},
	} {
		if got := HelperExitCode(HelperPack, c.err); got != c.want {
			t.Errorf("a pack's exit for %v: %d, want %d", c.err, got, c.want)
		}
	}

	e := NewEngine(Config{MicroVM: true, Launches: t.TempDir()})
	if err := e.runHelper(t.Context(), testAccount, testAccount, HelperRestore, "launch-1", nil, nil); !errors.Is(packErr(err), ErrInternal) {
		t.Errorf("a helper that cannot run: %v, want could-not-tell", err)
	}
}

// A SPOOLED PACK IS THE ENGINE'S, HANDED READ-ONLY AND NAMED NOWHERE: received whole, opened
// read-only, its name gone.
func TestASpooledPackIsHandedReadOnlyAndNamedNowhere(t *testing.T) {
	t.Parallel()

	launch, err := newLaunch()
	if err != nil {
		t.Fatal(err)
	}

	e := NewEngine(Config{State: t.TempDir(), MicroVM: true, Launches: t.TempDir()})

	f, err := e.spool(&browser{launch: launch}, strings.NewReader("a pack"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if _, err := f.WriteString("x"); err == nil {
		t.Error("the spooled pack was writable")
	}

	if got, err := io.ReadAll(f); err != nil || string(got) != "a pack" {
		t.Errorf("the spooled pack: %q, %v", got, err)
	}

	if entries, err := os.ReadDir(e.cfg.State); err != nil || len(entries) != 0 {
		t.Errorf("the spooled pack is named: %v, %v", entries, err)
	}
}
