package nodeplane

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// A REGISTRATION THE LEDGER REFUSES FOR WHAT IT SAYS STOPS THE NODE (#1727), through the real
// allocator: a docker node reporting a CodeBuild fleet or a CodeBuild registration path, or a node
// naming a provider this billet does not implement, says it again on every attempt, so the plane answers ErrRefused, never a ledger that could not record
// it, which the node would retry for ever.
func TestARegistrationTheLedgerRefusesForWhatItSaysIsRefused(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tier := testTier()
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier},
		alloc.WithClock(func() time.Time { return time.Now().UTC() }))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(a),
		WithTierCatalog([]config.Tier{tier}))

	for name, set := range map[string]func(*nodeapi.RegisterRequest){
		"a fleet":                 func(r *nodeapi.RegisterRequest) { r.CodeBuildFleet = "fleet-1" },
		"a provider billet lacks": func(r *nodeapi.RegisterRequest) { r.Provider = "potato" },
		"a registration path": func(r *nodeapi.RegisterRequest) {
			r.CodeBuildJITParameterPath, r.CodeBuildRegion = "/billet/jit", "us-east-1"
		},
	} {
		req := nodeapi.RegisterRequest{Version: nodeapi.Version, Node: "docker-1", Provider: config.ProviderDocker,
			Deployment: deployment, Incarnation: "docker-1-a", VCPU: 8, Memory: 32 * config.GiB}
		set(&req)

		if _, err := p.Register(t.Context(), req); !errors.Is(err, ErrRefused) ||
			!errors.Is(err, alloc.ErrRegistrationContradicts) {
			t.Errorf("a node reporting %s was answered %v, want ErrRefused for its contradiction", name, err)
		}
	}
}
