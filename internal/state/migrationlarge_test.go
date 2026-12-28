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
// So a migration may not name a large table, or an index on one, in any statement but a
// CREATE TABLE that refers to it, nor delete from or drop a table a large one refers to, nor
// use a statement of a kind no migration has used (ANALYZE, a PRAGMA). That is wider than
// the forms known to be slow, and a table not listed as small counts as large, one already
// dropped included, so what nobody thought of is refused rather than passed. A new fact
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
// what adds a row and whether anything takes one away. Where server.job_history_retention
// is set, a finished job's rows are deleted in the end, "never deleted" or not (#2519); it
// is off by default, so those tables are large all the same.
var largeTables = map[string]string{
	"job_history":              "one wide row a job, never deleted",
	"leases":                   "one row a job, never deleted",
	"job_usage":                "one row a job, never deleted",
	"job_identities":           "one row a job GitHub assigned directly, never deleted",
	"pool_slot_identities":     "one row a runner started ahead of its job, never deleted",
	"run_pull_request_reads":   "one row a workflow run, never deleted",
	"run_pull_requests":        "a row for each pull request of a workflow run, deleted only to be read again",
	"job_series":               "one wide row a job of samples, until its series is retired",
	"job_run_windows":          "one row a job, until its series is retired",
	"job_guest_reports":        "one row a job and the widest of all, until its detail is retired",
	"job_guest_memory":         "one row a job, until its detail is retired",
	"job_egress":               "one wide row a job, until its detail is retired",
	"job_destinations":         "a row for each address a job reached, until its detail is retired",
	"job_destination_openings": "one row a job, until its detail is retired",
	"job_test_results":         "one wide row a job that ran tests, for its retention",
	"lease_runner_ends":        "one row a job whose runner was proved over, never deleted",
	"kept_assignments":         "one row a job GitHub assigned, kept past its end",
	"alert_marks":              "a row for each rule a job was judged by, for its retention",
	"alert_outbox":             "one row a notice, for its retention",

	"pull_request_comments":          "one row a pull request, never deleted",
	"pool_orders":                    "one row a rented host, which follows demand, never deleted",
	"sealing_events":                 "one row a data key made or destroyed, a browser context's included, never deleted",
	"workspace_schedule_runs":        "one row a schedule's slot, never deleted",
	"workspace_tasks":                "one row a scheduled run, never deleted once its workspace ran",
	"workspace_dispatches":           "one row a workspace, a scheduled run's included, never deleted",
	"workspace_destroy_proofs":       "one row a workspace removed, a scheduled run's included, never deleted",
	"workspace_secret_events":        "one row each time secrets are delivered to a workspace, never deleted",
	"workspace_compute_homes":        "one row a workspace's VM with a home, never deleted",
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
	"grows, but slowly: a narrow row for each scheduled run or rented host, and altered often": {
		"issued_certs", "join_tokens", "nodes", "workspaces",
	},
	"one row, or a few, for the whole deployment": {
		"admission", "compute_barrier", "compute_barrier_nodes", "controller_claim", "controller_retirement",
		"credential_sweeps", "deployment_binding", "force_destroy", "idle_missed", "idle_missed_reads",
		"idle_stop", "job_history_trims", "listener_capacity", "push_vapid_keys", "release_watermark",
		"scale_set", "schema_migrations", "tier_releases", "usage_confirmed", "usage_sequence",
	},
	"a row for each host or release, or for what an operator did": {
		"alert_rules", "cache_blocks", "force_destroy_target",
		"node_cache_stores", "node_custody_hashes", "node_egress", "node_enrollments",
		"node_fingerprints", "node_inventory", "node_revocations", "rerun_tiers",
		"revoked_certs", "rollout_nodes", "rollouts", "sealing_data_keys", "sealing_keys",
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
	"a row for each golden built, by an operator or on a repository's change": {
		"golden_build_outputs", "golden_copies", "golden_rebuilds", "golden_requests", "golden_root_sizes",
		"golden_store_listings", "goldens",
	},
	"a row for each person, or for what a person does by hand": {
		"edge_github_links", "edge_sessions", "edge_token_retired", "edge_tokens", "efs_home_access_points",
		"efs_home_owners", "efs_home_probes", "home_removal_events", "home_removals", "lost_workspace_stores",
		"pull_request_comment_refusals", "push_notified", "push_subscriptions",
		"workspace_conversations",
		"workspace_generations", "workspace_root_discards", "workspace_schedules",
		"workspace_secret_repositories", "workspace_secret_sources",
		"workspace_secrets", "workspace_share_events", "workspace_shares", "workspace_task_requests",
		"workspace_views",
	},
}

// lastUnmeasured is the newest migration published before this rule. IT NEVER MOVES.
const lastUnmeasured = 187

// unmeasured are the published migrations that break the rule. Their bytes are frozen in
// every deployment, so they stay; THE LIST IS CLOSED, and a later migration cannot join it.
var unmeasured = []int{
	5, 6, 7, 8, 9, 16, 19, 20, 21, 24, 30, 35, 47, 49, 54, 55, 56, 58,
	59, 61, 62, 63, 64, 65, 67, 68, 69, 71, 72, 74, 76, 78, 79, 80, 81, 84,
	85, 102, 113, 123, 124, 125, 126, 128, 131, 145, 147, 150, 155, 160, 161, 163, 164, 166, 171,
	174, 177, 179, 181, 182, 183, 186, 187,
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

const (
	fewestRows = 1_000_000

	// longestMeasured leaves an open most of its startup budget: a migration past the budget
	// fails again at every restart.
	longestMeasured = defaultStartupTimeout / 3
)

// sqlWords is a statement's words in lower case, whatever quotes or comments surround them.
func sqlWords(stmt string) []string {
	return strings.FieldsFunc(strings.ToLower(stmt), func(r rune) bool {
		return r != '_' && (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

// ledgerShape is what the migrations read so far made: enough to tell what a statement of
// the next one reaches.
type ledgerShape struct {
	made    map[string]bool     // every table there has ever been
	indexOn map[string]string   // an index to its table
	parents map[string][]string // a table to the tables it refers to
}

func newLedgerShape() *ledgerShape {
	return &ledgerShape{made: map[string]bool{}, indexOn: map[string]string{}, parents: map[string][]string{}}
}

func isSmall(table string) bool {
	for _, names := range smallTables {
		if slices.Contains(names, table) {
			return true
		}
	}

	return false
}

func (l *ledgerShape) isLarge(table string) bool {
	return largeTables[table] != "" || (l.made[table] && !isSmall(table))
}

// after is the word that follows the first run of these words, or "".
func after(words []string, run ...string) string {
	for i := range words {
		if end := i + len(run); end < len(words) && slices.Equal(words[i:end], run) {
			return words[end]
		}
	}

	return ""
}

// apply takes one migration and says what each of its statements may read of a large table,
// a line for each. A table the migration makes is empty until its end.
func (l *ledgerShape) apply(stmts []string) []string {
	var found []string

	fresh := map[string]bool{}

	for _, stmt := range stmts {
		words := sqlWords(stmt)

		for _, reached := range l.reaches(stmt, words, fresh) {
			found = append(found, fmt.Sprintf("%s: %.90s", reached, strings.Join(strings.Fields(stmt), " ")))
		}

		if table := after(words, "create", "table"); table != "" {
			l.made[table], fresh[table] = true, true
		}

		if table := after(words, "table"); table != "" && (words[0] == "create" || words[0] == "alter") {
			for i, word := range words[:len(words)-1] {
				if word == "references" {
					l.parents[table] = append(l.parents[table], words[i+1])
				}
			}
		}

		if index := after(words, "index"); index != "" && words[0] == "create" {
			l.indexOn[index] = after(words, "on")
		}

		if renamed := after(words, "rename", "to"); renamed != "" && len(words) > 2 {
			l.made[renamed], fresh[renamed] = true, fresh[words[2]]
			l.parents[renamed] = append(l.parents[renamed], l.parents[words[2]]...)
			delete(l.parents, words[2])

			for _, parents := range l.parents {
				for i := range parents {
					if parents[i] == words[2] {
						parents[i] = renamed
					}
				}
			}

			for index, table := range l.indexOn {
				if table == words[2] {
					l.indexOn[index] = renamed
				}
			}
		}

		if dropped := after(words, "drop", "table"); dropped != "" {
			delete(l.parents, dropped)
		}
	}

	return found
}

// reaches names the large tables one statement may read, or why that cannot be told.
func (l *ledgerShape) reaches(stmt string, words []string, fresh map[string]bool) []string {
	if len(words) < 3 || !slices.Contains([]string{"alter", "create", "delete", "drop", "insert", "update"}, words[0]) {
		return []string{"a kind of statement this check does not know"}
	}

	// The PostgreSQL files end a statement with one.
	if strings.Contains(strings.TrimSuffix(strings.TrimSpace(stmt), ";"), ";") {
		return []string{"more than one statement in one block"}
	}

	// A migration applies once and needs neither, and what it did would not be known.
	if after(words, "table") == "if" || after(words, "index") == "if" {
		return []string{"IF EXISTS or IF NOT EXISTS"}
	}

	if words[0] == "drop" && words[1] == "index" && l.indexOn[words[2]] == "" {
		return []string{"an index no migration made"}
	}

	// A CREATE TABLE reads nothing, whatever it refers to, unless it selects its rows.
	if words[0] == "create" && words[1] == "table" && !slices.Contains(words, "select") {
		return nil
	}

	removes := words[0] == "delete" || after(words, "drop", "table") != "" || after(words, "insert", "or") == "replace"
	reached := map[string]bool{}

	for _, word := range words {
		for _, table := range []string{word, l.indexOn[word]} {
			if l.isLarge(table) && !fresh[table] {
				reached[table] = true
			}
		}

		if !removes {
			continue
		}

		// A row removed is looked for in every table that refers to its table.
		for child, parents := range l.parents {
			if slices.Contains(parents, word) && l.isLarge(child) && !fresh[child] {
				reached[child] = true
			}
		}
	}

	return slices.Sorted(maps.Keys(reached))
}

// judgeMigrations applies a timeline in order, and says which published migrations break the
// rule and what is wrong with the later ones and with the exceptions.
func judgeMigrations(migrations []migration, exceptions map[int]measuredMigration) (old []int, refusals []string) {
	shape, seen := newLedgerShape(), map[int]bool{}

	for _, m := range migrations {
		seen[m.Version] = true
		found := shape.apply(m.Stmts)

		if m.Version <= lastUnmeasured && len(found) > 0 {
			old = append(old, m.Version)
		}

		exception, excepted := exceptions[m.Version]
		if refusal := refuseMigration(m.Version, found, exception, excepted); refusal != "" {
			refusals = append(refusals, fmt.Sprintf("migration %d (%s) %s", m.Version, m.Name, refusal))
		}
	}

	for _, version := range slices.Sorted(maps.Keys(exceptions)) {
		if !seen[version] {
			refusals = append(refusals, fmt.Sprintf("measured names migration %d, and there is none", version))
		}
	}

	return old, refusals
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
		return fmt.Sprintf("may read all of a table that grows with the deployment's history "+
			"while no job can start:\n\t%s\nPut a new fact in a table of its own, and work over the old rows "+
			"in small transactions after startup. If it must be here, time it on %d rows or more and add it "+
			"to measured.", strings.Join(found, "\n\t"), fewestRows)
	case exception.Took > longestMeasured:
		return fmt.Sprintf("took %s, and an open gives every migration together %s", exception.Took, defaultStartupTimeout)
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

			old, refusals := judgeMigrations(loadedTimeline(t, tl), measured)
			for _, refusal := range refusals {
				t.Error(refusal)
			}

			if !slices.Equal(old, unmeasured) {
				t.Errorf("the published migrations that may read a large table are\n%v, and unmeasured says\n%v",
					old, unmeasured)
			}
		})
	}
}

// The real timeline holds no migration the gate refuses, so this proves it would.
func TestTheGateRefusesTheNextMigrationThatReadsALargeTable(t *testing.T) {
	t.Parallel()

	next := func(stmts ...string) []migration {
		set := slices.Clone(loadedMigrations(t))
		set = slices.DeleteFunc(set, func(m migration) bool { return m.Version > lastUnmeasured })

		return append(set, migration{Version: 188, Name: "next", Stmts: stmts})
	}
	column := next("ALTER TABLE job_history ADD COLUMN x TEXT")
	whole := measuredMigration{Took: time.Second, Rows: fewestRows, On: "a small controller, 2027-01-01", Why: "y"}

	for name, tc := range map[string]struct {
		set        []migration
		exceptions map[int]measuredMigration
		want       []string
	}{
		"a column":          {column, nil, []string{"migration 188 (next)", "job_history: ALTER TABLE"}},
		"a measured column": {column, map[int]measuredMigration{188: whole}, nil},
		"a small table":     {next("ALTER TABLE nodes ADD COLUMN x TEXT"), nil, nil},
		"a dropped index":   {next("DROP INDEX job_history_queued_idx"), nil, []string{"job_history: DROP INDEX"}},
		"a parent's rows":   {next("DELETE FROM nodes WHERE name = 'x'"), nil, []string{"leases: DELETE FROM nodes"}},
		"an exception for no migration": {
			next("CREATE TABLE x (y TEXT) STRICT"), map[int]measuredMigration{189: whole}, []string{"189, and there is none"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, refusals := judgeMigrations(tc.set, tc.exceptions)
			if (len(refusals) == 0) != (len(tc.want) == 0) || len(refusals) > 1 {
				t.Fatalf("refused with %q, want %q", refusals, tc.want)
			}

			for _, want := range tc.want {
				if !strings.Contains(refusals[0], want) {
					t.Errorf("refused with %q, want %q in it", refusals[0], want)
				}
			}
		})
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

	const unknown, several = "a kind of statement this check does not know", "more than one statement in one block"

	// An earlier migration: a table that was large and is listed nowhere now, and leases,
	// rebuilt under its own name, which refers to nodes.
	before := []string{
		"CREATE TABLE was_large (id TEXT)",
		"CREATE TABLE leases_new (id TEXT, node TEXT REFERENCES nodes(name) ON DELETE SET NULL)",
		"ALTER TABLE leases_new RENAME TO leases",
		"CREATE UNIQUE INDEX leases_idx ON leases(id)",
		"CREATE INDEX tokens_idx ON join_tokens(id)",
		"CREATE TABLE goldens_new (id TEXT, made_by TEXT REFERENCES applications(id))",
		"CREATE INDEX goldens_idx ON goldens_new(id)",
		"ALTER TABLE goldens_new RENAME TO goldens",
	}

	for name, tc := range map[string]struct {
		stmts []string
		want  []string
	}{
		"a column":                   {[]string{"ALTER TABLE job_history ADD COLUMN x TEXT"}, []string{"job_history"}},
		"a quoted name, any case":    {[]string{"alter table \"Job_History\" add column x TEXT"}, []string{"job_history"}},
		"a bracketed name":           {[]string{"ALTER TABLE [leases]\n\tADD COLUMN x TEXT"}, []string{"leases"}},
		"a schema's name":            {[]string{"ALTER TABLE main.leases ADD COLUMN x TEXT"}, []string{"leases"}},
		"an index":                   {[]string{"CREATE INDEX i ON job_history(tier)"}, []string{"job_history"}},
		"a partial index":            {[]string{"CREATE UNIQUE INDEX i ON leases (id) WHERE id = 'x'"}, []string{"leases"}},
		"an index dropped":           {[]string{"DROP INDEX leases_idx"}, []string{"leases"}},
		"an update":                  {[]string{"UPDATE leases SET tier = 'x'"}, []string{"leases"}},
		"an update with a where":     {[]string{"UPDATE leases SET tier = 'x' WHERE phase = 'busy'"}, []string{"leases"}},
		"a delete":                   {[]string{"DELETE FROM job_usage WHERE node = ''"}, []string{"job_usage"}},
		"a drop":                     {[]string{"DROP TABLE job_series"}, []string{"job_series"}},
		"a drop, then made again":    {[]string{"DROP TABLE job_series", "CREATE TABLE job_series (x TEXT)"}, []string{"job_series"}},
		"two in one statement":       {[]string{"INSERT INTO job_usage SELECT id FROM leases"}, []string{"job_usage", "leases"}},
		"a small table filled by it": {[]string{"UPDATE nodes SET name = (SELECT MAX(node) FROM leases)"}, []string{"leases"}},
		"a table made from it":       {[]string{"CREATE TABLE x AS SELECT * FROM job_history"}, []string{"job_history"}},
		"a comment inside the form":  {[]string{"CREATE /* a */ TABLE x (y TEXT REFERENCES leases(id))"}, []string{"leases"}},
		"one that is listed nowhere": {
			[]string{"CREATE TABLE x (id TEXT)", "INSERT INTO x SELECT id FROM was_large", "DROP TABLE was_large"},
			[]string{"was_large", "was_large"},
		},
		"a rebuild by copying": {[]string{
			"CREATE TABLE job_usage_new (id TEXT PRIMARY KEY) STRICT", "INSERT INTO job_usage_new SELECT id FROM job_usage",
			"DROP TABLE job_usage", "ALTER TABLE job_usage_new RENAME TO job_usage",
		}, []string{"job_usage", "job_usage", "job_usage"}},
		"a table that may exist": {[]string{
			"CREATE TABLE IF NOT EXISTS x (id TEXT)",
		}, []string{"IF EXISTS or IF NOT EXISTS"}},
		"an index that may exist": {[]string{
			"CREATE INDEX IF NOT EXISTS i ON join_tokens (id)",
		}, []string{"IF EXISTS or IF NOT EXISTS"}},
		"an index never made": {[]string{"DROP INDEX other_idx"}, []string{"an index no migration made"}},
		"a renamed parent": {[]string{
			"ALTER TABLE nodes RENAME TO goldens", "DELETE FROM goldens",
		}, []string{"leases"}},
		"a parent named by a new column": {[]string{
			"ALTER TABLE leases ADD COLUMN x TEXT REFERENCES goldens(id)", "DELETE FROM goldens",
		}, []string{"leases", "leases"}},
		"a parent's rows removed":  {[]string{"DELETE FROM nodes"}, []string{"leases"}},
		"a parent dropped":         {[]string{"DROP TABLE nodes"}, []string{"leases"}},
		"a parent's rows replaced": {[]string{"INSERT OR REPLACE INTO nodes VALUES ('x')"}, []string{"leases"}},
		"an old table under a new name": {[]string{
			"ALTER TABLE join_tokens RENAME TO y", "CREATE INDEX i ON y (id)",
		}, []string{"y"}},
		"every table analysed": {[]string{"ANALYZE"}, []string{unknown}},
		"a pragma":             {[]string{"PRAGMA foreign_key_check(nodes, x)"}, []string{unknown}},
		"a second statement behind a harmless one": {
			[]string{"CREATE TABLE x (y TEXT); ALTER TABLE leases ADD COLUMN z TEXT"}, []string{several},
		},

		"a new table that refers to one": {[]string{"CREATE TABLE x (y TEXT REFERENCES leases(id)) STRICT"}, nil},
		"an index on a table just made": {[]string{
			"CREATE TABLE job_series (lease_id TEXT) STRICT", "CREATE INDEX i ON job_series (lease_id)",
		}, nil},
		"a new table renamed": {[]string{
			"CREATE TABLE x (id TEXT)", "ALTER TABLE x RENAME TO y", "CREATE INDEX i ON y (id)",
		}, nil},
		"a small table":                     {[]string{"ALTER TABLE nodes ADD COLUMN x TEXT"}, nil},
		"a parent's rows changed":           {[]string{"UPDATE nodes SET vcpu = 1"}, nil},
		"rows only a small table refers to": {[]string{"DELETE FROM applications"}, nil},
		"rows only a table just made refers to": {[]string{
			"CREATE TABLE job_series (x TEXT REFERENCES tier_releases(tier))", "DELETE FROM tier_releases",
		}, nil},
		"a parent's column that says delete": {
			[]string{"ALTER TABLE nodes ADD COLUMN g TEXT REFERENCES goldens(id) ON DELETE SET NULL"}, nil,
		},
		"a parent's column dropped":         {[]string{"ALTER TABLE nodes DROP COLUMN x"}, nil},
		"an index of a small table rebuilt": {[]string{"DROP INDEX goldens_idx"}, nil},
		"a small table's index":             {[]string{"DROP INDEX tokens_idx"}, nil},
		"one that ends with a semicolon":    {[]string{"CREATE TABLE x (y TEXT);"}, nil},
		"a small table's rows":              {[]string{"DELETE FROM join_tokens"}, nil},
		"a name that contains one":          {[]string{"CREATE INDEX leases_x ON pool_runners (leases_of)"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			shape := newLedgerShape()
			shape.apply(before)

			var got []string

			for _, line := range shape.apply(tc.stmts) {
				reached, _, _ := strings.Cut(line, ": ")
				got = append(got, reached)
			}

			if !slices.Equal(got, tc.want) {
				t.Errorf("found %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAnExceptionNeedsItsMeasurement(t *testing.T) {
	t.Parallel()

	whole := measuredMigration{Took: time.Second, Rows: fewestRows, On: "a small controller, 2027-01-01", Why: "y"}
	untimed, small, placeless, unexplained, slow := whole, whole, whole, whole, whole
	untimed.Took, small.Rows, placeless.On, unexplained.Why = 0, fewestRows-1, "", ""
	slow.Took = longestMeasured + 1

	// THE NUMBER, not lastUnmeasured+1: moving the baseline on is what this refuses.
	const next = 188

	reads := []string{"job_history"}

	for name, tc := range map[string]struct {
		version   int
		found     []string
		exception measuredMigration
		excepted  bool
		want      string
	}{
		"reads nothing":               {next, nil, measuredMigration{}, false, ""},
		"reads and is not excepted":   {next, reads, measuredMigration{}, false, "\tjob_history\n"},
		"reads and is measured":       {next, reads, whole, true, ""},
		"no time":                     {next, reads, untimed, true, "incomplete"},
		"too few rows":                {next, reads, small, true, "incomplete"},
		"no host or date":             {next, reads, placeless, true, "incomplete"},
		"no reason":                   {next, reads, unexplained, true, "incomplete"},
		"too long":                    {next, reads, slow, true, "an open gives every migration"},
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
