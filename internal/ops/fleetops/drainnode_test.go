package fleetops

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

func captureEnv() (cli.Env, *bytes.Buffer) {
	var out bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}, &out
}

func cordonFixtureAllocator(t *testing.T, db *state.DB, cfg *config.Config) *alloc.Allocator {
	t.Helper()

	a, err := alloc.New(db, alloc.Limits{
		MaxVCPU: cfg.Server.MaxVCPU, MaxMemory: cfg.Server.MaxMemory, Nodes: cfg.NodePolicies(),
	}, cfg.Tiers)
	if err != nil {
		t.Fatalf("allocator: %v", err)
	}

	return a
}

// A HOST'S DRAIN CORDONS IT WITHOUT SEALING THE DEPLOYMENT, SAYS WHAT IT STILL HOLDS, AND
// WITH --wait IS NOT DRAINED WHILE A LEASE IS THERE (#1673); resume --node clears the cordon.
func TestADrainOfOneHostCordonsItAndSealsNothing(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	outstandingLease(t, db, cfg)

	env, out := captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host"}); err != nil {
		t.Fatalf("drain --node: %v", err)
	}
	if adm := admissionNow(t, db); adm.Mode != state.AdmissionOpen {
		t.Fatalf("a host's drain sealed the deployment: %+v", adm)
	}
	if !strings.Contains(out.String(), "Cordoned drain-host") || !strings.Contains(out.String(), "still holds 1 lease(s)") {
		t.Fatalf("the drain said %q", out.String())
	}

	a := cordonFixtureAllocator(t, db, cfg)
	held, err := a.NodeDrainState(t.Context(), "drain-host")
	if err != nil || !held.Cordoned {
		t.Fatalf("the host reads %+v, %v; want cordoned", held, err)
	}

	env, _ = captureEnv()
	err = Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host", "--wait", "--timeout", "1ms"})
	if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != 2 {
		t.Fatalf("a wait that timed out with a lease there answered %v, want exit 2", err)
	}

	env, out = captureEnv()
	if err := Resume(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host"}); err != nil {
		t.Fatalf("resume --node: %v", err)
	}
	if !strings.Contains(out.String(), "Resumed drain-host") {
		t.Fatalf("the resume said %q", out.String())
	}
	if held, err := a.NodeDrainState(t.Context(), "drain-host"); err != nil || held.Cordoned {
		t.Fatalf("a resumed host reads %+v, %v", held, err)
	}

	env, out = captureEnv()
	if err := Resume(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host"}); err != nil ||
		!strings.Contains(out.String(), "was not cordoned") {
		t.Fatalf("resuming a host not cordoned answered %v, said %q", err, out.String())
	}
}

// AN IDLE HOST'S DRAIN WITH --wait IS DRAINED AT ONCE; A HOST NEVER REGISTERED IS REFUSED; THE
// DEPLOYMENT'S OWN FLAGS ARE REFUSED WITH --node RATHER THAN IGNORED.
func TestADrainOfOneHostIsDrainedWhenIdleAndRefusesTheDeploymentsFlags(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	a := cordonFixtureAllocator(t, db, cfg)
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "idle-host", Provider: config.ProviderDocker, VCPU: 4, Memory: 8 * config.GiB,
	}); err != nil {
		t.Fatal(err)
	}

	env, out := captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "idle-host", "--wait"}); err != nil {
		t.Fatalf("an idle host's drain answered %v", err)
	}
	if !strings.Contains(out.String(), "Drained: idle-host holds no lease and no workspace compute") {
		t.Fatalf("the drain said %q", out.String())
	}

	env, _ = captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "nobody"}); !errors.Is(err, alloc.ErrNodeNotCordonable) {
		t.Fatalf("a host never registered answered %v", err)
	}

	for _, flag := range [][]string{{"--reason", "x"}, {"--wait", "--without-compute-proof"}, {"--cut-holds"}} {
		env, _ = captureEnv()
		args := append([]string{"--config", cfgPath, "--node", "idle-host"}, flag...)
		if err := Drain(t.Context(), env, args); err == nil {
			t.Errorf("drain --node %v was accepted", flag)
		}
	}
}
