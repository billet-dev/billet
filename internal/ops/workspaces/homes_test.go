package workspaces

import (
	"bytes"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

func runHomes(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader(""),
		Getenv: func(string) string { return "" }}, append([]string{"homes"}, args...))

	return out.String(), err
}

// A HOME'S REMOVAL NAMES ITS OWNER BY GITHUB'S IDS AND WHO REMOVED IT (#1465), refuses on a
// deployment whose homes cannot be removed, and its record says what became of it, an open
// one as open.
func TestAHomeRemovalCommandNamesItsOwnerAndSaysWhatBecameOfIt(t *testing.T) {
	cfgPath := secretsHost(t)

	// THE LEDGER AS A CONTROL PLANE LEAVES IT, opened and migrated once, which a report's
	// read-only open needs.
	if _, _, closeDB, err := app.OpenOperator(t.Context(), cfgPath); err != nil {
		t.Fatalf("OpenOperator: %v", err)
	} else {
		closeDB()
	}

	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"remove", "--config", cfgPath, "--user", "7", "--by", "ana"}, "--org ID --user ID"},
		{[]string{"remove", "--config", cfgPath, "--org", "9", "--user", "7"}, "pass --by NAME"},
		{[]string{"remove", "--config", cfgPath, "--org", "9", "--user", "7", "--by", "ana"}, "names no backend"},
		{[]string{"removals", "--config", cfgPath, "--org", "9"}, "--org ID --user ID"},
		{[]string{"forget"}, "try remove, removals, abandon, keys or settle-key"},
		{[]string{"remove", "--config", cfgPath, "--org", "9", "--user", "7", "--by", strings.Repeat("a", 250)},
			"--by is too long"},
		{[]string{"abandon", "--config", cfgPath, "0123456789abcdef0123456789abcdef"}, "pass --by NAME"},
	} {
		if _, err := runHomes(t, c.args...); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("homes %v answered %v; want it refused, saying %q", c.args, err, c.says)
		}
	}

	out, err := runHomes(t, "removals", "--config", cfgPath, "--org", "9", "--user", "7")
	if err != nil || !strings.Contains(out, "No removal of owner 9/7's home is recorded") {
		t.Fatalf("an owner with no removal listed %q, %v", out, err)
	}

	a, _, closeDB, err := app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatalf("OpenOperator: %v", err)
	}

	r, err := a.BeginHomeRemoval(t.Context(), 9, 7, config.HomesCephFS, "cephfs fsid homes/billet", "",
		"operator ana")

	closeDB()

	if err != nil {
		t.Fatalf("BeginHomeRemoval: %v", err)
	}

	out, err = runHomes(t, "removals", "--config", cfgPath, "--org", "9", "--user", "7")
	if err != nil || !strings.Contains(out, r.ID) || !strings.Contains(out, "OPEN (not proved done") ||
		!strings.Contains(out, "by operator ana") ||
		!strings.Contains(out, "at cephfs fsid homes/billet bound to nothing") {
		t.Fatalf("an open removal listed %q, %v; want it named open, with who asked and where", out, err)
	}

	if out, err := runHomes(t, "abandon", "--config", cfgPath, r.ID, "--by", "bo"); err != nil ||
		!strings.Contains(out, "Abandoned removal "+r.ID) {
		t.Fatalf("abandon answered %q, %v", out, err)
	}

	out, err = runHomes(t, "removals", "--config", cfgPath, "--org", "9", "--user", "7")
	if err != nil || !strings.Contains(out, "ABANDONED") || !strings.Contains(out, "abandoned by operator bo") {
		t.Fatalf("an abandoned removal listed %q, %v", out, err)
	}
}

