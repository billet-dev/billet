//go:build linux

package guestbrowser

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// A MICROVM'S ENGINE'S NAMESPACE IS JUDGED EXACTLY: its maps are two lines, each one id to
// itself, neither root's, one of them its own; root, the initial namespace's maps, or anything
// more or else is not the namespace its agent makes.
func TestAMicroVMEnginesMapsAreJudgedExactly(t *testing.T) {
	t.Parallel()

	const (
		uids = "     65530      65530          1\n     65532      65532          1\n"
		gids = "     65529      65529          1\n     65531      65531          1\n"
	)

	if err := engineMaps(uids, gids, 65530, 65529); err != nil {
		t.Errorf("the agent's namespace: %v", err)
	}

	for why, c := range map[string]struct {
		uids, gids string
		uid, gid   uint32
	}{
		"root":                   {uids, gids, 0, 65529},
		"root's group":           {uids, gids, 65530, 0},
		"the initial namespace":  {"         0          0 4294967295\n", gids, 65530, 65529},
		"one line":               {"     65530      65530          1\n", gids, 65530, 65529},
		"three lines":            {uids + "     65533      65533          1\n", gids, 65530, 65529},
		"an id mapped elsewhere": {"     65530      65530          1\n     65532      65533          1\n", gids, 65530, 65529},
		"a range":                {"     65530      65530          1\n     65532      65532          2\n", gids, 65530, 65529},
		"root mapped":            {"     65530      65530          1\n         0          0          1\n", gids, 65530, 65529},
		"its own id unmapped":    {uids, gids, 65533, 65529},
		"its group unmapped":     {uids, gids, 65530, 65533},
		"an id not as written":   {"     65530      65530          1\n     065532     065532          1\n", gids, 65530, 65529},
		"a map that is not one":  {"x\ny\n", gids, 65530, 65529},
		"the group's map wrong":  {uids, "     65529      65529          1\n", 65530, 65529},
	} {
		if err := engineMaps(c.uids, c.gids, c.uid, c.gid); !errors.Is(err, errNotEngineNamespace) {
			t.Errorf("%s: %v, want errNotEngineNamespace", why, err)
		}
	}
}

// AN ENGINE'S OWN DIRECTORY IS ITS ALONE: a directory its account owns that no other may write,
// not reached through a link, and never made; anything else refuses.
func TestAnEnginesOwnDirectoryIsItsAlone(t *testing.T) {
	t.Parallel()

	self := uint32(os.Getuid())
	dir := t.TempDir()

	if err := ownDir(dir, self); err != nil {
		t.Errorf("the engine's own directory: %v", err)
	}

	if err := ownDir(dir, self+1); !errors.Is(err, errUntrustedDir) {
		t.Errorf("another account's: %v, want errUntrustedDir", err)
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(link, self); !errors.Is(err, errUntrustedDir) {
		t.Errorf("a link to it: %v, want errUntrustedDir", err)
	}

	writable := t.TempDir()
	if err := os.Chmod(writable, 0o775); err != nil {
		t.Fatal(err)
	}

	if err := ownDir(writable, self); !errors.Is(err, errUntrustedDir) {
		t.Errorf("one its group may write: %v, want errUntrustedDir", err)
	}

	missing := filepath.Join(t.TempDir(), "missing")
	if err := ownDir(missing, self); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("one absent: %v, want it absent", err)
	}

	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ownDir made %s: %v", missing, err)
	}

	if err := ownDir("relative", self); err == nil {
		t.Error("a relative path was taken as the engine's own")
	}
}

// A MICROVM'S ENGINE LEAVES ROOT'S PATHS AND THE BARRIER TO ITS AGENT: with no barrier's marker
// and no proof that Chrome's path was taken, both of which it could not tell from another
// account's there, a start goes on to its next check, the fonts, and runs nothing.
func TestAMicroVMEngineLeavesRootsPathsAndTheBarrierToItsAgent(t *testing.T) {
	e, _, ran := testEngine(t)
	e.cfg.Launches = t.TempDir()
	e.hardened = filepath.Join(t.TempDir(), "no-proof")

	if _, err := e.Start(t.Context(), validIdentity(), false, nil, nil); !errors.Is(err, ErrIdentityMismatch) {
		t.Errorf("Start = %v, want the fonts' mismatch", err)
	}

	notRun(t, ran, "in a MicroVM's engine with no marker")

	// THE SAME START IN A FIRECRACKER GUEST, the positive control: refused at the barrier.
	e.cfg.Launches = ""

	if _, err := e.Start(t.Context(), validIdentity(), false, nil, nil); !errors.Is(err, ErrNotUnique) {
		t.Errorf("without a subtree, Start = %v, want ErrNotUnique", err)
	}
}

// A MICROVM'S ENGINE OUTSIDE ITS AGENT'S NAMESPACE SERVES NOTHING: the test's process is in the
// initial namespace, so ServeOn refuses and closes every listener it was handed.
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

	e := NewEngine(Config{State: t.TempDir(), Launches: t.TempDir()})

	err := ServeOn(t.Context(), e, Listeners{Control: ls[0], CDP: ls[1], View: ls[2], Input: ls[3]})
	if !errors.Is(err, errNotEngineNamespace) {
		t.Fatalf("ServeOn = %v, want errNotEngineNamespace", err)
	}

	for i, l := range ls {
		if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("listener %d: %v, want it closed", i, err)
		}
	}
}
