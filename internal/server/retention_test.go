package server

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/usage"
)

// THE CONTROL PLANE DELETES JOB DETAIL PAST ITS RETENTION, NUMBERS OLD USAGE AND KEEPS
// RUNS' WINDOWS BESIDE THEIR SERIES (#2104), each as a background loop in Run: what the
// allocator's tests prove works is used.
func TestTheControlPlaneRunsItsLedgerUpkeep(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatalf("parse server.go: %v", err)
	}
	started := map[string]bool{}
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != "Run" || fd.Recv == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Background" {
				return true
			}
			for _, arg := range call.Args {
				if s, ok := arg.(*ast.SelectorExpr); ok {
					started[s.Sel.Name] = true
				}
			}
			return true
		})
	}
	for _, loop := range []string{"retireJobDetail", "numberUsage", "deriveRunWindows"} {
		if !started[loop] {
			t.Errorf("(*Server).Run starts no background loop running %s", loop)
		}
	}
}

// server.job_detail_retention REACHES THE LOOP, and its absence is the default.
func TestTheConfiguredRetentionReachesTheControlPlane(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		key  string
		want time.Duration
	}{
		{"", config.DefaultJobDetailRetention},
		{"168h", 168 * time.Hour},
	} {
		cfg := &config.Config{Server: &config.ServerConfig{JobDetailRetention: tc.key, JobSeriesRetention: tc.key}}
		opts, err := OptionsFromConfig(cfg)
		if err != nil {
			t.Fatalf("OptionsFromConfig(%q): %v", tc.key, err)
		}
		s := New(nil, nil, nil, "test", nil, opts...)
		if s.detailRetention != tc.want {
			t.Errorf("job_detail_retention %q reached the control plane as %s, want %s", tc.key,
				s.detailRetention, tc.want)
		}
		if tc.key != "" && s.seriesRetention != tc.want {
			t.Errorf("job_series_retention %q reached the control plane as %s, want %s", tc.key,
				s.seriesRetention, tc.want)
		}
	}
}

// THE TWO RETENTIONS REACH THE CONTROL PLANE APART (#519), each its own key's or its own default.
func TestTheTwoRetentionsReachTheControlPlaneApart(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		detail, series string
		wantDetail     time.Duration
		wantSeries     time.Duration
	}{
		{"2h", "5h", 2 * time.Hour, 5 * time.Hour},
		{"", "", config.DefaultJobDetailRetention, config.DefaultJobSeriesRetention},
	} {
		cfg := &config.Config{Server: &config.ServerConfig{JobDetailRetention: tc.detail,
			JobSeriesRetention: tc.series}}
		opts, err := OptionsFromConfig(cfg)
		if err != nil {
			t.Fatalf("OptionsFromConfig: %v", err)
		}
		s := New(nil, nil, nil, "test", nil, opts...)
		if s.detailRetention != tc.wantDetail || s.seriesRetention != tc.wantSeries {
			t.Errorf("detail %q and series %q reached the control plane as %s and %s; want %s and %s", tc.detail,
				tc.series, s.detailRetention, s.seriesRetention, tc.wantDetail, tc.wantSeries)
		}
	}
}

// A PASS RETIRES THE DETAIL OF A JOB RECORDED LONGER AGO THAN THE RETENTION,
// and leaves a job inside it alone.
func TestARetentionPassRetiresOnlyWhatIsPastIt(t *testing.T) {
	t.Parallel()

	p := newRunnerlessPool(t, job11)
	runner := p.launchedFor11(t)
	lease, err := p.a.Lease(t.Context(), runner.LeaseID)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	measured := alloc.JobUsage{Source: alloc.UsageSourceHost, Unmeasured: []string{alloc.UsageEnergy},
		Samples: 2, IntervalMillis: 1000, WindowMillis: 2000}
	if err := p.a.RecordLeaseUsage(t.Context(), lease.ID, lease.Epoch, measured,
		&alloc.UsageSeries{Codec: alloc.UsageSeriesCodec, Data: []byte{1}}); err != nil {
		t.Fatalf("RecordLeaseUsage: %v", err)
	}
	if err := p.a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}

	s := New(p.a, &fakeProvisioner{}, nil, "test", nil, WithJobDetailRetention(time.Hour),
		WithJobSeriesRetention(3*time.Hour))
	s.retireJobDetailOnce(t.Context(), time.Now().Add(30*time.Minute))
	if job, err := p.a.Job(t.Context(), lease.ID); err != nil || job.DetailRetiredAt != "" {
		t.Fatalf("a pass inside the retention retired the job (%q, %v)", job.DetailRetiredAt, err)
	}

	// THE SERIES KEEPS ITS OWN RETENTION (#519): past the detail's, inside its own, it stays, whatever
	// either pass does.
	s.retireJobDetailOnce(t.Context(), time.Now().Add(2*time.Hour))
	s.retireJobSeriesOnce(t.Context(), time.Now().Add(2*time.Hour))
	if _, err := p.a.LeaseUsageSeries(t.Context(), lease.ID); err != nil {
		t.Fatalf("a pass inside the series' retention took the series: %v", err)
	}

	s.retirePass(t.Context(), time.Now().Add(4*time.Hour))
	if _, err := p.a.LeaseUsageSeries(t.Context(), lease.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Errorf("a pass past the series' retention left the series: %v", err)
	}
	if job, err := p.a.Job(t.Context(), lease.ID); err != nil || !strings.HasPrefix(job.SeriesRetiredAt, "20") {
		t.Errorf("a pass past the series' retention left series_retired_at %q (%v)", job.SeriesRetiredAt, err)
	}
}

