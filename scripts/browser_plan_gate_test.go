package scripts_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"testing"
)

// THE BROWSER DEPLOYMENT'S PLAN GATE IS EXECUTED, NOT READ. Terraform's prevent_destroy cannot
// depend on a variable, so the module's README gives the jq program that refuses a plan which
// deletes, replaces or forgets the host, its state volume, its attachment or a KMS key, or moves
// one out of the module. This runs that program, taken from the README itself, over plans shaped
// as `terraform show -json` writes them.

const browserModuleReadme = "../terraform/modules/browser-deployment/README.md"

// planGate is the README's jq program: the single-quoted argument after `jq -e --arg mod ...`.
func planGate(t *testing.T) string {
	t.Helper()

	readme, err := os.ReadFile(browserModuleReadme)
	if err != nil {
		t.Fatal(err)
	}

	// EXACTLY ONE: a second program in this shape would leave which one this test runs to the
	// README's order.
	all := regexp.MustCompile(`(?s)jq -e --arg mod "\$\{MOD:\?[^}]*\}" '(.*?)'\n`).FindAllSubmatch(readme, -1)
	if len(all) != 1 {
		t.Fatalf("the README holds %d plan gates in the shape this test reads, want 1", len(all))
	}

	return string(all[0][1])
}

// change is one resource_changes entry: its address, module, previous address and actions.
func change(address, module, previous string, actions ...string) map[string]any {
	c := map[string]any{"address": address, "mode": "managed", "change": map[string]any{"actions": actions}}

	// THE TYPE IS EVERY FIXTURE'S: one without it would read as no protected resource whatever it is.
	typ := regexp.MustCompile(`(?:^|\.)(aws_[a-z0-9_]+)\.[^.]+$`).FindStringSubmatch(address)
	if typ == nil {
		panic("a plan fixture whose address names no resource type: " + address)
	}

	c["type"] = typ[1]

	if module != "" {
		c["module_address"] = module
	}

	if previous != "" {
		c["previous_address"] = previous
	}

	return c
}

