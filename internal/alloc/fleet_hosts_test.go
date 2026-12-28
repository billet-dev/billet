package alloc

import (
	"database/sql"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// THE FLEET IS EVERY HOST STILL EXPECTED TO ANSWER, WITH WHAT IS CHARGED TO IT (#519 phase 5):
// a job's lease and a workspace's compute each on the host that holds them, apart, their sum
// the deployment's own; a cordoned host said so; a decommissioned one left out.
func TestTheFleetIsEachHostWithWhatIsChargedToIt(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	runningWorkspace(t, a, g, "one")

	// TWO JOBS AND ONE WORKSPACE, so a count of each that swapped the other's fails.
	for request := int64(7); request <= 8; request++ {
		lease, err := a.Reserve(ctx, "small")
		if err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if err := a.Assign(ctx, lease.ID, lease.Epoch, request, request); err != nil {
			t.Fatalf("Assign: %v", err)
		}
		if err := a.Bind(ctx, lease.ID, lease.Epoch, wsHost); err != nil {
			t.Fatalf("Bind: %v", err)
		}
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
	if ws.Provider != config.ProviderFirecracker || ws.VCPU != 8 || ws.JobLeases != 2 || ws.Computes != 1 ||
		ws.CordonedAt != "" {
		t.Errorf("the workspace host = %+v, want 8 vCPU, two jobs' leases and one workspace compute", ws)
	}

	used := usedOf(t, a)
	if ws.ChargedVCPU != used.VCPU || ws.ChargedMemory != used.Memory || ws.ChargedVCPU <= 4 {
		t.Errorf("the host is charged %d vCPU and %s; the deployment %d and %s, two leases' 4 and a workspace's more",
			ws.ChargedVCPU, ws.ChargedMemory, used.VCPU, used.Memory)
	}
}

// A TIER'S QUEUE IS WHAT ITS LISTENER LAST PUBLISHED, and a tier whose listener published
// nothing has no date, never a queue of nothing.
func TestATiersQueueIsWhatItsListenerLastPublished(t *testing.T) {
	ctx := t.Context()

	a, _ := newWorkspaceAllocator(t)
	queues, err := a.TierQueues(ctx)
	if err != nil {
		t.Fatalf("TierQueues: %v", err)
	}
	if len(queues) != 1 || queues[0].Tier != "small" || queues[0].ObservedAt != "" || queues[0].Unreadable {
		t.Fatalf("before any publication: %+v, want small with no date", queues)
	}

	if err := a.RecordListenerCapacity(ctx, "small", ListenerCapacity{Waiting: 3, WaitingSince: "2026-12-11T20:00:00Z",
		HostShortage: true}); err != nil {
		t.Fatalf("RecordListenerCapacity: %v", err)
	}
	queues, err = a.TierQueues(ctx)
	if err != nil {
		t.Fatalf("TierQueues: %v", err)
	}
	if q := queues[0]; q.ObservedAt == "" || q.Unreadable || q.Listener.Waiting != 3 || !q.Listener.HostShortage ||
		q.Listener.WaitingSince != "2026-12-11T20:00:00Z" {
		t.Errorf("after one: %+v", q)
	}

	// A REPORT THAT DOES NOT DECODE IS UNREADABLE, never a queue of nothing.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE listener_capacity SET snapshot = '{"waiting": 3' WHERE tier = 'small'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}
	queues, err = a.TierQueues(ctx)
	if err != nil {
		t.Fatalf("TierQueues: %v", err)
	}
	if q := queues[0]; !q.Unreadable || q.Listener.Waiting != 0 || q.ObservedAt == "" {
		t.Errorf("an undecodable report: %+v, want unreadable, dated, and nothing read from it", q)
	}
}
