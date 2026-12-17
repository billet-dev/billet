package state

import (
	"database/sql"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// fullLeaseScans are the queries allowed to read closed leases, each with the reason
// it must.
var fullLeaseScans = map[string]string{}

// leaseTable is leases named in a FROM, a JOIN or an UPDATE, with its alias if it has
// one.
var leaseTable = regexp.MustCompile(`(?i)\b(?:FROM|JOIN|UPDATE)\s+leases\b(?:\s+(?:AS\s+)?(\w+))?`)

// notAnAlias are the words that can follow a table and are not its alias.
var notAnAlias = map[string]bool{
	"where": true, "join": true, "left": true, "inner": true, "cross": true, "on": true, "order": true,
	"group": true, "limit": true, "union": true, "set": true, "using": true, "natural": true,
	"right": true, "full": true, "outer": true, "returning": true, "except": true, "intersect": true,
	"window": true, "having": true, "not": true, "indexed": true,
}

// openIndex is a read of the open leases alone, through a partial index whose
// condition is phase NOT IN ('done','failed').
var openIndex = regexp.MustCompile(`USING (?:COVERING )?INDEX (?:leases_open_idx|leases_expiry_idx)\b`)

// historyIndex is the one index on leases that holds closed leases beside open ones:
// a search through it reads every lease a node ever held.
var historyIndex = regexp.MustCompile(`USING (?:COVERING )?INDEX leases_node_idx\b`)

// placeholder is a parameter as the generated query names it.
var placeholder = regexp.MustCompile(`\$(\d+)`)

// NO QUERY READS CLOSED LEASES IT DOES NOT WANT (#1772). A lease is never deleted, so the
// table is every lease since the deployment began (1.27 GB of ledger on the
// reference plane on 2026-12-09), and a listener read that scanned it took 2.3 s on
// every pass of every tier. The open leases are a partial index's, which SQLite
// uses only when the query states the index's own condition, phase NOT IN
// ('done','failed'): a phase IN list of open phases does not imply it to the
// planner. So every query that reads leases is planned on a migrated ledger, and a
// scan of the table but through those indexes fails here, as does a search through
// leases_node_idx, which walks every lease a node ever held.
func TestNoQueryScansEveryLease(t *testing.T) {
	db := open(t)

	checked := 0

	for _, q := range loadGeneratedQueries(t) {
		aliases := map[string]bool{}
		for _, m := range leaseTable.FindAllStringSubmatch(q.SQL, -1) {
			if m[1] == "" || notAnAlias[strings.ToLower(m[1])] {
				aliases["leases"] = true
			} else {
				aliases[m[1]] = true
			}
		}

		if len(aliases) == 0 {
			continue
		}

		checked++

		plan := explain(t, db, q)

		for _, step := range plan {
			if !readsClosedLeases(step, aliases) {
				continue
			}

			if _, allowed := fullLeaseScans[q.Name]; allowed {
				continue
			}

			t.Errorf("%s (%s) reads closed leases (%q); state the open condition, "+
				"phase NOT IN ('done','failed'), so SQLite reads the open leases' index:\n%s",
				q.Name, q.File, step, strings.Join(plan, "\n"))
		}
	}

	if checked < 20 {
		t.Fatalf("planned %d queries reading leases; the loader or the pattern stopped matching", checked)
	}

	// AND THE JUDGE CAN FAIL: a read SQLite plans as a scan of the whole table, and one
	// through the node's history, are both caught in this SQLite's plan text.
	for _, bad := range []string{
		`SELECT id FROM leases WHERE phase IN ('online')`,
		`SELECT l.id FROM leases l WHERE l.node = $1 AND l.phase IN ('online')`,
	} {
		caught := false
		for _, step := range explain(t, db, generatedQuery{Name: "control", SQL: bad}) {
			caught = caught || readsClosedLeases(step, map[string]bool{"leases": true, "l": true})
		}

		if !caught {
			t.Errorf("the judge passed a read of closed leases, so it can pass any:\n%s", bad)
		}
	}
}

// readsClosedLeases says whether a plan step reads leases other than through the open
// leases' partial indexes: a scan of the table, or a search of a node's history.
func readsClosedLeases(step string, aliases map[string]bool) bool {
	fields := strings.Fields(step)
	if len(fields) < 2 || !aliases[fields[1]] {
		return false
	}

	switch fields[0] {
	case "SCAN":
		return !openIndex.MatchString(step)
	case "SEARCH":
		return historyIndex.MatchString(step)
	}

	return false
}

// explain is SQLite's plan for q, every parameter bound to NULL.
func explain(t *testing.T, db *DB, q generatedQuery) []string {
	t.Helper()

	n := 0
	for _, m := range placeholder.FindAllStringSubmatch(q.SQL, -1) {
		if i, err := strconv.Atoi(m[1]); err == nil && i > n {
			n = i
		}
	}

	rows, err := db.r.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+q.SQL, make([]any, n)...)
	if err != nil {
		t.Fatalf("plan %s (%s): %v", q.Name, q.File, err)
	}
	defer rows.Close()

	var plan []string

	for rows.Next() {
		var id, parent, unused int

		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("read the plan of %s: %v", q.Name, err)
		}

		plan = append(plan, detail)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("read the plan of %s: %v", q.Name, err)
	}

	return plan
}

