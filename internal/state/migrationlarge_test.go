package state

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// A NEW MIGRATION READS NO LARGE TABLE, AND THIS IS WHAT ENFORCES IT (#2598).
//
// A migration runs while the control plane is stopped, so whatever it reads whole is time
// in which no job starts. Migration 183 added one column to job_history: 61 s on a 1.23 GB
// ledger behind a small controller's disk (2026-12-24). Every table here is STRICT, and
// SQLite reads a STRICT table whole to add a column to it.
//
// So a migration may not name a table in largeTables in any statement but a CREATE TABLE
// that refers to it. That is wider than the forms known to be slow (a column, an index, an
// UPDATE, a copy), so a form nobody thought of is refused rather than passed. A new fact
// about a job goes in a table of its own, and work over the old rows goes in small
// transactions after startup, as Server.numberUsage does.
//
// It binds PostgreSQL alike, whose timeline is this one translated statement for statement.
// Measured 2026-12-25 on 300,000 rows of job_history already in memory (PostgreSQL 18):
//
//	                                SQLite    PostgreSQL
//	a column                        755 ms    1 ms
//	a column with a CHECK           746 ms    97 ms
//	an index                        244 ms    97 ms
//	a partial index of no rows      51 ms     37 ms
//	an UPDATE that finds no row     58 ms     66 ms
//	a new table that refers to it   2 ms      2 ms

// largeTables grow with every job, session or event a deployment ever has. The reason says
// what adds a row and whether anything takes one away.
var largeTables = map[string]string{
	"job_history":              "one wide row a job, never deleted",
	"leases":                   "one row a job, never deleted",
	"job_usage":                "one row a job, never deleted",
	"job_identities":           "one row a job GitHub assigned directly, never deleted",
	"pool_slot_identities":     "one row a runner started ahead of its job, never deleted",
	"run_pull_request_reads":   "one row a workflow run, never deleted",
	"run_pull_requests":        "a row for each pull request of a workflow run, deleted only to be read again",
	"job_series":               "one row a job of samples, until its detail is retired",
	"job_run_windows":          "one row a job, until its series is retired",
	"job_guest_reports":        "one row a job and the widest of all, until its detail is retired",
	"job_guest_memory":         "one row a job, until its detail is retired",
	"job_egress":               "one wide row a job, until its detail is retired",
	"job_destinations":         "a row for each address a job reached, until its detail is retired",
	"job_destination_openings": "one row a job, until its detail is retired",
	"job_test_results":         "one wide row a job that ran tests, for its retention",
	"kept_assignments":         "one row a job GitHub assigned, kept past its end",
	"alert_marks":              "a row for each rule a job was judged by, for its retention",
	"alert_outbox":             "one row a notice, for its retention",

	"workspace_computes":             "one row a VM of a workspace, golden or browser session, never deleted",
	"browser_sessions":               "one row a browser session, never deleted",
	"browser_session_egress":         "one row a browser session, deleted by age",
	"browser_session_hosts":          "a row for each host a recorded session reached, for its retention",
	"browser_session_host_records":   "one row a recorded session, for its retention",
	"browser_context_versions":       "one row a saved profile, until its object is gone",
	"browser_keepalive_runs":         "one row a keep-alive's slot, for its retention",
	"application_events":             "one row an action done to or by an application, for its retention",
	"application_event_log":          "one row an event told to an application, for its retention",
	"application_webhook_deliveries": "one row a webhook sent, for its retention",
}