// efsHomesHost is secretsHost's deployment with EFS homes: a configuration a removal of an EFS home reads.
func efsHomesHost(t *testing.T) string {
	t.Helper()

	cfgPath := secretsHost(t)

	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	withHomes := strings.Replace(string(body), "  max_memory: 32GiB\n", `  max_memory: 32GiB
  workspaces:
    golden_images: [acme-web@verified]
    max_vcpu: 4
    max_memory: 8GiB
    network:
      egress:
        allow: [registry.npmjs.org]
    homes:
      backend: efs
      efs:
        region: us-west-2
        file_system_id: fs-0123456789abcdef0
        client_role_arn: arn:aws:iam::123456789012:role/billet-homes-client
`, 1)
	if withHomes == string(body) {
		t.Fatal("the test's configuration no longer has the line the homes block goes under")
	}

	if err := os.WriteFile(cfgPath, []byte(withHomes), 0o600); err != nil {
		t.Fatal(err)
	}

	return cfgPath
}

// A REMOVAL NAMED IS CARRIED ON OR NOTHING IS (#1465): `homes remove --removal ID` hands the removal it names
// to the command, which refuses one that is not the owner's open removal and begins none in its place.
func TestARemovalNamedOnTheCommandLineIsCarriedOnOrNothingIs(t *testing.T) {
	cfgPath := efsHomesHost(t)

	a, db, closeDB, err := app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatalf("OpenOperator: %v", err)
	}

	// THE LEDGER BOUND TO THIS HOST'S DEPLOYMENT, as its controller's claim binds it: a removal is refused on one
	// bound to none (#2278).
	bindLedger(t, cfgPath, db)

	err = a.RecordEFSHomeAccessPoint(t.Context(), "fs-0123456789abcdef0", 9, 7, alloc.EFSHomeAccessPoint{
		ID: "fsap-0123456789abcdef0", ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" +
			"fsap-0123456789abcdef0"})

	var r alloc.HomeRemoval
	if err == nil {
		r, err = a.RequestHomeRemoval(t.Context(), 9, 7, config.HomesEFS, "efs us-west-2 fs-0123456789abcdef0",
			"fs-0123456789abcdef0", "")
	}

	if err == nil {
		err = a.AbandonHomeRemoval(t.Context(), r.ID, "operator bo")
	}

	closeDB()

	if err != nil {
		t.Fatal(err)
	}

	// AN OPTION TAKEN AS A NAME, as `--by $NAME --removal=ID` with $NAME empty gives: refused, never a removal
	// begun with the one named unread.
	if _, err := runHomes(t, "remove", "--config", cfgPath, "--org", "9", "--user", "7", "--by",
		"--removal="+r.ID); err == nil || !strings.Contains(err.Error(), "reads as an option") {
		t.Errorf("remove with --by given the next option answered %v; want it refused", err)
	}

	// A FLAG GIVEN TWICE, or a removal swallowed by another flag and its value replaced after: refused.
	for _, tc := range []struct {
		line []string
		says string
	}{
		{[]string{"--by", "--removal=" + r.ID, "--by", "ana"}, "--by is given more than once"},
		{[]string{"--by", "ana", "--removal", r.ID, "--removal", "0123456789abcdef0123456789abcdef"},
			"--removal is given more than once"},
		{[]string{"--by", "ana", "--config", "--removal=" + r.ID, "--config", cfgPath},
			"taken as another flag's value"},
	} {
		args := append([]string{"remove", "--config", cfgPath, "--org", "9", "--user", "7"}, tc.line...)
		if _, err := runHomes(t, args...); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("remove %v answered %v; want it refused, saying %q", tc.line, err, tc.says)
		}
	}

	// A `--` TAKEN AS A NAME, a removal after it swallowed too: refused, never a removal begun.
	if _, err := runHomes(t, "remove", "--config", cfgPath, "--org", "9", "--user", "7", "--by", "--", "--by",
		"--removal="+r.ID, "--by", "ana"); err == nil || !strings.Contains(err.Error(), "--by is given more than once") {
		t.Errorf("remove with a `--` swallowed answered %v; want it refused", err)
	}

	// AN OWNER'S FLAG SWALLOWED, or given twice, in a listing: refused, never everyone's listed.
	for _, line := range [][]string{
		{"removals", "--history", "--config", "--org=9", "--config", cfgPath},
		{"removals", "--history", "--config", cfgPath, "--org", "9", "--org", "9", "--user", "7"},
	} {
		if _, err := runHomes(t, line...); err == nil || !strings.Contains(err.Error(), "each given once") {
			t.Errorf("homes %v answered %v; want it refused", line, err)
		}
	}

	// A LISTING SWALLOWED BY ANOTHER FLAG, and another left in its place, or one given twice: refused.
	for _, line := range [][]string{
		{"removals", "--config", "--open", "--config", cfgPath, "--history"},
		{"removals", "--config", "--history", "--config", cfgPath, "--open"},
		{"removals", "--config", cfgPath, "--history", "--history=false", "--open"},
		{"removals", "--config", cfgPath, "--open", "--open"},
	} {
		if _, err := runHomes(t, line...); err == nil || !strings.Contains(err.Error(), "is given once, standing on "+
			"its own") {
			t.Errorf("homes %v answered %v; want it refused", line, err)
		}
	}

	// AN OWNER'S ID IS WRITTEN AS ONE: never a base guessed, a sign or a padding read as another id, on the
	// listing and on the removal alike.
	for _, id := range []string{"010", "0x9", "+9", "-9", "9.0", " 9"} {
		for _, line := range [][]string{
			{"removals", "--config", cfgPath, "--org", id, "--user", "7"},
			{"remove", "--config", cfgPath, "--org", id, "--user", "7", "--by", "ana"},
			{"remove", "--config", cfgPath, "--org", "9", "--user", id, "--by", "ana"},
		} {
			if _, err := runHomes(t, line...); err == nil || !strings.Contains(err.Error(), "is no GitHub id") {
				t.Errorf("homes %v answered %v; want it refused as no GitHub id", line, err)
			}
		}
	}

	// THE OWNER WHOSE HOME GOES IS NAMED ONCE, by flags the parse set: a second id, or one swallowed, refused.
	for _, tc := range []struct {
		line []string
		says string
	}{
		{[]string{"--org", "9", "--user", "7", "--user", "8"}, "each given once"},
		{[]string{"--org", "9", "--org", "10", "--user", "7"}, "each given once"},
		{[]string{"--org", "9", "--config", "--user=7", "--config", cfgPath}, "taken as another flag's value"},
	} {
		args := append(append([]string{"remove", "--config", cfgPath}, tc.line...), "--by", "ana")
		if _, err := runHomes(t, args...); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("remove %v answered %v; want it refused, saying %q", tc.line, err, tc.says)
		}
	}

	// NAMED AS NOTHING: refused, never taken as a removal begun.
	for _, empty := range []string{"--removal=", "--removal= "} {
		_, err := runHomes(t, "remove", "--config", cfgPath, "--org", "9", "--user", "7", empty, "--by", "ana")
		if err == nil || !strings.Contains(err.Error(), "--removal names no removal") {
			t.Errorf("remove %s answered %v; want it refused, naming no removal", empty, err)
		}
	}

	_, err = runHomes(t, "remove", "--config", cfgPath, "--org", "9", "--user", "7", "--removal", r.ID, "--by", "ana")
	if err == nil || !strings.Contains(err.Error(), "removal "+r.ID+" is not open") {
		t.Fatalf("remove naming the abandoned %s answered %v; want it refused as not open", r.ID, err)
	}

	a, _, closeDB, err = app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatalf("OpenOperator: %v", err)
	}
	defer closeDB()

	if _, open, err := a.OpenHomeRemoval(t.Context(), 9, 7); err != nil || open {
		t.Fatalf("a removal named and refused opened one (%t, %v)", open, err)
	}
}

