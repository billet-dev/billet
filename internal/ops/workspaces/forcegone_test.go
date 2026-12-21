package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// force-gone SAYS IT LEADS TO A DELETION WHERE IT IS ASKED (#2336), and what a VMM still running would lose; one that
// left no disk another host could discard says nothing of one.
func TestForceGoneSaysTheRootDiskGoes(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	printForcedGone(&out, workspace.Compute{ID: "c1", Node: "h1", StoreID: "ceph:fsid/pool",
		Provider: config.ProviderFirecracker, Phase: workspace.PhaseGone, GoneProof: workspace.ProofOperatorForced})

	for _, want := range []string{"Released compute c1 on h1", "Its root disk will be discarded from ceph:fsid/pool",
		"its checkout is kept", "that VMM loses its root disk: power the host off"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("force-gone said %q, want it to say %q", out.String(), want)
		}
	}

	out.Reset()
	printForcedGone(&out, workspace.Compute{ID: "c1", Node: "h1", StoreID: "lambda-microvm:1:us",
		Provider: config.ProviderLambdaMicroVM, Phase: workspace.PhaseGone, GoneProof: workspace.ProofOperatorForced})

	if strings.Contains(out.String(), "discarded") {
		t.Errorf("a compute with no root disk was said to lose a disk: %q", out.String())
	}
}