// A PASS NUMBERS MORE THAN ONE BATCH of the leases that finished before there were
// numbers, oldest first, and the next pass has nothing to do.
func TestAPassNumbersFinishedLeasesPastOneBatch(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("billet-4vcpu-a")})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	const leases = usageNumberBatch + 3

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for i := range leases {
			if _, err := tx.ExecContext(t.Context(), fmt.Sprintf(`INSERT INTO job_history
				(lease_id, tier, queued_at, finished_at) VALUES ('%032d', 'billet-4vcpu-a', 't', '%032d')`,
				i, i)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	s := New(a, &fakeProvisioner{}, nil, "test", nil)
	s.numberUsageOnce(t.Context())

	rows, err := db.UsageSince(t.Context(), 0, leases+1)
	if err != nil {
		t.Fatalf("UsageSince: %v", err)
	}
	if len(rows) != leases {
		t.Fatalf("a pass numbered %d leases, want %d", len(rows), leases)
	}
	for i, r := range rows {
		if want := fmt.Sprintf("%032d", i); r.LeaseID != want {
			t.Fatalf("number %d went to %s, want %s", r.Sequence, r.LeaseID, want)
		}
	}

	waiting, err := db.UsageStillNumbering(t.Context())
	if err != nil || waiting {
		t.Fatalf("UsageStillNumbering = %v, %v; nothing is left", waiting, err)
	}

	s.numberUsageOnce(t.Context())

	again, err := db.UsageSince(t.Context(), rows[len(rows)-1].Sequence, 1)
	if err != nil || len(again) != 0 {
		t.Fatalf("a second pass numbered %d more (%v)", len(again), err)
	}
}

// A SWEEP KEEPS THE RUN WINDOW OF EVERY FINISHED JOB WITH A SERIES (#2104), by rightsize's own
// derivation, and says it read to the end; a job with no result yet keeps none, and nothing is
// due after the pass.
func TestASweepKeepsTheRunWindowOfEveryFinishedJob(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("billet-4vcpu-a")})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	at := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	var points []usage.Point
	for i := range 121 {
		points = append(points, usage.Point{OffsetMillis: int64(i) * 5000, CPUUsage: int64(i) * 5_000_000})
	}
	data, _, err := usage.EncodeSeriesGaps(points, at, 1<<20)
	if err != nil {
		t.Fatalf("encode a series: %v", err)
	}
	stamp := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") }
	started, finished := at.Add(time.Minute), at.Add(9*time.Minute)

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for i := range 3 {
			result := stamp(finished)
			if i == 2 {
				result = ""
			}
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, queued_at, started_at, result, result_at)
				VALUES ($1, 'billet-4vcpu-a', 't', $2, 'succeeded', $3)`,
				fmt.Sprintf("%032d", i), stamp(started), result); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_series (lease_id, codec, series)
				VALUES ($1, $2, $3)`, fmt.Sprintf("%032d", i), usage.SeriesCodecGaps,
				base64.StdEncoding.EncodeToString(data)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	s := New(a, &fakeProvisioner{}, nil, "test", nil)
	if next := s.deriveRunWindowsOnce(t.Context(), ""); next != "" {
		t.Errorf("a pass over three series stopped at %q, want past the last", next)
	}

	var kept []string
	if err := db.View(t.Context(), func(q state.Querier) error {
		rows, err := q.QueryContext(t.Context(), `SELECT lease_id, inner_cpu_us FROM job_run_windows ORDER BY lease_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				lease string
				cpu   int64
			)
			if err := rows.Scan(&lease, &cpu); err != nil {
				return err
			}
			kept = append(kept, fmt.Sprintf("%s:%d", lease, cpu))
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("read the kept windows: %v", err)
	}
	want := []string{fmt.Sprintf("%032d:480000000", 0), fmt.Sprintf("%032d:480000000", 1)}
	if strings.Join(kept, ",") != strings.Join(want, ",") {
		t.Errorf("kept %v, want the two finished jobs' eight busy minutes", kept)
	}

	page, err := a.RunWindowsDue(t.Context(), "", 10)
	due := page.Due
	if err != nil || len(due) != 0 {
		t.Errorf("after the pass %d are still due (%v)", len(due), err)
	}
}
