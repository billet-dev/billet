package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeending"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/thinroot"
)

// AN ABANDON IS ASKED ONLY OF A NODE THAT IS STOPPED AND DRAINED AND WHOSE STATE
// DIRECTORY IT HOLDS (#1579): a node its own ending record does not prove stopped and
// drained, or one whose state directory another process holds, refuses before anything
// is asked of the pool or the store; a node with no deployment identity cannot name its
// origins. Once asked, what was released is said even when the rest is refused.
func TestAnAbandonIsAskedOnlyOfAStoppedDrainedNodeItHolds(t *testing.T) {
	cfgPath := writeNodeMemoryConfig(t, "")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	var (
		asked  []string
		answer thinroot.Abandoned
		fail   error
	)

	abandon := func(_ context.Context, _ *config.Config, deployment string) (thinroot.Abandoned, error) {
		asked = append(asked, deployment)

		return answer, fail
	}

	run := func() (string, error) {
		var out bytes.Buffer

		err := nodeThinPoolAbandon(t.Context(), cli.Env{Stdout: &out, Stderr: io.Discard},
			[]string{"--config", cfgPath}, abandon)

		return out.String(), err
	}

	onLinuxWith(t, &stagedNodeEndings{verdict: nodeending.Proved})

	if _, err := run(); err == nil || !strings.Contains(err.Error(), "no deployment identity") || len(asked) != 0 {
		t.Fatalf("a node with no identity answered %v, asked %v", err, asked)
	}

	deployment, err := state.DeploymentID(cfg.Node.StateDir)
	if err != nil {
		t.Fatal(err)
	}

	onLinuxWith(t, &stagedNodeEndings{verdict: nodeending.Unproved})

	if _, err := run(); err == nil || !strings.Contains(err.Error(), "not proved stopped and drained") ||
		len(asked) != 0 {
		t.Fatalf("a node not proved stopped answered %v, asked %v", err, asked)
	}

	judge := &stagedNodeEndings{verdict: nodeending.Proved}
	onLinuxWith(t, judge)

	held, err := state.LockNodeStateDir(cfg.Node.StateDir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := run(); !errors.Is(err, state.ErrNodeStateLocked) || len(asked) != 0 {
		t.Fatalf("a state directory another process holds answered %v, asked %v", err, asked)
	}

	if err := held.Release(); err != nil {
		t.Fatal(err)
	}

	answer = thinroot.Abandoned{Origins: []string{"origin-1"}, Volumes: []string{"root-1"}}

	out, err := run()
	if err != nil || !slices1(asked, deployment) || !strings.Contains(out, "released origin origin-1") ||
		!strings.Contains(out, "take node.firecracker.root_pool out") {
		t.Fatalf("a stopped, drained node answered %v, asked %v, and said %q", err, asked, out)
	}

	// JUDGED ONCE, BY THE NEWEST ENDING, WITH A DRAIN REQUIRED, and only under the state
	// directory's lock: the run refused for the lock judged nothing.
	if len(judge.judged) != 1 || judge.judged[0] != "" {
		t.Fatalf("the node was judged %q, want once, with no invocation and a drain required", judge.judged)
	}

	answer, fail = thinroot.Abandoned{Origins: []string{"origin-2"}}, errors.New("release origin origin-3: busy")

	out, err = run()
	if err == nil || !strings.Contains(out, "released origin origin-2") || strings.Contains(out, "Abandoned") {
		t.Fatalf("a refused abandon answered %v and said %q", err, out)
	}
}

// slices1 says asked is exactly one ask, of deployment.
func slices1(asked []string, deployment string) bool {
	return len(asked) == 1 && asked[0] == deployment
}

// A FORGET IS ASKED ONLY OF A NODE THAT IS STOPPED AND DRAINED, OF ONE ORIGIN (#1503): a node
// its own ending record does not prove stopped and drained forgets nothing; once it is, the
// kept origin's record goes, its store said, and nothing is released.
func TestAForgetOriginIsAskedOnlyOfAStoppedDrainedNode(t *testing.T) {
	cfgPath := writeNodeMemoryConfig(t, "")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	const origin = "billet-origin-0123456789abcdef-000000000000000000000001"

	mustOK(t, os.MkdirAll(cfg.Node.StateDir, 0o700))
	mustOK(t, os.WriteFile(filepath.Join(cfg.Node.StateDir, "thin-origin-stores.json"), []byte(`{"origins":[{"name":"`+
		origin+`","generation":"ubuntu@g0","store":"ceph:other/billet-cache"}]}`), 0o600))

	run := func(args ...string) (string, error) {
		var out bytes.Buffer

		err := nodeThinPoolForgetOrigin(t.Context(), cli.Env{Stdout: &out, Stderr: io.Discard},
			append([]string{"--config", cfgPath}, args...))

		return out.String(), err
	}

	kept := func() int {
		got, err := thinroot.KeptOrigins(t.Context(), cfg.Node.StateDir)
		if err != nil {
			t.Fatal(err)
		}

		return len(got)
	}

	onLinuxWith(t, &stagedNodeEndings{verdict: nodeending.Unproved})

	if _, err := run(origin); err == nil || !strings.Contains(err.Error(), "not proved stopped and drained") ||
		kept() != 1 {
		t.Fatalf("a node not proved stopped answered %v, and %d origin(s) are kept", err, kept())
	}

	onLinuxWith(t, &stagedNodeEndings{verdict: nodeending.Proved})

	if _, err := run(); err == nil || !strings.Contains(err.Error(), "name the one origin") {
		t.Fatalf("a forget naming no origin answered %v", err)
	}

	out, err := run(origin)
	if err != nil || !strings.Contains(out, "ceph:other/billet-cache") || !strings.Contains(out, "Nothing was released") ||
		kept() != 0 {
		t.Fatalf("the forget answered %v and printed %q, with %d origin(s) kept", err, out, kept())
	}
}
