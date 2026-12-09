package fleetops

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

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

// AN IDLE HOST'S DRAIN WITH --wait IS NOT DRAINED ON THE LEDGER'S WORD (#1673): holding nothing
// and having proved nothing, it times out at 2 saying it could not tell; once the host's own
// answers span the grace, it is drained. A host never registered is refused; the deployment's
// own flags are refused with --node rather than ignored, each saying why.
func TestADrainOfOneHostIsDrainedOnlyOnItsProofAndRefusesTheDeploymentsFlags(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	a := cordonFixtureAllocator(t, db, cfg)
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "idle-host", Provider: config.ProviderDocker, VCPU: 4, Memory: 8 * config.GiB,
		WireMin: 12, WireMax: alloc.BarrierWireVersion, WireVersion: alloc.BarrierWireVersion,
	}); err != nil {
		t.Fatal(err)
	}

	env, out := captureEnv()
	err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "idle-host", "--wait", "--timeout", "1ms"})
	if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != 2 ||
		!strings.Contains(coded.Msg, "could not tell whether it is drained") ||
		!strings.Contains(coded.Msg, "has not yet said it runs nothing") {
		t.Fatalf("an idle host that proved nothing answered %v, want exit 2 saying it could not tell", err)
	}
	if strings.Contains(out.String(), "Drained:") {
		t.Fatalf("an idle host that proved nothing was called drained: %q", out.String())
	}

	// ITS OWN PROOF: two empty answers spanning the grace, under its cordon and fence.
	held, err := a.NodeDrainState(t.Context(), "idle-host")
	if err != nil || !held.Cordoned {
		t.Fatalf("the host reads %+v, %v; want cordoned", held, err)
	}
	fence, found, err := a.NodeFenceOf(t.Context(), "idle-host")
	if err != nil || !found {
		t.Fatalf("NodeFenceOf: %v, %v", found, err)
	}
	asked := time.Now()
	for _, at := range []time.Time{asked, asked.Add(alloc.CordonProofSpan + time.Second)} {
		if err := a.RecordCordonClearance(t.Context(), alloc.CordonClearanceObservation{
			Node: "idle-host", CordonedAt: held.CordonedAt, Fence: fence, Empty: true, AskedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	env, out = captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "idle-host", "--wait", "--timeout", "30s"}); err != nil {
		t.Fatalf("a host that proved it runs nothing answered %v", err)
	}
	if !strings.Contains(out.String(), "Drained: idle-host holds no lease and no workspace compute, and has said") {
		t.Fatalf("the drain said %q", out.String())
	}

	env, _ = captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "nobody"}); !errors.Is(err, alloc.ErrNodeNotCordonable) {
		t.Fatalf("a host never registered answered %v", err)
	}

	for _, refused := range []struct {
		flags []string
		says  string
	}{
		{[]string{"--reason", "x"}, "--reason is the deployment seal's"},
		{[]string{"--wait", "--without-compute-proof"}, "--without-compute-proof is the deployment drain's"},
		{[]string{"--cut-holds"}, "--cut-holds is the deployment drain's"},
		{[]string{"--timeout", "1m"}, "--timeout only applies to --wait"},
	} {
		env, _ = captureEnv()
		args := append([]string{"--config", cfgPath, "--node", "idle-host"}, refused.flags...)
		if err := Drain(t.Context(), env, args); err == nil || !strings.Contains(err.Error(), refused.says) {
			t.Errorf("drain --node %v answered %v, want %q", refused.flags, err, refused.says)
		}
	}
}

// WHY A HOST IS NOT DRAINED IS SAID, AND EVERY ANSWER BUT A LEASE IS COULD-NOT-TELL.
func TestNotDrainedSaysWhy(t *testing.T) {
	for _, c := range []struct {
		held alloc.NodeDrain
		says string
	}{
		{alloc.NodeDrain{Live: true, Leases: 2}, "still holds 2 lease(s)"},
		{alloc.NodeDrain{Live: false}, "it is not in contact"},
		{alloc.NodeDrain{Live: true, WireVersion: alloc.BarrierWireVersion - 1}, "below the"},
		{alloc.NodeDrain{Live: true, WireVersion: alloc.BarrierWireVersion}, "has not yet said it runs nothing"},
	} {
		got := notDrainedWhy("h", c.held)
		if !strings.Contains(got, c.says) {
			t.Errorf("%+v says %q, want %q", c.held, got, c.says)
		}
		if c.held.Leases == 0 && !strings.Contains(got, "could not tell") {
			t.Errorf("%+v says %q, which is not could-not-tell", c.held, got)
		}
	}
}
