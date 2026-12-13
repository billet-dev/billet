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

	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"remove", "--config", cfgPath, "--user", "7", "--by", "ana"}, "--org ID --user ID"},
		{[]string{"remove", "--config", cfgPath, "--org", "9", "--user", "7"}, "pass --by NAME"},
		{[]string{"remove", "--config", cfgPath, "--org", "9", "--user", "7", "--by", "ana"}, "names no backend"},
		{[]string{"removals", "--config", cfgPath, "--org", "9"}, "--org ID --user ID"},
		{[]string{"forget"}, "try remove or removals"},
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

	r, err := a.BeginHomeRemoval(t.Context(), 9, 7, config.HomesCephFS, "operator ana")

	closeDB()

	if err != nil {
		t.Fatalf("BeginHomeRemoval: %v", err)
	}

	out, err = runHomes(t, "removals", "--config", cfgPath, "--org", "9", "--user", "7")
	if err != nil || !strings.Contains(out, r.ID) || !strings.Contains(out, "OPEN (not proved done)") ||
		!strings.Contains(out, "by operator ana") {
		t.Fatalf("an open removal listed %q, %v; want it named open, with who asked", out, err)
	}
}