// THE LISTINGS SAY WHAT THE LEDGER HOLDS (#1465): --open every owner's open removal and no other, --history every
// move newest first with who made it, and an owner's history theirs alone.
func TestTheRemovalListingsSayWhatTheLedgerHolds(t *testing.T) {
	cfgPath := efsHomesHost(t)

	a, _, closeDB, err := app.OpenOperator(t.Context(), cfgPath)
	if err != nil {
		t.Fatalf("OpenOperator: %v", err)
	}

	open, err := a.BeginHomeRemoval(t.Context(), 9, 7, config.HomesCephFS, "cephfs fsid homes/billet", "",
		"operator ana")

	var done alloc.HomeRemoval
	if err == nil {
		done, err = a.BeginHomeRemoval(t.Context(), 9, 8, config.HomesCephFS, "cephfs fsid homes/billet", "",
			"operator bo")
	}

	if err == nil {
		err = a.FinishHomeRemoval(t.Context(), done.ID, "operator cy", "removed")
	}

	closeDB()

	if err != nil {
		t.Fatal(err)
	}

	out, err := runHomes(t, "removals", "--config", cfgPath, "--open")
	if err != nil || !strings.Contains(out, open.ID) || strings.Contains(out, done.ID) {
		t.Fatalf("--open listed %q, %v; want %s alone", out, err, open.ID)
	}

	out, err = runHomes(t, "removals", "--config", cfgPath, "--history")
	if err != nil {
		t.Fatal(err)
	}

	// NEWEST FIRST, each with who made it.
	moves := []string{"carried_out  owner 9/8  removal " + done.ID + "  by operator cy",
		"requested    owner 9/8  removal " + done.ID + "  by operator bo",
		"requested    owner 9/7  removal " + open.ID + "  by operator ana"}
	at := -1

	for _, m := range moves {
		i := strings.Index(out, m)
		if i <= at {
			t.Fatalf("--history listed %q; want %q after what came before it, newest first", out, m)
		}

		at = i
	}

	out, err = runHomes(t, "removals", "--config", cfgPath, "--history", "--org", "9", "--user", "8")
	if err != nil || strings.Contains(out, open.ID) || !strings.Contains(out, moves[0]) ||
		strings.Index(out, moves[1]) <= strings.Index(out, moves[0]) {
		t.Fatalf("owner 9/8's history listed %q, %v; want their two moves, newest first, theirs alone", out, err)
	}
}