// A HOST'S OPEN LEASES ARE ITS OWN, read through the open index (#1772): a lease bound
// to it in a running phase is listed; one closed, one on another host, one in a phase
// not running, and one bound to no host are not, as when the node was compared bare.
func TestAHostsRunningLeasesAreReadByItsName(t *testing.T) {
	db := open(t)
	ctx := t.Context()
	at := time.Now().UTC().Format(time.RFC3339Nano)

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		w := WriteQueries(tx)
		for _, node := range []string{"epyc-1", "epyc-2"} {
			if _, err := w.UpsertNodeRegistration(ctx, ledgerdb.UpsertNodeRegistrationParams{
				Name: node, Provider: "docker", TotalVcpu: 8, TotalMemory: 1 << 34, LastSeenAt: at,
			}); err != nil {
				return err
			}
		}

		for _, l := range []struct{ id, phase, node string }{
			{"on-it", "online", "epyc-1"},
			{"custody-on-it", "custody", "epyc-1"},
			{"done-on-it", "done", "epyc-1"},
			{"capacity-on-it", "capacity", "epyc-1"},
			{"on-another", "online", "epyc-2"},
			{"on-none", "online", ""},
		} {
			if err := w.InsertLease(ctx, ledgerdb.InsertLeaseParams{
				ID: l.id, Tier: "tier", TargetNode: sql.NullString{String: "epyc-1", Valid: true},
				GuestOs: "linux", Providers: "docker", Phase: l.phase, Vcpu: 1, Memory: 1,
				RequestedVcpu: 1, RequestedMemory: 1, CreatedAt: at, HeartbeatAt: at, ExpiresAt: at,
			}); err != nil {
				return err
			}

			if l.node == "" {
				continue
			}

			if err := w.BindLease(ctx, ledgerdb.BindLeaseParams{
				Node: sql.NullString{String: l.node, Valid: true}, ChosenProvider: "docker", ID: l.id,
			}); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var got []string

	if err := db.View(ctx, func(q Querier) error {
		var err error
		got, err = ReadQueries(q).ListLeaseIDsOnNode(ctx, ledgerdb.ListLeaseIDsOnNodeParams{
			Node: "epyc-1", Launching: "launching", Online: "online", Busy: "busy", Custody: "custody",
			Teardown: "teardown",
		})

		return err
	}); err != nil {
		t.Fatalf("ListLeaseIDsOnNode: %v", err)
	}

	slices.Sort(got)

	if want := []string{"custody-on-it", "on-it"}; !slices.Equal(got, want) {
		t.Errorf("epyc-1 runs %v, want %v", got, want)
	}
}

// THE PROOF'S SWEEP WALKS ONLY UNPROVED JOBS (#519): it reads every fifteen seconds, and once every job
// of the window is proved a walk of the window would read them all for nothing, so its query states the
// partial index's own condition and SQLite plans it through that index.
func TestTheProofsSweepReadsTheUnprovedIndex(t *testing.T) {
	db := open(t)

	for _, q := range loadGeneratedQueries(t) {
		if q.Name != "ListJobsAwaitingRepositoryProof" {
			continue
		}
		plan := explain(t, db, q)
		if !slices.ContainsFunc(plan, func(step string) bool {
			return strings.Contains(step, "INDEX job_history_repository_unproved")
		}) {
			t.Errorf("ListJobsAwaitingRepositoryProof is planned %q; want job_history_repository_unproved", plan)
		}

		return
	}
	t.Fatal("no ListJobsAwaitingRepositoryProof query was generated")
}

// A PROOF'S WRITE SEEKS ITS RUN BY THE RUN'S INDEX (#519): it runs inside the writer's
// transaction, so a walk of every job's history there would hold every other write.
func TestAProofsWriteSeeksItsRunsIndexes(t *testing.T) {
	db := open(t)

	for _, q := range loadGeneratedQueries(t) {
		if q.Name != "RecordRepositoryProof" {
			continue
		}
		plan := strings.Join(explain(t, db, q), "\n")
		if !strings.Contains(plan, "job_history_github_run_idx") || strings.Contains(plan, "SCAN job_history") {
			t.Errorf("RecordRepositoryProof is planned %q; want a seek of the run's index and no scan", plan)
		}

		return
	}
	t.Fatal("no RecordRepositoryProof query was generated")
}

// A READ OF A PERSON'S OWN JOBS BY GITHUB'S IDS SEEKS ITS INDEX (#519): each is planned through the
// partial index whose predicate it states, never a walk of every job's history.
func TestTheScopedReadsByIDsSeekTheirIndexes(t *testing.T) {
	db := open(t)

	want := map[string]string{
		"ListJobFactsOfOwnerID":         "job_history_owner_started",
		"ListJobFactsOfRepositoryID":    "job_history_repository_started",
		"ListCountedJobsOfOwnerID":      "job_history_owner_queued",
		"ListCountedJobsOfRepositoryID": "job_history_repository_queued",
	}
	for _, q := range loadGeneratedQueries(t) {
		index, ok := want[q.Name]
		if !ok {
			continue
		}
		plan := strings.Join(explain(t, db, q), "\n")
		if !strings.Contains(plan, "INDEX "+index) || strings.Contains(plan, "SCAN h") ||
			strings.Contains(plan, "SCAN job_history") {
			t.Errorf("%s is planned %q; want a seek of %s", q.Name, plan, index)
		}
		delete(want, q.Name)
	}
	if len(want) != 0 {
		t.Errorf("no query was generated for %v", want)
	}
}

// A CONTEXT'S RUNS SEEK THEIR OWN INDEX IN THEIR PAGE'S ORDER (#1565, migration 160): never a walk
// of the application's sessions, of every session, or a sort of what was read.
func TestAContextsRunsSeekTheirIndex(t *testing.T) {
	db := open(t)

	for _, q := range loadGeneratedQueries(t) {
		if q.Name != "ListBrowserContextRuns" {
			continue
		}

		plan := strings.Join(explain(t, db, q), "\n")
		if !strings.Contains(plan, "INDEX browser_sessions_context_runs_idx") || strings.Contains(plan, "SCAN s") ||
			strings.Contains(plan, "browser_sessions_application_idx") || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("ListBrowserContextRuns is planned %q; want a seek of browser_sessions_context_runs_idx in its "+
				"order", plan)
		}

		return
	}

	t.Error("no query was generated for ListBrowserContextRuns")
}

// AN APPLICATION'S KEEP-ALIVE RUNS ARE READ THROUGH THEIR OWN INDEX IN THEIR ORDER (#1565): the
// re-login report's pages seek browser_keepalive_runs_application_started_idx by the application and
// the keyset, never walk every application's runs or sort them.
func TestAnApplicationsKeepAliveRunsSeekTheirIndex(t *testing.T) {
	db := open(t)

	for _, q := range loadGeneratedQueries(t) {
		if q.Name != "ListApplicationKeepAliveAnswers" {
			continue
		}

		plan := strings.Join(explain(t, db, q), "\n")
		// THE KEYSET IS THE SEEK'S RANGE, never a filter over the application's every run.
		if !strings.Contains(plan,
			"INDEX browser_keepalive_runs_application_started_idx (application_id=? AND (created_at,id)>(?,?))") ||
			strings.Contains(plan, "SCAN k") || strings.Contains(plan, "browser_keepalive_runs_started_idx") ||
			strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("ListApplicationKeepAliveAnswers is planned %q; want a seek of "+
				"browser_keepalive_runs_application_started_idx in its order", plan)
		}

		return
	}

	t.Error("no query was generated for ListApplicationKeepAliveAnswers")
}
