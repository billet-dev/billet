package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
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
		{[]string{"forget"}, "try remove, removals or abandon"},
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
		!strings.Contains(out, "by operator ana") || !strings.Contains(out, "at cephfs fsid homes/billet") {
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
