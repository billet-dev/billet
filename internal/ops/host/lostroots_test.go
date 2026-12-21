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

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/state"
)

type fakeLostRoots struct {
	roots []alloc.LostRoot
	err   error
}

func (f fakeLostRoots) LostRoots(context.Context) ([]alloc.LostRoot, error) { return f.roots, f.err }

// billet check SAYS HOW MANY LOST ROOTS ARE LEFT AND WHY EACH IS (#2336): none says nothing, an unread ledger is said,
// and what holds one now is said over what an earlier ask answered.
func TestCheckSaysWhichLostRootsAreLeftAndWhy(t *testing.T) {
	t.Parallel()

	say := func(f fakeLostRoots) string {
		var out bytes.Buffer

		reportLostRoots(t.Context(), cli.Env{Stdout: &out}, f)

		return out.String()
	}

	if got := say(fakeLostRoots{}); got != "" {
		t.Errorf("with none left it said %q", got)
	}

	if got := say(fakeLostRoots{err: errors.New("the ledger is locked")}); !strings.Contains(got,
		"could not be read: the ledger is locked") {
		t.Errorf("an unread ledger was said as %q", got)
	}

	got := say(fakeLostRoots{roots: []alloc.LostRoot{
		{Compute: "c-new", Node: "h1", Store: "s1"},
		{Compute: "c-open", Node: "h1", Store: "s1", Detail: "it is open by client.7", AskedAt: "T1"},
		{Compute: "c-held", Node: "h1", Store: "s1", Workspace: "ws-9", Held: true, Detail: "an old answer"},
		{Compute: "c-build", Node: "h1", Store: "s1", Golden: "g-3", Held: true},
		{Compute: "c-wait", Node: "h1", Store: "s1", Workspace: "ws-7", Held: true, Recovering: true,
			Detail: "it holds a snapshot", AskedAt: "T2"},
		{Compute: "c-rec", Node: "h1", Store: "s1", Workspace: "ws-8", Held: true, Recovering: true},
	}})

	for _, want := range []string{
		"6 root disk(s) lost hosts left in their stores: 1 waiting their turn, 2 not discarded when last tried, 3 held",
		"c-wait, lost with h1, in s1: it holds a snapshot (asked T2); its workspace's recovery waits for it",
		"c-new, lost with h1, in s1: not asked for yet",
		"c-open, lost with h1, in s1: it is open by client.7 (asked T1)",
		"c-held, lost with h1, in s1: it carries a suspension workspace ws-9 may still need",
		"c-build, lost with h1, in s1: its golden g-3 is not past its build",
		"c-rec, lost with h1, in s1: it carries a suspension its workspace's recovery gives up",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("check said %q, want it to say %q", got, want)
		}
	}

	many := make([]alloc.LostRoot, lostRootsNamed+3)
	for i := range many {
		many[i] = alloc.LostRoot{Compute: fmt.Sprintf("c%d", i)}
	}

	many[len(many)-1].Detail = "it is stuck"

	if got := say(fakeLostRoots{roots: many}); !strings.Contains(got, "and 3 more") || strings.Contains(got, "c10,") ||
		!strings.Contains(got, "it is stuck") {
		t.Errorf("a long list was said as %q, want ten named, the stuck one among them, and the rest counted", got)
	}
}

// billet check ITSELF SAYS THEM (#2336), of the ledger its configuration names.
func TestCheckReportsTheLostRootsOfItsLedger(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "1")

	cfgPath := checkConfigFixture(t)

	db, err := state.Open(t.Context(), filepath.Join(filepath.Dir(cfgPath), "server"))
	if err != nil {
		t.Fatal(err)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_computes
			(id, kind, node, provider, store_id, vcpu, memory, phase, gone_proof, created_at)
			VALUES ('c1', 'browser_session', 'n', 'firecracker', 's', 1, 1, 'gone', 'operator_forced', 't')`)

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

	if !strings.Contains(out, "c1, lost with n, in s: not asked for yet") {
		t.Errorf("check says:\n%s\nwant the lost root it holds", out)
	}
}