func TestTheBrowserDeploymentsPlanGateRefusesWhatWouldLoseTheLedger(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq on PATH; the README's gate is a jq program")
	}

	gate := planGate(t)

	const mod = "module.browsers"

	const (
		ledgerMod = mod + ".module.ledger[0]"
		ledgerDB  = ledgerMod + ".aws_db_instance.ledger[0]"
	)

	held := []map[string]any{
		change(mod+".aws_instance.host", mod, "", "no-op"),
		change(mod+".aws_ebs_volume.state", mod, "", "no-op"),
		change(mod+".aws_volume_attachment.state", mod, "", "no-op"),
		change(mod+".aws_kms_key.sealing", mod, "", "no-op"),
	}

	with := func(c map[string]any) []map[string]any {
		out := []map[string]any{c}

		for _, h := range held {
			if h["address"] != c["address"] && h["address"] != c["previous_address"] {
				out = append(out, h)
			}
		}

		return out
	}

	for _, tc := range []struct {
		name    string
		changes []map[string]any
		pass    bool
	}{
		{"nothing of the module's changes", held, true},
		{"the host's tags change in place", with(change(mod+".aws_instance.host", mod, "", "update")), true},
		{"a bucket of the module is replaced", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change(mod+".aws_s3_bucket.artifacts", mod, "", "delete", "create")), true},
		{"a rename inside the module", with(change(mod+".aws_ebs_volume.data", mod, mod+".aws_ebs_volume.state", "no-op")), true},
		{"the state volume is deleted", with(change(mod+".aws_ebs_volume.state", mod, "", "delete")), false},
		{"the host is replaced", with(change(mod+".aws_instance.host", mod, "", "delete", "create")), false},
		{"the host is replaced create first", with(change(mod+".aws_instance.host", mod, "", "create", "delete")), false},
		{"the sealing key is forgotten and made anew", with(change(mod+".aws_kms_key.sealing", mod, "", "create", "forget")), false},
		{"the state volume is forgotten", with(change(mod+".aws_ebs_volume.state", mod, "", "forget")), false},
		{"the state volume is moved to the root", with(change("aws_ebs_volume.state", "", mod+".aws_ebs_volume.state", "no-op")), false},
		{"the attachment is moved to another module", with(change("module.other.aws_volume_attachment.state", "module.other",
			mod+".aws_volume_attachment.state", "no-op")), false},
		{"MOD names no module holding them", []map[string]any{change("module.other.aws_instance.host", "module.other", "", "no-op")}, false},
		{"the host is moved to a module of another name", with(change("module.retired.aws_instance.host", "module.retired",
			mod+".aws_instance.host", "no-op")), false},
		{"another module's instance is replaced", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change("module.other.aws_instance.runner", "module.other", "", "delete", "create")), true},
		// THE LEDGER IN POSTGRESQL (#2359), its database in the module's own state-rds-postgres.
		{"the ledger's database is kept", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change(ledgerDB, ledgerMod, "", "no-op")), true},
		{"the ledger's database changes in place", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change(ledgerDB, ledgerMod, "", "update")), true},
		{"the ledger's database alone is held", []map[string]any{change(ledgerDB, ledgerMod, "", "no-op")}, true},
		{"the ledger's database is replaced", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change(ledgerDB, ledgerMod, "", "delete", "create")), false},
		{"the ledger's database is deleted", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change(ledgerDB, ledgerMod, "", "delete")), false},
		{"the ledger's database is forgotten", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change(ledgerDB, ledgerMod, "", "forget")), false},
		{"the ledger's database is moved to the root", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change("aws_db_instance.ledger[0]", "", ledgerDB, "no-op")), false},
		{"the ledger's parameter group is replaced", append(with(change(mod+".aws_instance.host", mod, "", "no-op")),
			change(ledgerMod+".aws_db_parameter_group.ledger[0]", ledgerMod, "", "delete", "create")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			plan, err := json.Marshal(map[string]any{"format_version": "1.2", "resource_changes": tc.changes})
			if err != nil {
				t.Fatal(err)
			}

			cmd := exec.CommandContext(t.Context(), "jq", "-e", "--arg", "mod", mod, gate)
			cmd.Stdin = bytes.NewReader(plan)

			var stderr bytes.Buffer
			cmd.Stderr = &stderr

			err = cmd.Run()

			var exit *exec.ExitError

			switch {
			case err != nil && !errors.As(err, &exit):
				t.Fatalf("jq did not run: %v", err)
			case err != nil && exit.ExitCode() != 1:
				t.Fatalf("the gate failed to evaluate (exit %d): %s", exit.ExitCode(), stderr.String())
			case tc.pass && err != nil:
				t.Errorf("the gate refused a plan that keeps the ledger")
			case !tc.pass && err == nil:
				t.Errorf("the gate passed a plan that would lose what it guards")
			}
		})
	}
}

// gateSays runs the gate over changes with MOD set to mod: true where it passes the plan.
func gateSays(t *testing.T, gate, mod string, changes []map[string]any) bool {
	t.Helper()

	plan, err := json.Marshal(map[string]any{"format_version": "1.2", "resource_changes": changes})
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "jq", "-e", "--arg", "mod", mod, gate)
	cmd.Stdin = bytes.NewReader(plan)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err = cmd.Run()

	var exit *exec.ExitError

	switch {
	case err == nil:
		return true
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false
	default:
		t.Fatalf("MOD %s: the gate failed to evaluate: %v %s", mod, err, stderr.String())

		return false
	}
}

