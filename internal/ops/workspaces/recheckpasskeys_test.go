package workspaces

import (
	"bytes"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// THE COMMAND FORGETS THE ANSWER AND SAYS SO ONLY THEN (#2452): the golden records nothing after it, and a
// golden no ledger holds is said not to be found, never reported as one that will be asked again.
func TestRecheckPasskeysForgetsTheAnswer(t *testing.T) {
	t.Parallel()

	cfgPath, stateDir := goldenHost(t)
	ledgertest.Seed(t, stateDir)

	id := strings.Repeat("a", 32)

	a, db, closeDB, err := app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO goldens
			(id, scope, image, vcpu, memory, provider, builder_compute, node, snapshot, kind, state, passkeys,
			 passkeys_product, created_at)
			VALUES ('`+id+`', '', 'i', 2, 1, 'firecracker', 'b', 'h1', 's', 'browser', 'published', 'not_refused', 'Chrome/160', 't')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if g, err := a.Golden(t.Context(), id); err != nil || g.Passkeys != workspace.GoldenPasskeysNotRefused {
		t.Fatalf("the golden reads %q, %v before the command", g.Passkeys, err)
	}

	closeDB()

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out}

	if err := goldens(t.Context(), env, []string{"recheck-passkeys", "--config", cfgPath,
		strings.Repeat("b", 32)}); !errors.Is(err, alloc.ErrGoldenNotFound) || out.Len() != 0 {
		t.Errorf("of no golden it answered %v and printed %q, want the golden not found", err, out.String())
	}

	if err := goldens(t.Context(), env, []string{"recheck-passkeys", "--config", cfgPath, id}); err != nil {
		t.Fatalf("recheck-passkeys: %v", err)
	}

	if !strings.Contains(out.String(), id) || !strings.Contains(out.String(), "again whether it refuses passkeys") {
		t.Errorf("it printed %q", out.String())
	}

	a, _, closeDB, err = app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()

	if g, err := a.Golden(t.Context(), id); err != nil || g.Passkeys != "" || g.PasskeysProduct != "" || g.PasskeysRound != 1 {
		t.Errorf("the golden records %q by %q in round %d, %v", g.Passkeys, g.PasskeysProduct, g.PasskeysRound, err)
	}
}