// smallTables hold what a deployment has or what is in flight, so a migration may read one
// whole. Every table is in one map or the other, so a new one is judged when it is added.
var smallTables = map[string][]string{
	"one row, or a few, for the whole deployment": {
		"admission", "compute_barrier", "compute_barrier_nodes", "controller_claim", "controller_retirement",
		"credential_sweeps", "deployment_binding", "force_destroy", "idle_missed", "idle_missed_reads",
		"idle_stop", "listener_capacity", "push_vapid_keys", "release_watermark", "scale_set",
		"schema_migrations", "tier_releases", "usage_sequence",
	},
	"a row for each host, certificate or release, or for what an operator did": {
		"alert_rules", "cache_blocks", "force_destroy_target", "issued_certs",
		"join_tokens", "node_cache_stores", "node_custody_hashes", "node_egress", "node_enrollments",
		"node_fingerprints", "node_inventory", "node_revocations", "nodes", "pool_orders", "rerun_tiers",
		"revoked_certs", "rollout_nodes", "rollouts", "sealing_data_keys", "sealing_events", "sealing_keys",
		"stranded_tiers",
	},
	"what is in flight, gone soon after it ends": {
		"alert_streaks", "browser_live_views", "lease_holds", "pending_completions", "pool_runners",
	},
	"a job billet lost or GitHub stopped offering, which is rare": {
		"job_reruns", "stranded_recoveries",
	},
	"never written": {
		"cache_generations",
	},
	"a row for each application, or for each account it signs in": {
		"application_host_recording", "application_keys", "application_webhooks", "applications",
		"browser_contexts", "browser_keepalive_schedules",
	},
	"a row for each golden an operator builds": {
		"golden_build_outputs", "golden_copies", "golden_rebuilds", "golden_requests", "golden_root_sizes",
		"golden_store_listings", "goldens",
	},
	"a row for each person, or for what a person does by hand": {
		"edge_github_links", "edge_sessions", "edge_token_retired", "edge_tokens", "efs_home_access_points",
		"efs_home_owners", "efs_home_probes", "home_removal_events", "home_removals", "lost_workspace_stores",
		"pull_request_comment_refusals", "pull_request_comments", "push_notified", "push_subscriptions",
		"workspace_compute_homes", "workspace_conversations", "workspace_destroy_proofs", "workspace_dispatches",
		"workspace_generations", "workspace_root_discards", "workspace_schedule_runs", "workspace_schedules",
		"workspace_secret_events", "workspace_secret_repositories", "workspace_secret_sources",
		"workspace_secrets", "workspace_share_events", "workspace_shares", "workspace_task_requests",
		"workspace_tasks", "workspace_views", "workspaces",
	},
}

// lastUnmeasured is the newest migration published before this rule. IT NEVER MOVES.
const lastUnmeasured = 187

// unmeasured are the published migrations that break the rule. Their bytes are frozen in
// every deployment, so they stay; THE LIST IS CLOSED, and a later migration cannot join it.
var unmeasured = []int{
	5, 6, 7, 8, 9, 16, 19, 20, 21, 24, 30, 35, 47, 49, 55, 56, 58, 59,
	61, 62, 63, 64, 65, 67, 68, 69, 71, 72, 74, 78, 81, 84, 85, 102, 113, 124,
	125, 128, 131, 145, 147, 155, 160, 161, 163, 164, 166, 174, 177, 179, 181, 182, 183, 186,
}

// measuredMigration is what lets a migration after lastUnmeasured name a large table: how
// long it took on a ledger of that many rows in the largest table it names, on what, when.
type measuredMigration struct {
	Took time.Duration
	Rows int
	On   string
	Why  string
}

// measured holds the exceptions, by version. A measurement is of the whole migration,
// against at least fewestRows, with nothing of the ledger in memory beforehand: a warm
// scan measured on a developer's disk says nothing of a small controller's.
var measured = map[int]measuredMigration{}

const fewestRows = 1_000_000

