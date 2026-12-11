package alloc

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// THE FLEET IS EVERY HOST STILL EXPECTED TO ANSWER, WITH WHAT IS CHARGED TO IT (#519 phase 5):
// a job's lease and a workspace's compute each on the host that holds them, apart, their sum
// the deployment's own; a cordoned host said so; a decommissioned one left out.
func TestTheFleetIsEachHostWithWhatIsChargedToIt(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	runningWorkspace(t, a, g, "one")

	lease, err := a.Reserve(ctx, "small")
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := a.Assign(ctx, lease.ID, lease.Epoch, 7, 1); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if err := a.Bind(ctx, lease.ID, lease.Epoch, wsHost); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	for _, name := range []string{"drained", "gone"} {
		reg := testRegistration(name, config.ProviderDocker)
		reg.VCPU, reg.Memory = 4, 8*config.GiB
		if _, err := a.RegisterNode(ctx, reg); err != nil {
			t.Fatalf("RegisterNode %s: %v", name, err)
		}
	}
	if err := a.CordonNode(ctx, "drained", "ops"); err != nil {
		t.Fatalf("CordonNode: %v", err)
	}
	decommission(t, a, "gone")

	hosts, err := a.FleetHosts(ctx)
	if err != nil {
		t.Fatalf("FleetHosts: %v", err)
	}
	if len(hosts) != 2 || hosts[0].Name != "drained" || hosts[1].Name != wsHost {
		t.Fatalf("hosts = %+v, want drained and %s, sorted, and the decommissioned one left out", hosts, wsHost)
	}

	drained, ws := hosts[0], hosts[1]
	if drained.CordonedAt == "" || drained.VCPU != 4 || drained.Memory != 8*config.GiB || drained.ChargedVCPU != 0 ||
		drained.JobLeases != 0 || drained.Computes != 0 || !drained.Live {
		t.Errorf("the cordoned host = %+v, want cordoned, live, 4 vCPU and 8 GiB, holding nothing", drained)
	}
	if ws.Provider != config.ProviderFirecracker || ws.VCPU != 8 || ws.JobLeases != 1 || ws.Computes != 1 ||
		ws.CordonedAt != "" {
		t.Errorf("the workspace host = %+v, want 8 vCPU, one job's lease and one workspace compute", ws)
	}

	used := usedOf(t, a)
	if ws.ChargedVCPU != used.VCPU || ws.ChargedMemory != used.Memory || ws.ChargedVCPU <= 2 {
		t.Errorf("the host is charged %d vCPU and %s; the deployment %d and %s, a lease's 2 and a workspace's more",
			ws.ChargedVCPU, ws.ChargedMemory, used.VCPU, used.Memory)
	}
}