// A MODULE AT AN INDEX IS GUARDED AT EVERY INDEX OF ITS NAME: a reindex without a moved block,
// which deletes the deployment at its old index and makes it again at its new one, is refused
// whichever index MOD names and whichever one protected resource it loses; an indexed module that
// keeps its resources passes, and so does another module whose name only begins with its own.
func TestTheBrowserDeploymentsPlanGateGuardsEveryIndex(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq on PATH; the README's gate is a jq program")
	}

	gate := planGate(t)
	protected := []string{"aws_instance.host", "aws_ebs_volume.state", "aws_volume_attachment.state", "aws_kms_key.sealing"}

	at := func(mod string, actions ...string) []map[string]any {
		var out []map[string]any
		for _, r := range protected {
			out = append(out, change(mod+"."+r, mod, "", actions...))
		}

		return out
	}

	for _, pair := range [][2]string{
		{`module.browsers["blue"]`, `module.browsers["green"]`},
		{`module.browsers[0]`, `module.browsers[1]`},
		// A KEY HOLDING ']' on either side: the index is taken whole, never to its first bracket.
		{`module.browsers["bl]ue"]`, `module.browsers["green"]`},
		{`module.browsers["blue"]`, `module.browsers["gr]een"]`},
	} {
		old, next := pair[0], pair[1]

		// KEPT: no-op and in place at its own index pass.
		if !gateSays(t, gate, old, at(old, "no-op")) || !gateSays(t, gate, old, at(old, "update")) {
			t.Errorf("MOD %s: the gate refused an indexed deployment that keeps its resources", old)
		}

		// A SIBLING MODULE whose name only begins with this one's may replace its own instance.
		other := append(at(old, "no-op"), change(`module.browsers2["blue"].aws_instance.host`, `module.browsers2["blue"]`, "",
			"delete", "create"))
		if !gateSays(t, gate, old, other) {
			t.Errorf("MOD %s: the gate refused a plan replacing module.browsers2's instance", old)
		}

		// MOVED TO THE NEW INDEX by a moved block: the module's name still holds every one.
		var moved []map[string]any
		for _, r := range protected {
			moved = append(moved, change(next+"."+r, next, old+"."+r, "no-op"))
		}

		for _, mod := range []string{old, next} {
			if !gateSays(t, gate, mod, moved) {
				t.Errorf("MOD %s: the gate refused a reindex its moved blocks carry", mod)
			}
		}

		// A SIBLING INDEX MOVED AWAY and replaced, with MOD's own index unchanged.
		away := append(at(next, "no-op"), change("module.retired.aws_instance.host", "module.retired", old+".aws_instance.host",
			"delete", "create"))
		if gateSays(t, gate, next, away) {
			t.Errorf("MOD %s: the gate passed %s's instance moved away and replaced", next, old)
		}

		// REINDEXED, one protected resource at a time, deleted or forgotten at the old index.
		for _, r := range protected {
			for _, lost := range []string{"delete", "forget"} {
				changes := at(next, "create")
				changes = append(changes, change(old+"."+r, old, "", lost))

				for _, mod := range []string{old, next} {
					if gateSays(t, gate, mod, changes) {
						t.Errorf("MOD %s: the gate passed a reindex that %ss %s at %s", mod, lost, r, old)
					}
				}
			}
		}
	}
}

// THE SAME OBJECT UNDER ANOTHER ADDRESS: an import of the module's instance elsewhere, replaced
// there, would terminate it while the module's own address stays a no-op; the gate refuses it by
// the object's id, and passes an unrelated replacement.
func TestTheBrowserDeploymentsPlanGateKnowsAnObjectByItsID(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("no jq on PATH; the README's gate is a jq program")
	}

	gate := planGate(t)

	const mod = "module.browsers"

	withID := func(c map[string]any, before, importing string) map[string]any {
		ch, ok := c["change"].(map[string]any)
		if !ok {
			t.Fatal("a plan fixture with no change")
		}
		if before != "" {
			ch["before"] = map[string]any{"id": before}
		}

		if importing != "" {
			ch["importing"] = map[string]any{"id": importing}
		}

		return c
	}

	held := []map[string]any{
		withID(change(mod+".aws_instance.host", mod, "", "no-op"), "i-0host", ""),
		withID(change(mod+".aws_ebs_volume.state", mod, "", "no-op"), "vol-0state", ""),
		withID(change(mod+".aws_kms_key.sealing", mod, "", "no-op"), "key-sealing", ""),
	}

	for _, tc := range []struct {
		name  string
		other map[string]any
		pass  bool
	}{
		{"an import of the host elsewhere, replaced", withID(change("module.other.aws_instance.host", "module.other", "",
			"delete", "create"), "i-0host", "i-0host"), false},
		{"an import of the state volume elsewhere, forgotten", withID(change("aws_ebs_volume.copy", "", "", "forget"), "",
			"vol-0state"), false},
		{"another instance replaced", withID(change("module.other.aws_instance.runner", "module.other", "", "delete", "create"),
			"i-0runner", ""), true},
		{"an import of the host elsewhere, kept", withID(change("module.other.aws_instance.host", "module.other", "", "no-op"),
			"i-0host", "i-0host"), true},
	} {
		changes := append(append([]map[string]any{}, held...), tc.other)

		if got := gateSays(t, gate, mod, changes); got != tc.pass {
			t.Errorf("%s: the gate passed %v, want %v", tc.name, got, tc.pass)
		}
	}
}
