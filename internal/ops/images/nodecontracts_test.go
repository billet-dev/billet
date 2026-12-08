package images

import (
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// THE REAP READS THE NODES' CONTRACTS FROM THE LEDGER ITS CONFIG NAMES (#1555), read-only, as the
// registrations wrote them: a reader that always failed would make every reap need the word,
// and nothing else would notice.
func TestTheReapReadsTheNodesContractsFromTheLedger(t *testing.T) {
	t.Parallel()

	dir := ledgertest.Dir(t)

	db, err := state.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	for _, reg := range []alloc.NodeRegistration{
		{Name: "fc1", Provider: config.ProviderFirecracker, VCPU: 2, Memory: 8 * config.GiB, GuestContract: "10"},
		{Name: "d1", Provider: config.ProviderDocker, VCPU: 2, Memory: 8 * config.GiB},
	} {
		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode(%s): %v", reg.Name, err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close the ledger: %v", err)
	}

	cfg := &config.Config{Server: &config.ServerConfig{
		StateDir: dir, IdentityDir: dir, MaxVCPU: 8, MaxMemory: 32 * config.GiB,
	}}

	nodes, err := nodeContracts(t.Context(), cfg)
	if err != nil {
		t.Fatalf("nodeContracts: %v", err)
	}

	got := map[string]alloc.NodeGuestContract{}
	for _, n := range nodes {
		got[n.Name] = n
	}

	if fc := got["fc1"]; len(nodes) != 2 || fc.Contract != "10" || fc.Provider != config.ProviderFirecracker || !fc.Live ||
		fc.Decommissioned {
		t.Fatalf("the reap read %+v, want fc1 live at contract 10 beside d1", nodes)
	}

	// AND A CONFIG NAMING NO CONTROL PLANE IS COULD-NOT-TELL, NEVER AN EMPTY FLEET.
	if nodes, err := nodeContracts(t.Context(), &config.Config{}); err == nil {
		t.Fatalf("a config naming no control plane read %+v, want an error", nodes)
	}
}