// bindLedger binds db's ledger to the deployment cfgPath's identity directory holds, as a controller's claim does.
func bindLedger(t *testing.T, cfgPath string, db *state.DB) {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	deployment, found, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
	if err != nil || !found {
		t.Fatalf("the host's deployment identity: %q, %t, %v", deployment, found, err)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO deployment_binding (id, deployment_id, bound_at)
			VALUES (1, $1, $2)`, deployment, time.Now().UTC().Format(time.RFC3339Nano))

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A CEPHFS REMOVAL IS LISTED WITH WHAT IT IS BOUND TO WHOLE (#2244): its incarnation, the generation and whether its
// home held its guard, which a removal carried out by hand compares before it deletes anything.
func TestACephFSRemovalIsListedWithItsGenerationAndGuard(t *testing.T) {
	t.Parallel()

	for what, c := range map[string]struct {
		guard alloc.HomeGuard
		want  string
	}{
		"guarded": {alloc.HomeGuard{Generation: "0123456789abcdef", Guarded: true},
			"bound to 630acf60-1373-4b66-97ea-36306f84bb09 (generation 0123456789abcdef, guarded)"},
		"made before guards": {alloc.HomeGuard{},
			"bound to 630acf60-1373-4b66-97ea-36306f84bb09 (generation none, unguarded)"},
		"a generation alone": {alloc.HomeGuard{Generation: "0123456789abcdef"},
			"(generation 0123456789abcdef, unguarded)"},
	} {
		var out bytes.Buffer

		printHomeRemoval(cli.Env{Stdout: &out, Stderr: &out}, &alloc.HomeRemoval{ID: "r1", Org: 9, User: 7,
			Backend: config.HomesCephFS, Place: "cephfs fsid homes/billet",
			Target: "630acf60-1373-4b66-97ea-36306f84bb09", Open: true, Guard: c.guard})

		if !strings.Contains(out.String(), c.want) {
			t.Errorf("%s: the removal is listed as\n%s\nwant %q", what, out.String(), c.want)
		}
	}
}
