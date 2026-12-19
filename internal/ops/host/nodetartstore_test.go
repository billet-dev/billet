package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/tart"
	"github.com/billet-dev/billet/internal/state"
)

// writeTartNodeConfig writes a tart node's configuration whose store is store.
func writeTartNodeConfig(t *testing.T, store string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "node")
	cfgPath := filepath.Join(dir, "billet.yaml")
	body := fmt.Sprintf(`node:
  name: mac-1
  server_addr: 127.0.0.1:7717
  provider: tart
  state_dir: %s
  tart:
    storage_dir: %s
`, stateDir, store)

	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return cfgPath, stateDir
}

// A TART NODE'S STORE IS ACCEPTED ONLY WHILE NO NODE PROCESS RUNS ON ITS STATE DIRECTORY, AND SAYS ITS PROOF
// (#1460): a running node asks nothing; a stopped one asks the store its configuration names, and the answer names
// the store it replaced and the proof by which nothing of billet's runs from it, or that there was nothing to accept.
func TestATartStoreIsAcceptedOnlyWhileNoNodeRunsAndSaysItsProof(t *testing.T) {
	t.Parallel()

	const store = "/Volumes/Builds/tart"

	cfgPath, stateDir := writeTartNodeConfig(t, store)
	home := t.TempDir()

	var (
		asked  []string
		answer tart.AcceptedStore
		refuse error
	)

	accept := func(_ context.Context, _ string, cfg config.TartConfig, dir string,
		opts ...tart.Option,
	) (tart.AcceptedStore, error) {
		asked = append(asked, cfg.StorageDir+" "+dir)

		if len(opts) != 2 {
			t.Errorf("the accept was given %d options; want the account's lock and default store", len(opts))
		}

		return answer, refuse
	}

	run := func(args ...string) (string, error) {
		var out bytes.Buffer

		err := nodeTartStore(t.Context(), cli.Env{Stdout: &out, Stderr: io.Discard}, args, accept,
			func() (string, error) { return home, nil })

		return out.String(), err
	}

	if _, err := run("--config", cfgPath); err == nil || !strings.Contains(err.Error(), "one subcommand is accept") {
		t.Fatalf("no subcommand: %v", err)
	}

	running, err := state.LockNodeStateDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := run("accept", "--config", cfgPath); err == nil || !strings.Contains(err.Error(), "node is running") ||
		len(asked) != 0 {
		t.Fatalf("a running node answered %v, and asked %v", err, asked)
	}

	if out, err := run("accept", "--config", cfgPath, "--if-stopped"); err != nil ||
		!strings.Contains(out, "nothing to accept") || len(asked) != 0 {
		t.Fatalf("a running node asked --if-stopped answered %v and printed %q, and asked %v", err, out, asked)
	}

	if err := running.Release(); err != nil {
		t.Fatal(err)
	}

	// STOPPED, WITH NO STORE RECORDED YET: asked before every start, the first record is the node's own start's.
	if out, err := run("accept", "--config", cfgPath, "--if-stopped"); err != nil ||
		!strings.Contains(out, "no record of its tart store yet") || len(asked) != 0 {
		t.Fatalf("a stopped node with no record asked --if-stopped answered %v and printed %q, and asked %v", err,
			out, asked)
	}

	answer = tart.AcceptedStore{Record: tart.StoreRecord{Store: store, Proof: tart.StoreProofNoGuest},
		Old: "/Volumes/Old/tart"}

	out, err := run("accept", "--config", cfgPath)
	if err != nil || len(asked) != 1 || asked[0] != store+" "+stateDir {
		t.Fatalf("a stopped node answered %v, and asked %v", err, asked)
	}

	for _, want := range []string{store, "/Volumes/Old/tart", "whole process table", tart.StoreProofNoGuest,
		"billet images verify"} {
		if !strings.Contains(out, want) {
			t.Errorf("the accept printed %q, which does not say %q", out, want)
		}
	}

	answer = tart.AcceptedStore{Record: tart.StoreRecord{Store: store}, Nothing: true}

	if out, err := run("accept", "--config", cfgPath); err != nil || !strings.Contains(out, "nothing to accept") {
		t.Fatalf("a store already recorded answered %v and printed %q", err, out)
	}

	refuse = errors.New("the host runs billet's billet-0123456789abcdef")

	if out, err := run("accept", "--config", cfgPath); !errors.Is(err, refuse) || out != "" {
		t.Fatalf("a refused accept answered %v and printed %q; want the refusal and nothing accepted", err, out)
	}
}
