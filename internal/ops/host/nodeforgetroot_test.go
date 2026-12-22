package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeending"
)

// A ROOT IS FORGOTTEN ONLY ON A NODE THAT IS STOPPED AND DRAINED, OF ONE LEASE (#1383): a node its own
// ending record does not prove stopped and drained asks nothing; once it is, the lease named is asked,
// the store it was kept for is said, and nothing is said discarded; a refusal is the command's.
func TestAForgetRootIsAskedOnlyOfAStoppedDrainedNode(t *testing.T) {
	cfgPath := writeNodeMemoryConfig(t, "")

	const lease = "billet-0123456789abcdef"

	var (
		asked  []string
		refuse error
	)

	forget := func(_ context.Context, _ *config.Config, name string) (string, error) {
		asked = append(asked, name)

		return "ceph:other/billet-cache", refuse
	}

	run := func(args ...string) (string, error) {
		var out bytes.Buffer

		err := nodeForgetRoot(t.Context(), cli.Env{Stdout: &out, Stderr: io.Discard},
			append([]string{"--config", cfgPath}, args...), forget)

		return out.String(), err
	}

	onLinuxWith(t, &stagedNodeEndings{verdict: nodeending.Unproved})

	if _, err := run(lease); err == nil || !strings.Contains(err.Error(), "not proved stopped and drained") ||
		len(asked) != 0 {
		t.Fatalf("a node not proved stopped answered %v, and asked %v", err, asked)
	}

	onLinuxWith(t, &stagedNodeEndings{verdict: nodeending.Proved})

	if _, err := run(); err == nil || !strings.Contains(err.Error(), "name the one lease") || len(asked) != 0 {
		t.Fatalf("a forget naming no lease answered %v, and asked %v", err, asked)
	}

	out, err := run(lease)
	if err != nil || len(asked) != 1 || asked[0] != lease || !strings.Contains(out, "ceph:other/billet-cache") ||
		!strings.Contains(out, "Nothing was discarded") {
		t.Fatalf("the forget answered %v, asked %v and printed %q", err, asked, out)
	}

	refuse = errors.New("a jail of it is still there")

	if _, err := run(lease); !errors.Is(err, refuse) {
		t.Fatalf("a refused forget answered %v, want the refusal", err)
	}
}
