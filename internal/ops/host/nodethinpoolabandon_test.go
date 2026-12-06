package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeending"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/thinroot"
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
