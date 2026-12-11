package images

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodecontracts"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/store/ceph"
)

// A SPLIT DEPLOYMENT'S REAP IS PROVED FROM THE PROOF ITS CONTROLLER WROTE (#1710): a proof of this
// host's deployment whose every node speaks the contract kept lets the removal through without the
// word; a node below it refuses even with the word; a proof too old, or another deployment's, is
// could-not-tell, which refuses without the word and is covered by it.
func TestASplitDeploymentsReapIsProvedFromItsControllersProof(t *testing.T) {
	t.Parallel()

	now := time.Now()
	here, there := strings.Repeat("a", 32), strings.Repeat("b", 32)

	reap := func(t *testing.T, nodes []nodecontracts.Node, deployment string, read time.Time, word int,
	) (*fakeReapStore, string, error) {
		t.Helper()

		f := newReapFixture(t)
		f.cfg.Node.StateDir = t.TempDir()

		if _, err := state.AdoptDeploymentID(f.cfg.Node.StateDir, here); err != nil {
			t.Fatal(err)
		}

		f.store.generations = []ceph.Generation{{Name: "g20261204000000"}, {Name: "g20260821000000"}}
		f.store.verified = map[string]bool{"g20261204000000": true, "g20260821000000": true}
		f.store.contracts = map[string]string{"g20261204000000": "10", "g20260821000000": "9"}

		var doc bytes.Buffer
		if err := nodecontracts.Write(&doc, nodecontracts.Document{Deployment: deployment, Epoch: 7, Read: read, Nodes: nodes}); err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(t.TempDir(), "proof.json")
		if err := os.WriteFile(path, doc.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, f.store, f.cfg, "ubuntu-2404-x64",
			f.kernelDir, ceph.Retention{Keep: 3, ContractsBelow: 10}, word, path, false)

		return f.store, out.String(), err
	}

	proved := []nodecontracts.Node{{Name: "a", Provider: "firecracker", Contract: "10", Live: true}}

	store, out, err := reap(t, proved, here, now.Add(-time.Minute), 0)
	if err != nil || !store.called("Reap") || !strings.Contains(out, "  proved  a speaks guest contract 10") ||
		!strings.Contains(out, "by the proof") {
		t.Errorf("a proof of every node: %v, reaped %t, said:\n%s\nwant the removal without the word", err,
			store.called("Reap"), out)
	}

	// WHAT IT STOOD ON, HANDED TO THE STORE TO RECORD ON THE IMAGE.
	if r := store.retention.Reason; !strings.Contains(r, `"below":10`) || !strings.Contains(r, `"proved_by":"a proof"`) ||
		!strings.Contains(r, `"covered":[]`) || !strings.Contains(r, `"sha256":"`) || !strings.Contains(r, `"read":"`) {
		t.Errorf("the reap's record is %q, want it proved by the proof it names, the word covering nothing", r)
	}

	below := append([]nodecontracts.Node{{Name: "late", Provider: "firecracker", Contract: "9", Live: true}}, proved...)
	if store, out, err := reap(t, below, here, now.Add(-time.Minute), 10); err == nil || store.called("Reap") {
		t.Errorf("a proof naming a node below: %v, reaped %t, said:\n%s\nwant refused, word or not", err,
			store.called("Reap"), out)
	}

	for name, c := range map[string]struct {
		deployment string
		read       time.Time
	}{
		"too old":              {here, now.Add(-nodecontracts.MaxAge - time.Minute)},
		"another deployment's": {there, now.Add(-time.Minute)},
	} {
		if store, out, err := reap(t, proved, c.deployment, c.read, 0); err == nil || store.called("Reap") {
			t.Errorf("%s, without the word: %v, reaped %t, said:\n%s\nwant could-not-tell, refused", name, err,
				store.called("Reap"), out)
		}

		if store, out, err := reap(t, proved, c.deployment, c.read, 10); err != nil || !store.called("Reap") ||
			!strings.Contains(out, "covered by --no-node-runs-below 10") ||
			!strings.Contains(store.retention.Reason, `"proved_by":"nothing it could read"`) ||
			!strings.Contains(store.retention.Reason, `"covered":["every node"]`) {
			t.Errorf("%s, with the word: %v, reaped %t, said:\n%s\nwant it covered by the word", name, err,
				store.called("Reap"), out)
		}
	}
}

// A CONFIG THAT OPENS THE LEDGER IS PROVED FROM IT, NEVER A PROOF (#1710).
func TestAConfigThatOpensTheLedgerTakesNoProof(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{}, Node: &config.NodeConfig{Provider: config.ProviderFirecracker},
		Tiers: []config.Tier{{Label: "small"}}}

	err := checkReapFlags(flag.NewFlagSet("reap", flag.ContinueOnError), cfg, reapFlags{contractsBelow: 9,
		proof: "contracts.json"})
	if err == nil || !strings.Contains(err.Error(), "which proves the nodes itself") {
		t.Errorf("checkReapFlags with a ledger and a proof = %v, want it refused", err)
	}
}
