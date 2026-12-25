package alloc

import (
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// A LEASE'S HOST NEVER CHANGES ONCE IT IS RECORDED, which a retirement rests on when it
// asks that host alone (#2624): through every phase, a restart of its node, the same
// machine under another name, a controller's start and a reap.
func TestABoundLeaseStaysOnItsHost(t *testing.T) {
	now := time.Now().UTC()
	db := openState(t)
	tiers := []config.Tier{tier("small", 4, 16*config.GiB)}

	open := func() *Allocator {
		a, err := New(db, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, tiers,
			WithClock(func() time.Time { return now }))
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		return a
	}

	a := open()
	registerNode(t, a, "epyc-1", config.ProviderFirecracker)
	registerNode(t, a, "epyc-2", config.ProviderFirecracker)
	id := reserve(t, a, "small").ID

	stays := func(when string) {
		t.Helper()

		lease, err := a.Lease(t.Context(), id)
		if err != nil || lease.Node != "epyc-1" {
			t.Fatalf("%s, the lease is %+v, %v, want it on epyc-1", when, lease, err)
		}

		for _, other := range []string{"epyc-2", "epyc-renamed"} {
			if err := a.Bind(t.Context(), id, lease.Epoch, other); err == nil {
				t.Fatalf("%s, the lease was bound to %s", when, other)
			}
		}

		if lease, err = a.Lease(t.Context(), id); err != nil || lease.Node != "epyc-1" {
			t.Fatalf("%s, a refused bind left the lease %+v, %v", when, lease, err)
		}
	}

	if err := a.Bind(t.Context(), id, 0, "epyc-1"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	// WITHOUT THE TARGET THE ESCROW CHOSE, whose own check would refuse the other hosts first
	// and hide a binding that may be replaced.
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE leases SET target_node = NULL WHERE id = $1`, id)

		return err
	}); err != nil {
		t.Fatalf("clear the target: %v", err)
	}
	stays("bound")

	for _, phase := range []Phase{PhaseAssigned, PhaseLaunching, PhaseOnline, PhaseBusy} {
		lease, err := a.Lease(t.Context(), id)
		if err != nil {
			t.Fatalf("Lease: %v", err)
		}

		if phase == PhaseAssigned {
			err = a.Assign(t.Context(), id, lease.Epoch, 1, 42)
		} else {
			err = a.Advance(t.Context(), id, lease.Epoch, phase)
		}
		if err != nil {
			t.Fatalf("move to %s: %v", phase, err)
		}
		stays("in " + string(phase))
	}

	registerNode(t, a, "epyc-1", config.ProviderFirecracker)
	stays("its node registered again")

	registerNode(t, a, "epyc-renamed", config.ProviderFirecracker)
	stays("its machine registered under another name")

	a = open()
	stays("a controller started")

	now = now.Add(24 * time.Hour)
	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if lease, err := a.Lease(t.Context(), id); err != nil || lease.Phase != PhaseQuarantine {
		t.Fatalf("the reaped lease is %+v, %v, want it quarantined", lease, err)
	}
	stays("reaped")
}

// AND NOTHING ELSE WRITES IT: the one statement that names a lease's host is Bind's, which
// runs it only for a lease with none, and no statement deletes a node, which would blank
// the column under a running lease.
func TestOnlyBindWritesALeasesHost(t *testing.T) {
	files, err := filepath.Glob("../state/queries/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("list the queries: %v, %d files", err, len(files))
	}

	var (
		comment = regexp.MustCompile(`(?m)--.*$`)
		name    = regexp.MustCompile(`(?m)^-- name: (\w+)`)
		// The columns an UPDATE of leases sets, up to its WHERE.
		update = regexp.MustCompile(`(?is)\bUPDATE\s+leases\b(?:\s+AS\s+\w+)?\s+SET\b(.*?)(?:\bWHERE\b|;)`)
		host   = regexp.MustCompile(`(?i)(?:^|[\s,(])node\s*[=,)]`)
		// Every statement that could write a row of leases, however it spells it.
		named    = regexp.MustCompile(`(?i)\bUPDATE\s+leases\b`)
		upserts  = regexp.MustCompile(`(?is)\bINSERT\s+(?:OR\s+REPLACE\s+)?INTO\s+leases\b.*\bON\s+CONFLICT\b|\bREPLACE\s+INTO\s+leases\b`)
		deletes  = regexp.MustCompile(`(?i)\bDELETE\s+FROM\s+nodes\b`)
		subquery = regexp.MustCompile(`(?i)\bSELECT\b`)
		writers  []string
		updates  int
	)

	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}

		text := string(body)
		marks := name.FindAllStringSubmatchIndex(text, -1)
		for i, m := range marks {
			end := len(text)
			if i+1 < len(marks) {
				end = marks[i+1][0]
			}

			query, statement := text[m[2]:m[3]], comment.ReplaceAllString(text[m[1]:end], "")
			if deletes.MatchString(statement) {
				t.Errorf("%s (%s) deletes a node", query, filepath.Base(file))
			}

			if upserts.MatchString(statement) {
				t.Errorf("%s (%s) upserts a lease, whose host this test cannot judge", query, filepath.Base(file))
			}

			sets := update.FindAllStringSubmatch(statement, -1)
			if n := len(named.FindAllString(statement, -1)); n != len(sets) {
				t.Errorf("%s (%s) updates leases %d times and %d were read", query, filepath.Base(file), n, len(sets))
			}

			for _, set := range sets {
				updates++
				if subquery.MatchString(set[1]) {
					t.Errorf("%s (%s) sets a lease from a subquery, which this test does not read past", query,
						filepath.Base(file))
				}
				if host.MatchString(set[1]) {
					writers = append(writers, query)
				}
			}
		}
	}

	if updates < 10 || !slices.Equal(writers, []string{"BindLease"}) {
		t.Errorf("of %d updates of leases, those that write its host are %s, want BindLease alone",
			updates, strings.Join(writers, ", "))
	}
}
