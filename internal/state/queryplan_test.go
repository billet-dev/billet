package state

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// fullLeaseScans are the queries allowed to read every lease ever written, each
// with the reason it must. None today.
var fullLeaseScans = map[string]string{}

// leaseTable is leases named in a FROM or a JOIN, with its alias if it has one.
var leaseTable = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+leases\b(?:\s+(?:AS\s+)?(\w+))?`)

// notAnAlias are the words that can follow a table and are not its alias.
var notAnAlias = map[string]bool{
	"where": true, "join": true, "left": true, "inner": true, "cross": true, "on": true, "order": true,
	"group": true, "limit": true, "union": true, "set": true, "using": true, "natural": true,
}

// openIndexScan is a scan of the open leases alone, through a partial index whose
// condition is phase NOT IN ('done','failed').
var openIndexScan = regexp.MustCompile(`USING (?:COVERING )?INDEX (?:leases_open_idx|leases_expiry_idx)\b`)

// placeholder is a parameter as the generated query names it.
var placeholder = regexp.MustCompile(`\$(\d+)`)

// NO QUERY READS EVERY LEASE EVER WRITTEN (#1772). A lease is never deleted, so the
// table is every lease since the deployment began (1.27 GB of ledger on the
// reference plane on 2026-12-09), and a listener read that scanned it took 2.3 s on
// every pass of every tier. The open leases are a partial index's, which SQLite
// uses only when the query states the index's own condition, phase NOT IN
// ('done','failed'): a phase IN list of open phases does not imply it to the
// planner. So every query that reads leases is planned on a migrated ledger, and a
// scan of the table but through those indexes fails here.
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
			fields := strings.Fields(step)
			if len(fields) < 2 || fields[0] != "SCAN" || !aliases[fields[1]] || openIndexScan.MatchString(step) {
				continue
			}

			if _, allowed := fullLeaseScans[q.Name]; allowed {
				continue
			}

			t.Errorf("%s (%s) reads every lease ever written (%q); state the open condition, "+
				"phase NOT IN ('done','failed'), so SQLite reads the open leases' index:\n%s",
				q.Name, q.File, step, strings.Join(plan, "\n"))
		}
	}

	if checked < 20 {
		t.Fatalf("planned %d queries reading leases; the loader or the pattern stopped matching", checked)
	}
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
