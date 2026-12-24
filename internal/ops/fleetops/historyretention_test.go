package fleetops

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/state"
)

// withHistoryRetention rewrites a config's server block to keep jobs for 90 days.
func withHistoryRetention(t *testing.T, cfg string, exported string) {
	t.Helper()

	body, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("read the config: %v", err)
	}
	set := bytes.Replace(body, []byte("\nserver:\n"),
		[]byte("\nserver:\n  job_history_retention: 2160h\n  job_history_exported: "+exported+"\n"), 1)
	if bytes.Equal(set, body) {
		t.Fatal("the config has no server block to set")
	}
	if err := os.WriteFile(cfg, set, 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}
}

// onLedger opens the ledger for fn alone, as a control plane between two commands does.
func onLedger(t *testing.T, stateDir string, fn func(db *state.DB)) {
	t.Helper()

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	fn(db)
	if err := db.Close(); err != nil {
		t.Fatalf("close the ledger: %v", err)
	}
}

func execLedger(t *testing.T, db *state.DB, stmt string, args ...any) {
	t.Helper()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), stmt, args...)

		return err
	}); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// ageJobs moves every finished job's times back by d.
func ageJobs(t *testing.T, stateDir string, d time.Duration) {
	t.Helper()

	onLedger(t, stateDir, func(db *state.DB) {
		at := time.Now().Add(-d).UTC().Format(time.RFC3339Nano)
		execLedger(t, db, `UPDATE job_history SET queued_at = $1, finished_at = $2`, at, at)
	})
}

// retentionOf is `billet jobs retention --json`.
func retentionOf(t *testing.T, args ...string) retentionPreview {
	t.Helper()

	env, out := bufferedEnv()
	if err := Jobs(t.Context(), env, append([]string{"retention", "--json"}, args...)); err != nil {
		t.Fatalf("billet jobs retention %v: %v", args, err)
	}
	var got retentionPreview
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}

	return got
}

// THE PREVIEW AND THE CONFIRMATION, as an operator meets them: a retention not set is
// tried with --older-than and deletes nothing; an exported one holds every job until
// `billet usage confirm` takes the export's own cursor; and what is refused confirms
// nothing.
func TestARetentionIsPreviewedAndAnExportConfirmed(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	finishUsageLeases(t, stateDir, 3)
	ageJobs(t, stateDir, 100*24*time.Hour)
	records := exportUsage(t, cfg, "", "10")

	env, _ := bufferedEnv()
	if err := Jobs(t.Context(), env, []string{"retention", "--config", cfg}); err == nil ||
		!strings.Contains(err.Error(), "is not set") {
		t.Errorf("with no retention: %v, want told none is set", err)
	}
	if err := Jobs(t.Context(), env, []string{"retention", "--config", cfg, "--older-than", "24h"}); err == nil ||
		!strings.Contains(err.Error(), "60 days") {
		t.Errorf("a day's retention: %v, want refused", err)
	}
	if got := retentionOf(t, "--config", cfg, "--older-than", "2160h"); got.Deletable != 3 || got.Set || got.Oldest == "" {
		t.Errorf("tried, the preview is %+v, want 3 jobs to go", got)
	}
	if got := retentionOf(t, "--config", cfg, "--older-than", "2640h"); got.Deletable != 0 || got.OldEnough != 0 {
		t.Errorf("110 days' preview is %+v, want nothing", got)
	}

	if got := retentionOf(t, "--config", cfg, "--older-than", "2160h", "--exported"); got.Hold != "usage-unconfirmed" {
		t.Errorf("tried as exported, the preview is %+v, want it held", got)
	}

	withHistoryRetention(t, cfg, "true")
	if got := retentionOf(t, "--config", cfg); got.Hold != "usage-unconfirmed" || got.Deletable != 0 ||
		got.OldEnough != 3 || !got.Set {
		t.Errorf("before any confirmation the preview is %+v, want all three held", got)
	}

	for _, tc := range []struct{ cursor, says string }{
		{"", "usage: billet usage confirm"},
		{"yesterday", "not a cursor this billet wrote; nothing was confirmed"},
		{strings.Replace(records[1].Cursor, ".2.", ".3.", 1), "is not the one the cursor names"},
	} {
		err := Usage(t.Context(), env, []string{"confirm", "--config", cfg, "--cursor", tc.cursor})
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("confirming %q: %v, want it to say %q", tc.cursor, err, tc.says)
		}
	}
	if got := retentionOf(t, "--config", cfg); got.Hold != "usage-unconfirmed" {
		t.Errorf("a refused confirmation left %+v", got)
	}

	out := new(bytes.Buffer)
	env.Stdout = out
	if err := Usage(t.Context(), env, []string{"confirm", "--config", cfg, "--cursor", records[2].Cursor}); err != nil {
		t.Fatalf("billet usage confirm: %v", err)
	}
	if !strings.Contains(out.String(), "up to 3 is stored") {
		t.Errorf("confirm said %q", out)
	}
	if got := retentionOf(t, "--config", cfg); got.Hold != "" || got.Deletable != 2 || got.Unconfirmed != 0 ||
		got.ConfirmedAt == "" {
		t.Errorf("confirmed up to the third, the preview is %+v, want the two before it to go", got)
	}

	out.Reset()
	if err := Jobs(t.Context(), env, []string{"retention", "--config", cfg}); err != nil {
		t.Fatalf("billet jobs retention: %v", err)
	}
	for _, want := range []string{"90 days", "old enough    3", "unconfirmed   0", "would delete  2, finished ", "would keep    1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the text preview lacks %q:\n%s", want, out)
		}
	}
	if n := len(exportUsage(t, cfg, "", "10")); n != 3 {
		t.Errorf("%d records left after previews alone, want 3", n)
	}
}

