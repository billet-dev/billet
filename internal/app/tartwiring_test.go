package app

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/tart"
)

// A NODE'S TART PROVIDER IS THE ONE THAT CAN RESOLVE `@verified`: built without
// node.state_dir it refuses every verified launch, and the CLI builds every provider here.
//
// AND ONLY THE NODE'S OWN RECORDS ITS STORE AND HOLDS THE ACCOUNT'S (#1460): a provider built for a
// report or a verification records nothing, and the node's start records the store under its state
// directory and names it in the account's lock, under the account's home by its uid, which the test
// gives as its own, so nothing is written in the home of whoever runs it.
func TestANodesTartProviderReadsItsStateDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TART_HOME", "")

	account := t.TempDir()
	was := tartAccountHome
	tartAccountHome = func() (string, error) { return account, nil }

	t.Cleanup(func() { tartAccountHome = was })

	// A CENSUS OF THE TEST'S OWN: pid 1 and nothing of tart's, whatever the host running it runs.
	ps := filepath.Join(t.TempDir(), "ps")
	if err := forkSafeWriteFile(ps, []byte("#!/bin/sh\necho '    1 /sbin/launchd'\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	wasTable := tartProcessTable
	tartProcessTable = func() (string, func(int) (string, error)) {
		return ps, func(int) (string, error) { return "/sbin/launchd", nil }
	}

	t.Cleanup(func() { tartProcessTable = wasTable })

	cfg := &config.Config{Node: &config.NodeConfig{
		Provider: config.ProviderTart,
		StateDir: t.TempDir(),
	}}

	prov, err := NewProvider(cfg, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}

	p, ok := prov.(*tart.Provider)
	if !ok {
		t.Fatalf("built a %T", prov)
	}

	if _, err := p.VerifiedImages(t.Context()); err != nil {
		t.Fatalf("VerifiedImages: %v", err)
	}

	record := filepath.Join(cfg.Node.StateDir, "tart-store.json")
	lockPath := filepath.Join(account, ".billet", "tart-store.lock")

	for _, path := range []string{record, lockPath} {
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("a provider built for a report wrote %s", path)
		}
	}

	// AN UPGRADE'S PROBE, beside the running node, records nothing; it shares the account's store with the node
	// that follows, the same store.
	probe, err := nodeProvider(t.Context(), cfg, "0123456789abcdef0123456789abcdef", true)
	if err != nil {
		t.Fatalf("a probe's provider: %v", err)
	}

	if _, err := os.Stat(record); err == nil {
		t.Fatal("an upgrade's probe recorded the node's store")
	}

	// AND IT HOLDS THE ACCOUNT'S STORE, as any billet of the account running on it does, while it lives: the lock
	// names the store and no other descriptor takes it whole.
	if held, err := os.ReadFile(lockPath); err != nil || !strings.Contains(string(held), filepath.Join(home, ".tart")) {
		t.Fatalf("the probe's account lock reads %q, %v; want it to name the store", held, err)
	}

	other, err := os.Open(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("the account's lock was taken whole beside the probe (%v); want the probe to hold it", err)
	}

	_ = other.Close()

	runtime.KeepAlive(probe)

	if _, err := nodeProvider(t.Context(), cfg, "0123456789abcdef0123456789abcdef", false); err != nil {
		t.Fatalf("the node's provider: %v", err)
	}

	if _, err := os.Stat(record); err != nil {
		t.Fatalf("the node's store is not recorded under its state directory: %v", err)
	}

	lock, err := os.ReadFile(lockPath)
	if err != nil || !strings.HasSuffix(strings.TrimSpace(string(lock)), filepath.Join(home, ".tart")) {
		t.Fatalf("the account's store lock reads %q, %v; want it to name %s", lock, err, filepath.Join(home, ".tart"))
	}
}

// THE PLANE IS TOLD THE ONE LIMIT PLACEMENT HOLDS A NODE TO, and the node's provider reads
// the record the node writes of it. A plane or a provider built without them answers
// silence, which every other test accepts, so the wiring is held by name.
func TestTheMacOSLimitIsWiredAtBothEnds(t *testing.T) {
	t.Parallel()

	for file, want := range map[string]string{
		"controlplane.go": "nodeplane.WithMacOSLimits(cp.cfg.MacOSLimitForNode)",
		"node.go":         "macoslimit.Read(stateDir, deployment)",
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(raw), want) {
			t.Errorf("%s does not say %s", file, want)
		}
	}
}
