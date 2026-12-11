package node

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// restoringProvider is a fake whose runners may be restored from a golden: what each restore asked,
// and its answer.
type restoringProvider struct {
	*fakeProvider

	restoreErr error
	restored   []provider.Spec
	snapshots  []string
	wanted     []provider.SnapshotEvidence
}

func (p *restoringProvider) Restore(_ context.Context, spec provider.Spec, snapshot string,
	want provider.SnapshotEvidence,
) (*provider.Instance, error) {
	p.restored = append(p.restored, spec)
	p.snapshots = append(p.snapshots, snapshot)
	p.wanted = append(p.wanted, want)

	if p.restoreErr != nil {
		return nil, p.restoreErr
	}

	inst := &provider.Instance{ID: "instance-" + spec.Name, Name: spec.Name, Running: true}
	p.add(inst)

	return inst, nil
}

func testRunnerGolden() *nodeapi.RunnerGolden {
	return &nodeapi.RunnerGolden{ID: "golden-1", Snapshot: "runner-snap", Evidence: nodeapi.SnapshotEvidence{
		Deployment: "dep", Builder: "lease-b", Scope: "runner:billet-2vcpu", Disk: "golden-1@g1",
		Fingerprint: "fp", Record: "rec", State: "state", Memory: "mem",
	}}
}

// A LAUNCH NAMING A GOLDEN RESTORES ITS RUNNER AS A JOB'S FORK, of the snapshot and evidence it names,
// boots nothing cold, and says it was restored.
func TestALaunchNamingAGoldenRestoresItsRunnerAsAJobsFork(t *testing.T) {
	p := &restoringProvider{fakeProvider: &fakeProvider{kind: config.ProviderDocker}}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	report, err := r.LaunchFrom(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"},
		testRunnerGolden())
	if err != nil {
		t.Fatalf("LaunchFrom: %v", err)
	}

	if len(p.restored) != 1 || len(p.launched) != 0 {
		t.Fatalf("restored %d and launched %d, want one restore and no cold boot", len(p.restored), len(p.launched))
	}

	if got := p.restored[0]; !got.Forked || got.Workload != provider.WorkloadJob {
		t.Fatalf("restored a fork %v of workload %q, want a job's fork", got.Forked, got.Workload)
	}

	if p.snapshots[0] != "runner-snap" || p.wanted[0].Fingerprint != "fp" || p.wanted[0].Disk != "golden-1@g1" {
		t.Fatalf("restored snapshot %q with evidence %+v, want the golden's", p.snapshots[0], p.wanted[0])
	}

	if *report != (nodeapi.StartReport{Restored: true, Golden: "golden-1"}) {
		t.Fatalf("report %+v, want restored from golden-1", *report)
	}
}

// A FORK PROVED NEVER RELEASED IS THE ONE FAILURE THAT BOOTS ITS RUNNER COLD, its registration never
// consumed; and the report says why.
func TestARunnerWhoseForkWasNeverReleasedBootsCold(t *testing.T) {
	p := &restoringProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		restoreErr:   errors.Join(errors.New("the hold timed out"), provider.ErrNeverReleased),
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	report, err := r.LaunchFrom(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"},
		testRunnerGolden())
	if err != nil {
		t.Fatalf("LaunchFrom: %v", err)
	}

	if len(p.restored) != 1 || len(p.launched) != 1 {
		t.Fatalf("restored %d and launched %d, want one restore then one cold boot", len(p.restored), len(p.launched))
	}

	if p.launched[0].Forked {
		t.Fatal("the cold boot was asked as a fork")
	}

	if *report != (nodeapi.StartReport{Golden: "golden-1", Cold: nodeapi.StartColdNeverReleased}) {
		t.Fatalf("report %+v, want cold because never released", *report)
	}
}

// ANY OTHER FAILURE OF A RESTORE IS THE LAUNCH'S FAILURE, never a cold boot: a fork that may have been
// released may hold the registration.
func TestARestoreThatFailedOtherwiseBootsNothingCold(t *testing.T) {
	unanswered := errors.New("the release was asked and not answered")
	p := &restoringProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		restoreErr:   unanswered,
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	report, err := r.LaunchFrom(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"},
		testRunnerGolden())
	// HELD IN CUSTODY, as any launch that may have started something is, saying the restore's failure.
	if !errors.Is(err, dispatch.ErrCustody) || !strings.Contains(err.Error(), unanswered.Error()) {
		t.Fatalf("LaunchFrom = %v, want custody saying the restore's own failure", err)
	}

	if len(p.restored) != 1 || len(p.launched) != 0 {
		t.Fatalf("restored %d and booted %d cold, want the one restore and no cold boot after a restore that "+
			"may have released its fork", len(p.restored), len(p.launched))
	}

	if *report != (nodeapi.StartReport{Golden: "golden-1"}) {
		t.Fatalf("report %+v, want the golden named and nothing said of how a runner started that did not", *report)
	}
}

