package host

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

type fakeWaitingGoldens struct {
	goldens []alloc.WaitingGolden
	err     error
}

func (f fakeWaitingGoldens) WaitingGoldens(context.Context) ([]alloc.WaitingGolden, error) {
	return f.goldens, f.err
}

// billet check SAYS WHICH GOLDENS' BUILDS THEIR HOSTS CANNOT SAY OF, FOR HOW LONG AND WHAT EACH HOLDS (#2402): none
// says nothing, an unread ledger is said, and a long list is bounded and counted.
func TestCheckSaysWhichGoldensWait(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	say := func(f fakeWaitingGoldens) string {
		var out bytes.Buffer

		reportWaitingGoldens(t.Context(), cli.Env{Stdout: &out}, f, now)

		return out.String()
	}

	if got := say(fakeWaitingGoldens{}); got != "" {
		t.Errorf("with none waiting it said %q", got)
	}

	if got := say(fakeWaitingGoldens{err: errors.New("the ledger is locked")}); !strings.Contains(got,
		"could not be read: the ledger is locked") {
		t.Errorf("an unread ledger was said as %q", got)
	}

	got := say(fakeWaitingGoldens{goldens: []alloc.WaitingGolden{
		{ID: "g1", Node: "h1", VCPU: 4, Memory: 8 * config.GiB, Since: now.Add(-90 * time.Minute), Detail: "end it so"},
		{ID: "g2", Node: "h1", VCPU: 1, Memory: config.GiB, Detail: "and so"},
	}})

	for _, want := range []string{
		"golden g1 has been trying to start for 1h30m0s, holding 4 vCPU and 8GiB on h1: end it so",
		"golden g2 has been trying to start for a time this ledger cannot tell, holding 1 vCPU and 1GiB on h1: and so",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("check said %q, want it to say %q", got, want)
		}
	}

	many := make([]alloc.WaitingGolden, goldensWaitingNamed+3)
	for i := range many {
		many[i].ID = fmt.Sprintf("g%d", i)
	}

	if got := say(fakeWaitingGoldens{goldens: many}); !strings.Contains(got, "and 3 more") ||
		strings.Contains(got, "golden g10 ") || !strings.Contains(got, "golden g9 ") {
		t.Errorf("a long list was said as %q, want ten named and the rest counted", got)
	}
}

// billet check ITSELF SAYS THEM (#2402), of the ledger its configuration names.
func TestCheckReportsTheWaitingGoldensOfItsLedger(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "1")

	cfgPath := checkConfigFixture(t)

	db, err := state.Open(t.Context(), filepath.Join(filepath.Dir(cfgPath), "server"))
	if err != nil {
		t.Fatal(err)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO goldens
			(id, scope, snapshot, image, node, provider, store_id, builder_compute, vcpu, memory, state, detail, requested_by, created_at)
			VALUES ('g1', 'acme/app', 'snap', 'img', 'n', 'firecracker', 's', 'c1', 1, 1, 'building', 'how to end it', 'me', 't')`,
		); err != nil {
			return err
		}

		// AND A PUBLISHED ONE NOBODY ASKED OF ITS PASSKEYS (#2452).
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO goldens
			(id, scope, snapshot, image, node, provider, store_id, builder_compute, vcpu, memory, state, kind, requested_by, created_at)
			VALUES ('g2', 'browser', 'snap2', 'img', 'n', 'firecracker', 's', 'c2', 1, 1, 'published', 'browser', 'me', 't')`,
		); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_computes
			(id, kind, golden_id, node, provider, store_id, vcpu, memory, phase, created_at)
			VALUES ('c1', 'golden_build', 'g1', 'n', 'firecracker', 's', 1, 1, 'launching', 't')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	out := capture(t, func() {
		if _, err := runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath}); err != nil {
			t.Errorf("runCheck: %v", err)
		}
	})

	if !strings.Contains(out, "golden g1 has been trying to start") || !strings.Contains(out, "how to end it") {
		t.Errorf("check says:\n%s\nwant the waiting golden it holds", out)
	}

	if !strings.Contains(out, "whether browser golden g2 refuses passkeys is not known yet") {
		t.Errorf("check says:\n%s\nwant the browser golden nobody asked of its passkeys", out)
	}
}