// A JOB NO RECORD WAS FOUND OF is said not to be in the history kept, where one is set,
// and never to have existed; without a retention nothing is said of one.
func TestAnUnknownJobIsSaidNotToBeInTheHistoryKept(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	fakeJobsGitHub(t, noJobs)
	const says = "not in the history this deployment keeps (90 days)"
	asked := [][]string{{strings.Repeat("ab", 16)}, {"--run", "31337"}}

	show := func(args []string) error {
		env, _ := bufferedEnv()

		return Jobs(t.Context(), env, append([]string{"show", "--config", cfg}, args...))
	}
	for _, args := range asked {
		if err := show(args); err == nil || strings.Contains(err.Error(), "deployment keeps") {
			t.Errorf("with no retention, %v: %v", args, err)
		}
	}
	withHistoryRetention(t, cfg, "false")
	for _, args := range asked {
		if err := show(args); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%v: %v, want it to say %q", args, err, says)
		}
	}
}

// AN EXPORT FROM THE BEGINNING SAYS WHAT IS MISSING FROM IT, on standard error, where a
// program reading the records does not meet it.
func TestAnExportSaysWhatTheRetentionDeleted(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	finishUsageLeases(t, stateDir, 2)

	first := exportUsage(t, cfg, "", "1")[0].Cursor
	export := func(more ...string) string {
		env, _ := bufferedEnv()
		errs := new(bytes.Buffer)
		env.Stderr = errs
		if err := Usage(t.Context(), env, append([]string{"export", "--config", cfg, "--json"}, more...)); err != nil {
			t.Fatalf("billet usage export: %v", err)
		}

		return errs.String()
	}
	if said := export(); strings.Contains(said, "deleted") {
		t.Errorf("with nothing deleted, the export said %q", said)
	}
	onLedger(t, stateDir, func(db *state.DB) {
		execLedger(t, db, `INSERT INTO job_history_trims (id, jobs, first_at, last_at, finished_through, usage_through)
			VALUES (1, 7, $1, $1, $1, 7)`, "2026-06-01T00:00:00Z")
	})
	if said := export(); !strings.Contains(said, "7 older records are not here") {
		t.Errorf("the export said %q, want the 7 deleted records named", said)
	}
	env, stdout := bufferedEnv()
	if err := Jobs(t.Context(), env, []string{"stats", "--config", cfg, "--since", "365d", "--json"}); err != nil ||
		!strings.Contains(stdout.String(), `"deleted_through": "2026-06-01T00:00:00Z"`) {
		t.Errorf("the statistics do not say what was deleted (%v):\n%s", err, stdout)
	}
	if said := export("--since", first); strings.Contains(said, "deleted") {
		t.Errorf("an export resumed past them said %q", said)
	}
}

// A WINDOW A RETENTION DELETED JOBS FROM IS PARTIAL, and says why; one it did not is not.
func TestStatsSayWhichWindowTheRetentionShortened(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		ago               time.Duration
		current, previous bool
	}{
		"before both":     {ago: 91 * day},
		"in the previous": {ago: 60 * day, previous: true},
		"in both":         {ago: 10 * day, current: true, previous: true},
	} {
		r := jobStatsOf(statsQuery{Window: 45 * day, Now: now}, statsFacts{deletedThrough: now.Add(-tc.ago)})
		if r.Partial != tc.current || r.PreviousPartial != tc.previous {
			t.Errorf("%s: partial %v and %v, want %v and %v", name, r.Partial, r.PreviousPartial, tc.current, tc.previous)
		}
		if said := strings.Contains(statsPartial(&r), "job_history_retention deleted jobs"); said != tc.previous {
			t.Errorf("%s: the report says %q", name, statsPartial(&r))
		}
	}

	a := fixedAllocator(t, nil)
	if r, err := buildJobStats(t.Context(), a, statsQuery{Window: 45 * day, Now: now}); err != nil || r.PreviousPartial {
		t.Errorf("with nothing deleted, partial is %v (%v)", r.PreviousPartial, err)
	}
}