// A NODE WHOSE PROVIDER RESTORES NOTHING BOOTS THE RUNNER COLD, and says so.
func TestALaunchNamingAGoldenOnAProviderThatRestoresNoneBootsCold(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	report, err := r.LaunchFrom(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"},
		testRunnerGolden())
	if err != nil {
		t.Fatalf("LaunchFrom: %v", err)
	}

	if len(p.launched) != 1 || p.launched[0].Forked {
		t.Fatalf("launched %+v, want one cold boot", p.launched)
	}

	if report.Cold != nodeapi.StartColdNoRestorer {
		t.Fatalf("report %+v, want cold for want of a restorer", *report)
	}
}

// A LAUNCH NAMING NO GOLDEN BOOTS COLD, restoring nothing, and reports nothing.
func TestALaunchNamingNoGoldenRestoresNothing(t *testing.T) {
	p := &restoringProvider{fakeProvider: &fakeProvider{kind: config.ProviderDocker}}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	report, err := r.LaunchFrom(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"}, nil)
	if err != nil {
		t.Fatalf("LaunchFrom: %v", err)
	}

	if len(p.restored) != 0 || len(p.launched) != 1 {
		t.Fatalf("restored %d and launched %d, want one cold boot", len(p.restored), len(p.launched))
	}

	if *report != (nodeapi.StartReport{}) {
		t.Fatalf("report %+v, want nothing said", *report)
	}
}

// A FORK REFUSED FOR A STALE GOLDEN BOOTS COLD AND SAYS SO (#939): refused before anything was made, it
// is never released too, and only stale asks for its tier's golden to be built again.
func TestARunnerWhoseGoldenIsStaleBootsColdSayingSo(t *testing.T) {
	p := &restoringProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		restoreErr:   errors.Join(provider.ErrNeverReleased, provider.ErrGoldenStale),
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	report, err := r.LaunchFrom(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"},
		testRunnerGolden())
	if err != nil {
		t.Fatalf("LaunchFrom: %v", err)
	}

	if len(p.launched) != 1 || p.launched[0].Forked {
		t.Fatalf("launched %+v, want one cold boot", p.launched)
	}

	if *report != (nodeapi.StartReport{Golden: "golden-1", Cold: nodeapi.StartColdGoldenStale}) {
		t.Fatalf("report %+v, want cold because its golden is stale", *report)
	}
}

// A STALE REFUSAL WITHOUT ITS PROOF OF NEVER RELEASED BOOTS NOTHING COLD (#939): only that proof permits a
// cold boot, whatever else the refusal says, so a stale golden on a host where something of the lease is
// still found holds the launch as any other failed restore does.
func TestAStaleRefusalWithoutItsProofBootsNothingCold(t *testing.T) {
	p := &restoringProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		restoreErr:   fmt.Errorf("a jail of the lease is still there: %w", provider.ErrGoldenStale),
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	report, err := r.LaunchFrom(t.Context(), assignedLease(t, a), dockerSpec(), Job{RequestID: 11, Event: "push"},
		testRunnerGolden())
	if !errors.Is(err, dispatch.ErrCustody) || !strings.Contains(err.Error(), "a jail of the lease is still there") {
		t.Fatalf("LaunchFrom = %v, want custody saying the restore's own failure", err)
	}

	if len(p.restored) != 1 || len(p.launched) != 0 {
		t.Fatalf("restored %d and booted %d cold, want the one restore and no cold boot", len(p.restored),
			len(p.launched))
	}

	if report.Cold != "" || report.Restored {
		t.Fatalf("report %+v says how a runner started that did not", *report)
	}
}

// A FORK RUNS ON ITS GOLDEN'S ROOT (#1895), built at its tier's disk, so its restore names none, which
// a restore refuses; a cold boot of the same launch, after a fork never released, keeps the tier's disk.
func TestAForkNamesNoDiskAndItsColdBootTheTiers(t *testing.T) {
	p := &restoringProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		restoreErr:   provider.ErrNeverReleased,
	}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	tier := dockerSpec()
	tier.Disk = 80 * config.GiB

	if _, err := r.LaunchFrom(t.Context(), assignedLease(t, a), tier, Job{RequestID: 11, Event: "push"},
		testRunnerGolden()); err != nil {
		t.Fatalf("LaunchFrom: %v", err)
	}

	if len(p.restored) != 1 || p.restored[0].Disk != 0 {
		t.Fatalf("restored %+v, want one restore naming no disk", p.restored)
	}

	if len(p.launched) != 1 || p.launched[0].Disk != tier.Disk {
		t.Fatalf("booted %+v cold, want one at the tier's disk %s", p.launched, tier.Disk)
	}
}
