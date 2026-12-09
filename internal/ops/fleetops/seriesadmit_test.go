package fleetops

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/usage"
)

// A READER WHO MAY NOT SEE A JOB LEARNS NOTHING OF ITS SERIES, ITS FAILURES
// INCLUDED, and a reader who may is shown the series the ledger holds, or a
// refusal where it could not be read, never a series of what could be.
//
// The job's series row is broken once its series has been read whole, and its
// usage made unreadable, so that reading either fails: Admit is asked before
// either is read, so a refused reader gets ErrNotAdmitted and never that failure.
func TestASeriesReaderIsAdmittedBeforeTheSeriesIsRead(t *testing.T) {
	t.Parallel()

	points := []usage.Point{
		{OffsetMillis: 0, CPUUsage: 0, MemoryCurrent: 100 << 20},
		{OffsetMillis: 1000, CPUUsage: 400_000, MemoryCurrent: 120 << 20, DiskWrite: 4096},
		{OffsetMillis: 2000, CPUUsage: 900_000, MemoryCurrent: 110 << 20, DiskWrite: 8192},
	}
	stateDir := t.TempDir()
	lease := seedJob(t, stateDir, jobSeed{requestID: 9, job: &alloc.HistoryJob{
		JobID: "61001", Owner: "acme", Repository: "api", Event: "push",
		WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", Name: "test",
	}, usage: &alloc.JobUsage{Source: alloc.UsageSourceHost, Samples: 3, IntervalMillis: 1000,
		Unmeasured: []string{alloc.UsageNet, alloc.UsageEnergy}},
		series: clockedSeriesOf(t, points)})

	seedLedger(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the ledger: %v", err)
		}
	})
	tier := config.Tier{
		Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu:24.04",
	}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	admit := func(string) bool { return true }
	s, err := jobrecord.ReadSeries(t.Context(), a, lease, admit)
	if err != nil {
		t.Fatalf("ReadSeries: %v", err)
	}
	if s.Unavailable != "" || len(s.Points) != 3 || s.Samples != 3 || !s.StartedAt.Equal(pageStart) ||
		s.IntervalMillis != 1000 || len(s.Unmeasured) != 2 || s.Unmeasured[0] != alloc.UsageNet {
		t.Fatalf("series = %+v", s)
	}
	if p := s.Points[2]; p.OffsetMillis != 2000 || p.CPUMicros != 900_000 || p.MemoryBytes != 110<<20 ||
		p.DiskWriteBytes != 8192 {
		t.Errorf("last point = %+v; want the ledger's", p)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE job_series SET series = 'nope!' WHERE lease_id = $1`, lease); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `ALTER TABLE job_usage RENAME TO job_usage_gone`)

		return err
	}); err != nil {
		t.Fatalf("break the series row and the usage: %v", err)
	}

	var asked []string
	refuse := func(repo string) bool {
		asked = append(asked, repo)

		return false
	}
	if _, err := jobrecord.ReadSeries(t.Context(), a, lease, refuse); !errors.Is(err, jobrecord.ErrNotAdmitted) {
		t.Errorf("a refused reader got %v, not ErrNotAdmitted", err)
	}
	if len(asked) != 1 || asked[0] != "acme/api" {
		t.Errorf("Admit was asked about %q, not once about the job's repository", asked)
	}

	if _, err := jobrecord.ReadSeries(t.Context(), a, lease, admit); err == nil || errors.Is(err, jobrecord.ErrNotAdmitted) {
		t.Errorf("a read of a broken series row: %v, not the read's failure", err)
	}
	if _, err := jobrecord.ReadSeries(t.Context(), a, "0123456789abcdef0123456789abcdef", admit); !errors.Is(err,
		alloc.ErrLeaseNotFound) {
		t.Errorf("a lease never assigned: %v, not ErrLeaseNotFound", err)
	}
}

// A SERIES DELETED PAST THE RETENTION IS SAID AS DELETED, never as never sent.
func TestARetiredJobsSeriesSaysItWasRetired(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	lease := seedJob(t, stateDir, jobSeed{requestID: 9, job: &alloc.HistoryJob{
		JobID: "61001", Owner: "acme", Repository: "api", Event: "push",
		WorkflowRef: "acme/api/.github/workflows/ci.yml@refs/heads/main", Name: "test",
	}, usage: &alloc.JobUsage{Source: alloc.UsageSourceHost, Samples: 1, IntervalMillis: 1000,
		Unmeasured: []string{alloc.UsageEnergy}}, series: clockedSeriesOf(t, []usage.Point{{OffsetMillis: 0}, {OffsetMillis: 1000}})})
	retireEveryJob(t, stateDir, lease)

	seedLedger(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the ledger: %v", err)
		}
	})
	tier := config.Tier{
		Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 2, Memory: 8 * config.GiB, Image: "ubuntu:24.04",
	}
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	s, err := jobrecord.ReadSeries(t.Context(), a, lease, func(string) bool { return true })
	if err != nil {
		t.Fatalf("ReadSeries: %v", err)
	}
	if !strings.HasPrefix(s.Unavailable, "retired ") || !strings.Contains(s.Unavailable, "server.job_detail_retention") ||
		len(s.Points) != 0 {
		t.Errorf("series = %+v; want it said as retired past the retention", s)
	}
}