// sqlWords is a statement's words in lower case, whatever quotes or comments surround them.
func sqlWords(stmt string) []string {
	return strings.FieldsFunc(strings.ToLower(stmt), func(r rune) bool {
		return r != '_' && (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

// readsLarge says which large table each statement of a migration may read, a line each.
func readsLarge(stmts []string) []string {
	var found []string

	created := map[string]bool{}

	for _, stmt := range stmts {
		words := sqlWords(stmt)

		// A CREATE TABLE reads nothing, whatever it refers to, unless it selects its rows.
		// The table it makes is empty for the rest of this migration.
		if len(words) > 2 && words[0] == "create" && words[1] == "table" && !slices.Contains(words, "select") {
			created[words[2]] = true

			continue
		}

		for _, name := range slices.Sorted(maps.Keys(largeTables)) {
			if slices.Contains(words, name) && !created[name] {
				found = append(found, fmt.Sprintf("%s, %s: %.90s",
					name, largeTables[name], strings.Join(strings.Fields(stmt), " ")))
			}
		}
	}

	return found
}

// refuseMigration says what is wrong with a migration that reads what found says, or "".
func refuseMigration(version int, found []string, exception measuredMigration, excepted bool) string {
	switch {
	case version <= lastUnmeasured && excepted:
		return "is published and needs no measurement"
	case version <= lastUnmeasured:
		return ""
	case len(found) == 0 && excepted:
		return "names no large table, so remove it from measured"
	case len(found) == 0:
		return ""
	case !excepted:
		return fmt.Sprintf("names a table that grows with the deployment's history, and may read all of it "+
			"while no job can start:\n\t%s\nPut a new fact in a table of its own, and work over the old rows "+
			"in small transactions after startup. If it must be here, time it on %d rows or more and add it "+
			"to measured.", strings.Join(found, "\n\t"), fewestRows)
	case exception.Took <= 0 || exception.Rows < fewestRows || exception.On == "" || exception.Why == "":
		return fmt.Sprintf("has a measurement that is incomplete, or of fewer than %d rows: %+v", fewestRows, exception)
	default:
		return ""
	}
}

func TestNoNewMigrationReadsALargeTable(t *testing.T) {
	t.Parallel()

	for _, tl := range []*timeline{sqliteTimeline, pgTimeline} {
		t.Run(tl.engine, func(t *testing.T) {
			t.Parallel()

			var old []int

			for _, m := range loadedTimeline(t, tl) {
				found := readsLarge(m.Stmts)

				if m.Version <= lastUnmeasured && len(found) > 0 {
					old = append(old, m.Version)
				}

				exception, excepted := measured[m.Version]
				if refusal := refuseMigration(m.Version, found, exception, excepted); refusal != "" {
					t.Errorf("migration %d (%s) %s", m.Version, m.Name, refusal)
				}
			}

			if !slices.Equal(old, unmeasured) {
				t.Errorf("the published migrations that name a large table are\n%v, and unmeasured says\n%v",
					old, unmeasured)
			}
		})
	}

	newest := LatestSchemaVersion()
	for version := range measured {
		if version > newest {
			t.Errorf("measured names migration %d, and the newest is %d", version, newest)
		}
	}
}

func TestEveryTableIsLargeOrSmall(t *testing.T) {
	t.Parallel()

	db, err := Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	listed := map[string]int{}
	for name := range largeTables {
		listed[name]++
	}

	for _, names := range smallTables {
		for _, name := range names {
			listed[name]++
		}
	}

	exists := map[string]bool{}

	for object := range schemaObjects(t, t.Context(), db) {
		name, isTable := strings.CutPrefix(object, "table ")
		if !isTable || strings.HasPrefix(name, "sqlite_") {
			continue
		}

		exists[name] = true

		if listed[name] != 1 {
			t.Errorf("table %s is in largeTables and smallTables %d times, want once: say whether it "+
				"grows with the deployment's history", name, listed[name])
		}
	}

	for name := range listed {
		if !exists[name] {
			t.Errorf("table %s is listed and not in the schema", name)
		}
	}
}

func TestAStatementThatMayReadALargeTableIsFound(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		stmts []string
		want  int
	}{
		"a column":                   {[]string{"ALTER TABLE job_history ADD COLUMN x TEXT"}, 1},
		"a quoted name, any case":    {[]string{"alter table \"Job_History\" add column x TEXT"}, 1},
		"a bracketed name":           {[]string{"ALTER TABLE [leases]\n\tADD COLUMN x TEXT"}, 1},
		"a schema's name":            {[]string{"ALTER TABLE main.leases ADD COLUMN x TEXT"}, 1},
		"an index":                   {[]string{"CREATE INDEX i ON job_history(tier)"}, 1},
		"a partial index":            {[]string{"CREATE UNIQUE INDEX i ON leases (id) WHERE tier = 'x'"}, 1},
		"an update":                  {[]string{"UPDATE leases SET tier = 'x'"}, 1},
		"an update with a where":     {[]string{"UPDATE leases SET tier = 'x' WHERE phase = 'busy'"}, 1},
		"a delete":                   {[]string{"DELETE FROM job_usage WHERE node = ''"}, 1},
		"a drop":                     {[]string{"DROP TABLE job_series"}, 1},
		"a small table filled by it": {[]string{"UPDATE nodes SET name = (SELECT MAX(node) FROM leases)"}, 1},
		"a table made from it":       {[]string{"CREATE TABLE x AS SELECT * FROM job_history"}, 1},
		"a comment inside the form":  {[]string{"CREATE /* a */ TABLE x (y TEXT REFERENCES leases(id))"}, 1},
		"a rebuild by copying": {[]string{
			"CREATE TABLE leases_new (id TEXT PRIMARY KEY) STRICT", "INSERT INTO leases_new SELECT id FROM leases",
			"DROP TABLE leases", "ALTER TABLE leases_new RENAME TO leases",
		}, 3},
		"a table not made after all": {[]string{
			"CREATE TABLE IF NOT EXISTS leases (id TEXT)", "CREATE INDEX i ON leases (id)",
		}, 1},

		"a new table that refers to one": {[]string{"CREATE TABLE x (y TEXT REFERENCES leases(id)) STRICT"}, 0},
		"an index on a table just made": {[]string{
			"CREATE TABLE job_series (lease_id TEXT) STRICT", "CREATE INDEX i ON job_series (lease_id)",
		}, 0},
		"a small table":            {[]string{"ALTER TABLE nodes ADD COLUMN x TEXT"}, 0},
		"a name that contains one": {[]string{"CREATE INDEX leases_x ON pool_runners (leases_of)"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := readsLarge(tc.stmts); len(got) != tc.want {
				t.Errorf("found %d, want %d: %q", len(got), tc.want, got)
			}
		})
	}
}

func TestAnExceptionNeedsItsMeasurement(t *testing.T) {
	t.Parallel()

	whole := measuredMigration{Took: time.Second, Rows: fewestRows, On: "a small controller, 2027-01-01", Why: "y"}
	untimed, small, placeless, unexplained := whole, whole, whole, whole
	untimed.Took, small.Rows, placeless.On, unexplained.Why = 0, fewestRows-1, "", ""

	const next = lastUnmeasured + 1

	reads := []string{"job_history"}

	for name, tc := range map[string]struct {
		version   int
		found     []string
		exception measuredMigration
		excepted  bool
		want      string
	}{
		"reads nothing":               {next, nil, measuredMigration{}, false, ""},
		"reads and is not excepted":   {next, reads, measuredMigration{}, false, "names a table that grows"},
		"reads and is measured":       {next, reads, whole, true, ""},
		"no time":                     {next, reads, untimed, true, "incomplete"},
		"too few rows":                {next, reads, small, true, "incomplete"},
		"no host or date":             {next, reads, placeless, true, "incomplete"},
		"no reason":                   {next, reads, unexplained, true, "incomplete"},
		"measured and reads nothing":  {next, nil, whole, true, "remove it from measured"},
		"published":                   {lastUnmeasured, reads, measuredMigration{}, false, ""},
		"published and also measured": {lastUnmeasured, reads, whole, true, "needs no measurement"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := refuseMigration(tc.version, tc.found, tc.exception, tc.excepted)
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("refused with %q, want %q", got, tc.want)
			}
		})
	}
}
