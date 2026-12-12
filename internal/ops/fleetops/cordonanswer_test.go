package fleetops

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// cordonFixturesRoot is where the host role's cordon parser reads what these commands
// answer (node-cordon-answer.yml).
const cordonFixturesRoot = "../../../ansible_collections/billet_dev/billet/tests/fixtures/node-cordon"

// runJSON runs a command as an operator named ops and decodes its one JSON answer.
func runJSON(t *testing.T, cmd func(env cli.Env) error) (string, map[string]any) {
	t.Helper()

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: func(k string) string {
		if k == "SUDO_USER" {
			return "ops"
		}

		return os.Getenv(k)
	}}
	if err := cmd(env); err != nil {
		t.Fatalf("the command answered %v, said %q", err, out.String())
	}

	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("the answer is not one JSON object: %v\n%s", err, out.String())
	}

	return out.String(), parsed
}

// pinned replaces the answer's time and actor, which this machine and clock decide, with
// the fixture's, after checking they are what the role reads: a time when one is named,
// and an actor beside it.
func pinned(t *testing.T, out string, parsed map[string]any) string {
	t.Helper()

	at, okAt := parsed["cordoned_at"].(string)
	actor, okActor := parsed["actor"].(string)

	if !okAt || !okActor {
		t.Fatalf("the answer's cordoned_at and actor are %T and %T, want strings", parsed["cordoned_at"], parsed["actor"])
	}

	if at != "" {
		if !strings.HasPrefix(actor, "ops") {
			t.Fatalf("the cordon's actor is %q, want the operator's", actor)
		}

		out = strings.ReplaceAll(out, at, "2026-12-09T08:00:00.123456789Z")
		out = strings.ReplaceAll(out, `"`+actor+`"`, `"ops@controller"`)
	}

	return out
}

// THE CORDON'S ANSWERS ARE WHAT THE HOST ROLE READS (#1673): `drain --node --json` names the
// cordon that stands and whether it stood already, `resume --node --cordoned-at --json`
// whether it cleared that cordon and the one that stands after it, exactly these members,
// written to the role's fixtures by the commands themselves. A resume naming another
// cordon's time leaves the cordon that stands.
func TestTheCordonAnswersAreTheRolesFixtures(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	a := cordonFixtureAllocator(t, db, cfg)
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "node-a", Provider: config.ProviderDocker, VCPU: 4, Memory: 8 * config.GiB,
	}); err != nil {
		t.Fatal(err)
	}

	answers := map[string]string{}

	drain := func(env cli.Env) error {
		return Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "node-a", "--json"})
	}

	out, taken := runJSON(t, drain)
	if taken["already"] != false || taken["node"] != "node-a" || taken["cordoned_at"] == "" {
		t.Fatalf("a first cordon answered %v, want one this call took", taken)
	}
	answers["cordoned"] = pinned(t, out, taken)

	out, again := runJSON(t, drain)
	if again["already"] != true || again["cordoned_at"] != taken["cordoned_at"] {
		t.Fatalf("a second cordon answered %v, want the first standing", again)
	}
	answers["already"] = pinned(t, out, again)

	resume := func(at string) func(env cli.Env) error {
		return func(env cli.Env) error {
			return Resume(t.Context(), env, []string{
				"--config", cfgPath, "--node", "node-a", "--cordoned-at", at, "--json",
			})
		}
	}

	out, kept := runJSON(t, resume("2000-01-01T00:00:00Z"))
	if kept["resumed"] != false || kept["cordoned_at"] != taken["cordoned_at"] {
		t.Fatalf("a resume of another cordon answered %v, want the standing cordon left", kept)
	}
	answers["kept"] = pinned(t, out, kept)

	takenAt, ok := taken["cordoned_at"].(string)
	if !ok {
		t.Fatalf("the cordon's time is %T, want a string", taken["cordoned_at"])
	}

	out, resumed := runJSON(t, resume(takenAt))
	if resumed["resumed"] != true || resumed["cordoned_at"] != "" || resumed["actor"] != "" {
		t.Fatalf("a resume of the cordon taken answered %v, want it cleared", resumed)
	}
	answers["resumed"] = pinned(t, out, resumed)

	for name, members := range map[string][]string{
		"cordoned": {"actor", "already", "cordoned_at", "node"}, "already": {"actor", "already", "cordoned_at", "node"},
		"kept": {"actor", "cordoned_at", "node", "resumed"}, "resumed": {"actor", "cordoned_at", "node", "resumed"},
	} {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(answers[name]), &parsed); err != nil {
			t.Fatal(err)
		}

		got := make([]string, 0, len(parsed))
		for k := range parsed {
			got = append(got, k)
		}
		slices.Sort(got)

		if !slices.Equal(got, members) {
			t.Errorf("%s answers members %v, want %v", name, got, members)
		}

		compareCordonFixture(t, name, answers[name])
	}
}

func compareCordonFixture(t *testing.T, name, out string) {
	t.Helper()

	path := filepath.Join(cordonFixturesRoot, name+".json")

	if os.Getenv("BILLET_UPDATE_FIXTURES") == "1" {
		if err := os.MkdirAll(cordonFixturesRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}

		return
	}

	want, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: the fixture is missing (BILLET_UPDATE_FIXTURES=1 writes it):\n%s", name, out)

		return
	}
	if err != nil {
		t.Fatal(err)
	}

	if string(want) != out {
		t.Errorf("%s: the fixture differs from the command's answer:\n--- fixture\n%s\n--- command\n%s", name, want, out)
	}
}
