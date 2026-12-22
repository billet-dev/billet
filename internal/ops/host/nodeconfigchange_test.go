package host

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/billet-dev/billet/internal/cli"
)

// changeTestConfig is a node-only billet.yaml whose state lives under dir.
func changeTestConfig(dir string) string {
	return `node:
  server_addr: 10.0.0.1:7717
  provider: docker
  name: fc-1
  state_dir: ` + filepath.Join(dir, "node") + `
  lock_dir: ` + filepath.Join(dir, "lock") + `
  max_vcpu: 8
  max_memory: 32GiB
  tls:
    cert: ` + filepath.Join(dir, "tls", "node.crt") + `
    key: ` + filepath.Join(dir, "tls", "node.key") + `
    ca: ` + filepath.Join(dir, "tls", "ca.crt") + `
tiers:
  - label: billet-2vcpu
    provider: docker
    vcpu: 2
    memory: 8GiB
    image: ubuntu:24.04
`
}

// runConfigChange runs `billet node config-change` on two bodies and returns
// its answer.
func runConfigChange(t *testing.T, installed, candidate string) configChangeAnswer {
	t.Helper()

	answer, _ := runConfigChangeRaw(t, installed, candidate)

	return answer
}

// runConfigChangeRaw is runConfigChange with the bytes the command printed,
// which are what the roles read.
func runConfigChangeRaw(t *testing.T, installed, candidate string) (configChangeAnswer, string) {
	t.Helper()

	dir := t.TempDir()
	a, b := filepath.Join(dir, "installed.yaml"), filepath.Join(dir, "candidate.yaml")
	mustOK(t, os.WriteFile(a, []byte(installed), 0o600))
	mustOK(t, os.WriteFile(b, []byte(candidate), 0o600))

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: os.Getenv}
	if err := NodeConfigChange(t.Context(), env, []string{"--installed", a, "--candidate", b, "--json"}); err != nil {
		t.Fatalf("config-change: %v\n%s", err, out.String())
	}

	var answer configChangeAnswer
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("the answer is not JSON: %v\n%s", err, out.String())
	}
	if answer.Schema != configChangeSchema {
		t.Errorf("schema %d, want %d", answer.Schema, configChangeSchema)
	}

	return answer, out.String()
}

// A NODE KEEPS RUNNING ONLY WHEN WHAT IT READS IS UNCHANGED (#183): a tier of
// another provider added to a shared catalogue, or a nodes: policy entry, is
// keep; a change under node: or any other key it reads is restart; and so is
// everything billet cannot prove, a file that does not load and a host that
// runs the control plane too.
//
// Mutations: dropping a key from nodeIgnores turns a keep case into restart;
// skipping the server check or the load check turns its restart into keep.
func TestNodeConfigChangeKeepsANodeOnlyForWhatItDoesNotRead(t *testing.T) {
	dir := t.TempDir()
	base := changeTestConfig(dir)

	tartTier := base + `  - label: billet-macos
    provider: tart
    node: mac-1
    guest_os: macos
    vcpu: 4
    memory: 8GiB
    image: ghcr.io/example/macos:latest
`
	nodesPolicy := base + `nodes:
  - name: mac-1
    provider: tart
    guest_os: [macos]
`
	reordered := strings.Replace(base, "  max_vcpu: 8\n  max_memory: 32GiB\n", "  max_memory: 32GiB\n  max_vcpu: 8\n", 1)
	commented := "# Rendered by the role: change the inventory, not this file.\n" + base
	nodeChanged := strings.Replace(base, "max_vcpu: 8", "max_vcpu: 6", 1)
	siteAdded := strings.Replace(base, "node:\n", "images:\n  accept: [ubuntu]\nnode:\n", 1)
	// A COMBINED HOST THAT LOADS, so the control-plane cases are decided by the
	// control-plane rule and not by a refusal to load.
	withServer := `server:
  listen: 127.0.0.1:7717
  state_dir: ` + filepath.Join(dir, "server") + `
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 1
  installation_id: 2
  private_key_path: ` + filepath.Join(dir, "app.pem") + `
node:
  server_addr: 127.0.0.1:7717
  provider: docker
  name: cp-1
  state_dir: ` + filepath.Join(dir, "node") + `
  lock_dir: ` + filepath.Join(dir, "lock") + `
tiers:
  - label: billet-2vcpu
    provider: docker
    vcpu: 2
    memory: 8GiB
    image: ubuntu:24.04
`
	broken := strings.Replace(base, "max_vcpu: 8", "max_vcpu: eight", 1)
	// THE BLOCK THE MEASURED CONVERGE ADDED (#1650), read only by the commands that
	// back the host up.
	backupAdded := base + "backup:\n  s3:\n    bucket: billet-archives\n    region: us-east-1\n"
	// ONE BOOLEAN TO YAML, TWO NAMES TO billet: the untyped documents agree
	// and the loaded configurations do not.
	trueName := strings.Replace(base, "name: fc-1", "name: true", 1)
	trueNameUpper := strings.Replace(base, "name: fc-1", "name: TRUE", 1)

	for _, c := range []struct {
		name, installed, candidate, verdict, why string
	}{
		{"identical", base, base, configChangeKeep, ""},
		{"another provider's tier added", base, tartTier, configChangeKeep, "tiers"},
		{"a nodes: entry added", base, nodesPolicy, configChangeKeep, "nodes"},
		{"a backup block added", base, backupAdded, configChangeKeep, "backup"},
		{"keys reordered", base, reordered, configChangeKeep, ""},
		{"a comment added", base, commented, configChangeKeep, ""},
		{"the node block changed", base, nodeChanged, configChangeRestart, "[node]"},
		{"another key the node reads", base, siteAdded, configChangeRestart, "images"},
		{"the candidate runs a control plane", base, withServer, configChangeRestart, "this host runs the control plane too"},
		{"the installed one ran a control plane", withServer, base, configChangeRestart, "this host runs the control plane too"},
		{"the candidate does not load", base, broken, configChangeRestart, "does not load"},
		{"a name YAML reads as the same boolean", trueName, trueNameUpper, configChangeRestart, "as billet loads it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := runConfigChange(t, c.installed, c.candidate)
			if got.Verdict != c.verdict {
				t.Fatalf("verdict %q (%s), want %q", got.Verdict, got.Why, c.verdict)
			}
			if c.why != "" && !strings.Contains(got.Why, c.why) {
				t.Errorf("why %q does not say %q", got.Why, c.why)
			}
		})
	}
}

// A FILE THAT CANNOT BE READ IS restart, never keep, and the command says so
// on stdout rather than failing: the role reads any answer but keep, and no
// answer at all, as the restart.
func TestNodeConfigChangeRestartsWhenAFileCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	present := filepath.Join(dir, "present.yaml")
	mustOK(t, os.WriteFile(present, []byte(changeTestConfig(dir)), 0o600))

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: os.Getenv}
	if err := NodeConfigChange(t.Context(), env, []string{
		"--installed", filepath.Join(dir, "absent.yaml"), "--candidate", present, "--json",
	}); err != nil {
		t.Fatalf("config-change: %v", err)
	}

	var answer configChangeAnswer
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("the answer is not JSON: %v\n%s", err, out.String())
	}
	if answer.Verdict != configChangeRestart || !strings.Contains(answer.Why, "installed") {
		t.Errorf("an unreadable installed file answered %+v, want restart naming it", answer)
	}

	for want, args := range map[string][]string{
		"pass --json":       {"--installed", present, "--candidate", present},
		"are both required": {"--candidate", present, "--json"},
	} {
		if err := NodeConfigChange(t.Context(), env, args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v answered %v, want a refusal saying %q", args, err, want)
		}
	}
}

// runConfigChangeStdin is runConfigChangeRaw with the candidate on standard
// input, as a dry run of the host role asks (#1650).
func runConfigChangeStdin(t *testing.T, installed, candidate string) (configChangeAnswer, string) {
	t.Helper()

	a := filepath.Join(t.TempDir(), "installed.yaml")
	mustOK(t, os.WriteFile(a, []byte(installed), 0o600))

	var out bytes.Buffer
	env := cli.Env{Stdin: strings.NewReader(candidate), Stdout: &out, Stderr: &out, Getenv: os.Getenv}
	if err := NodeConfigChange(t.Context(), env, []string{"--installed", a, "--candidate", "-", "--json"}); err != nil {
		t.Fatalf("config-change: %v\n%s", err, out.String())
	}

	var answer configChangeAnswer
	if err := json.Unmarshal(out.Bytes(), &answer); err != nil {
		t.Fatalf("the answer is not JSON: %v\n%s", err, out.String())
	}

	return answer, out.String()
}

// A CANDIDATE ON STANDARD INPUT IS JUDGED AS A FILE IS, AND THE ANSWER SAYS IT WAS
// READ THERE (#1650): a dry run writes nothing, so it hands the rendering to billet
// on stdin, and a release before this one, which cannot read "-", answers a
// restart without the candidate member, which the role reads as could-not-tell
// rather than a drain predicted. One past the bound, and an empty input, are the
// restart.
//
// Mutations: reading the file "-" rather than stdin turns the keep into restart;
// dropping the member makes every stdin answer the file's.
func TestNodeConfigChangeReadsACandidateOnStandardInput(t *testing.T) {
	dir := t.TempDir()
	base := changeTestConfig(dir)

	for _, c := range []struct {
		name, candidate, verdict, why string
	}{
		{"a tiers-only change", base + "nodes:\n  - name: mac-1\n    provider: tart\n    guest_os: [macos]\n", configChangeKeep, ""},
		{"a node change", strings.Replace(base, "max_vcpu: 8", "max_vcpu: 6", 1), configChangeRestart, "[node]"},
		{"a control plane added", strings.Replace(base, "node:\n", "server:\n  listen: 10.0.0.1:7717\n  state_dir: "+
			filepath.Join(dir, "server")+"\n  max_vcpu: 8\n  max_memory: 32GiB\ngithub:\n  org: acme\n  app_id: 1\n"+
			"  installation_id: 2\n  private_key_path: "+filepath.Join(dir, "app.pem")+"\nnode:\n", 1),
			configChangeRestart, "control plane"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, printed := runConfigChangeStdin(t, base, c.candidate)
			if got.Verdict != c.verdict || got.Candidate != "stdin" {
				t.Fatalf("answered %s, want %q with candidate stdin", printed, c.verdict)
			}
			if c.why != "" && !strings.Contains(got.Why, c.why) {
				t.Errorf("why %q does not say %q", got.Why, c.why)
			}
		})
	}

	// A CANDIDATE THAT COULD NOT BE READ OR LOADED IS NO JUDGEMENT OF IT: the restart
	// says nothing of stdin, as a release that cannot read "-" says nothing, and a dry
	// run reads it as could-not-tell, never as billet's drain.
	for name, candidate := range map[string]string{
		"nothing":                "",
		"past the bound":         base + "# " + strings.Repeat("x", configChangeLimit) + "\n",
		"one that does not load": strings.Replace(base, "max_vcpu: 8", "max_vcpu: eight", 1),
	} {
		got, printed := runConfigChangeStdin(t, base, candidate)
		if got.Verdict != configChangeRestart || got.Candidate != "" || !strings.Contains(got.Why, "candidate") {
			t.Errorf("%s on stdin answered %s, want a restart that names no stdin candidate", name, printed)
		}
	}

	// NOR AN INSTALLED FILE THAT COULD NOT BE READ, as on a first install.
	var out bytes.Buffer
	env := cli.Env{Stdin: strings.NewReader(base), Stdout: &out, Stderr: &out, Getenv: os.Getenv}
	if err := NodeConfigChange(t.Context(), env, []string{
		"--installed", filepath.Join(dir, "absent.yaml"), "--candidate", "-", "--json",
	}); err != nil || strings.Contains(out.String(), "candidate\":") {
		t.Errorf("an absent installed file answered %s (%v), want a restart that names no stdin candidate", out.String(), err)
	}

	// A FILE'S ANSWER IS AS IT ALWAYS WAS, with no member a role compares it without.
	if _, printed := runConfigChangeRaw(t, base, base); strings.Contains(printed, "candidate") {
		t.Errorf("a file's answer names the candidate: %s", printed)
	}
}

// THE FIXTURES THE ROLES' SCENARIO TESTS ANSWER FROM, the bytes the command
// itself printed (BILLET_UPDATE_FIXTURES=1 rewrites them): re-encoding the
// decoded answer would let a change to how it prints pass here and fail on
// every host.
func TestNodeConfigChangeFixtures(t *testing.T) {
	for name, stdout := range configChangeOutputs(t) {
		compareFixture(t, "node-config-change", name, stdout)
	}
}

// configChangeOutputs is what the command prints for a keep and a restart, with the
// candidate in a file and on standard input, and for a candidate it cannot read,
// which is what a release before #1650 answers a dry run's "-".
func configChangeOutputs(t *testing.T) map[string]string {
	t.Helper()

	dir := t.TempDir()
	base := changeTestConfig(dir)
	keep := base + "nodes:\n  - name: mac-1\n    provider: tart\n    guest_os: [macos]\n"
	restart := strings.Replace(base, "max_vcpu: 8", "max_vcpu: 6", 1)

	out := map[string]string{}
	for name, candidate := range map[string]string{"keep": keep, "restart": restart} {
		_, out[name] = runConfigChangeRaw(t, base, candidate)
		_, out[name+"-stdin"] = runConfigChangeStdin(t, base, candidate)
	}

	installed := filepath.Join(dir, "installed.yaml")
	mustOK(t, os.WriteFile(installed, []byte(base), 0o600))

	var unread bytes.Buffer
	env := cli.Env{Stdout: &unread, Stderr: &unread, Getenv: os.Getenv}
	if err := NodeConfigChange(t.Context(), env, []string{
		"--installed", installed, "--candidate", filepath.Join(dir, "-"), "--json",
	}); err != nil {
		t.Fatal(err)
	}

	// THE PATH IS THIS TEST'S, so the fixture names none: an older release names
	// the "-" it could not open, and the role reads either as could-not-tell.
	out["restart-unread"] = strings.ReplaceAll(unread.String(), dir+"/", "")

	return out
}

// THE ROLES KEEP A NODE ONLY ON BILLET'S EXACT KEEP, and that literal is the
// command's own output: both roles compare the answer whole (a pattern let a
// half-formed reason through as keep), so a reworded keep would read as
// restart on every host until they follow it, and this fails first.
//
// A release before #1650 answers keep in its own words, which set backup: aside
// nowhere; the roles keep a node on that exact line too, since a converge asks the
// billet installed, which may be one of those.
func TestTheRolesKeepOnlyOnBilletsExactKeep(t *testing.T) {
	outputs := configChangeOutputs(t)
	keep := strings.TrimSpace(outputs["keep"])

	const earlierKeep = `{"schema":1,"verdict":"keep","why":"only [tiers nodes] changed, which no running node reads"}`

	for _, path := range []string{
		"../../../ansible_collections/billet_dev/billet/roles/host/tasks/node-config-answer.yml",
		"../../../ansible_collections/billet_dev/billet/roles/macos_node/tasks/converge.yml",
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{keep, earlierKeep} {
			item := regexp.MustCompile(`_keep_answers:\n(?:[ ]+- '[^\n]*'\n)*?[ ]+- '` + regexp.QuoteMeta(want) + `'\n`)
			if !item.Match(raw) {
				t.Errorf("%s does not keep the node on billet's exact keep %s", path, want)
			}
		}
	}

	// A DRY RUN'S PREDICTION keeps only on the keep a candidate on stdin is answered.
	stdinKeep := strings.TrimSpace(outputs["keep-stdin"])

	raw, err := os.ReadFile("../../../ansible_collections/billet_dev/billet/roles/host/tasks/node-config-verdict.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "billet_node_config_stdin_keep: '"+stdinKeep+"'") {
		t.Errorf("the dry run's prediction does not compare with billet's exact keep %s", stdinKeep)
	}
}

// NO RUNNING NODE READS backup: (#1650), so a change to it is set aside with tiers
// and nodes. Every selector named Backup in billet's production Go is listed here
// by its file and the function (or var) it is in, each a command that is not the
// running node or a field of another type; a new one fails until someone decides
// whether the node reads it, and a reader the node reached would make
// nodeIgnores wrong.
func TestNoRunningNodeReadsTheBackupBlock(t *testing.T) {
	want := []string{
		// Fields of other types that share the name: the IAM generator's input, the
		// role journal's inputs, a retirement's facts.
		"internal/awspolicy/awspolicy.go: func Build",
		"internal/ops/host/rolejournal.go: func parseRoleJournal",
		"internal/ops/host/serverretiretransition.go: func observeRetireFacts",
		"internal/retirement/table.go: func Decide",
		// This command, which sets it aside.
		"internal/ops/host/nodeconfigchange.go: func readNodeView",
		// `local offsite` and `local backup`'s upload, each a command of its own.
		"internal/ops/host/localoffsite.go: var openArchiveStore",
		// billet check's report of the newest archive's age.
		"internal/ops/host/localoffsite.go: func reportBackupAge",
		// `billet node backup` and `billet node restore`, the backup unit's process.
		"internal/ops/host/nodecreds.go: var openNodeArchiveStore",
		// `billet server retire`'s check of the configuration a retired host keeps.
		"internal/ops/host/serverretirecheck.go: func observeRetireNodeConfig",
		// The configuration's own defaults and validation, when it loads, an idle stop's wake's
		// refusal of a bucket that could be on its host among it (#2256).
		"internal/config/config.go: func applyDefaults",
		"internal/config/backup.go: func validateBackup",
		"internal/config/idlestop.go: func IdleWakeStoreRefusals",
		// The control plane's idle stop, which backs its own deployment up before its host stops
		// (#2256 part D): the controller's, never a node's.
		"internal/app/idlestopbackup.go: func newIdleBackup",
	}

	root := filepath.Join("..", "..", "..")

	var got []string

	for _, top := range []string{"cmd", "internal", "ee"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return filepath.SkipDir
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}

			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}

			// EACH SELECTOR CREDITED TO ITS OWN DECLARATION: a function, or one value
			// spec of a grouped var or const block, never the block's last name.
			record := func(where string, node ast.Node) {
				ast.Inspect(node, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Backup" {
						if entry := filepath.ToSlash(rel) + ": " + where; !slices.Contains(got, entry) {
							got = append(got, entry)
						}
					}

					return true
				})
			}

			for _, decl := range file.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					record("func "+d.Name.Name, d)
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						where := d.Tok.String()
						if v, ok := spec.(*ast.ValueSpec); ok && len(v.Names) > 0 {
							where += " " + v.Names[0].Name
						} else if ts, ok := spec.(*ast.TypeSpec); ok {
							where += " " + ts.Name.Name
						}
						record(where, spec)
					}
				}
			}

			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	slices.Sort(got)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Errorf("the readers of a Backup field are\n%s\nwant\n%s\n(decide whether the running node reads a new "+
			"one: if it does, backup: leaves nodeIgnores)", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// THE ROLE SAYS ITS PREDICTION WHERE IT DECIDES THE RESTART (#1650): services.yml
// imports node-drain-prediction.yml in every dry run, a node that will not run
// included, before the endpoint migration and the ordinary restart, so the
// scenario that drives the prediction file drives what a converge runs. A
// prediction no task imports, or one gated on more, would say nothing.
func TestTheRolesDryRunSaysWhatTheConvergeDoesToTheNode(t *testing.T) {
	raw, err := os.ReadFile("../../../ansible_collections/billet_dev/billet/roles/host/tasks/services.yml")
	if err != nil {
		t.Fatal(err)
	}

	var tasks []map[string]any
	if err := yaml.Unmarshal(raw, &tasks); err != nil {
		t.Fatal(err)
	}

	at := func(file string) (int, map[string]any) {
		for i, task := range tasks {
			if task["ansible.builtin.import_tasks"] == file {
				return i, task
			}
		}

		return -1, nil
	}

	predict, task := at("node-drain-prediction.yml")
	migrate, _ := at("endpoint-migration.yml")
	restart, _ := at("node-restart.yml")

	if predict < 0 || migrate < 0 || restart < 0 || predict > migrate || predict > restart {
		t.Fatalf("services.yml imports the prediction at %d, the endpoint migration at %d and the restart at %d, "+
			"want the prediction first", predict, migrate, restart)
	}

	if task["when"] != "ansible_check_mode" {
		t.Errorf("the prediction's import runs when %v, want in every dry run and nothing else", task["when"])
	}
}

// A DRY RUN THAT DOES NOT REACH THE ORDINARY WORK SAYS IT CANNOT TELL (#1650): a retained
// node's converge drains it for any configuration change, and no route but the ordinary
// one is previewed, so retirement.yml says so in every dry run its route bypasses, never
// nothing.
func TestTheRolesDryRunOnARetirementRouteSaysItCannotTell(t *testing.T) {
	raw, err := os.ReadFile("../../../ansible_collections/billet_dev/billet/roles/host/tasks/retirement.yml")
	if err != nil {
		t.Fatal(err)
	}

	var tasks []map[string]any
	if err := yaml.Unmarshal(raw, &tasks); err != nil {
		t.Fatal(err)
	}

	for _, task := range tasks {
		debug, ok := task["ansible.builtin.debug"].(map[string]any)
		if !ok {
			continue
		}

		msg, ok := debug["msg"].(string)
		if !ok || !strings.HasPrefix(strings.TrimSpace(msg), "Node predicted: could not tell.") {
			continue
		}

		when, ok := task["when"].([]any)
		if !ok || !slices.Equal(when, []any{"ansible_check_mode", "billet_retirement_bypass | bool"}) {
			t.Errorf("retirement.yml says it cannot tell when %v, want in a dry run its route bypasses", task["when"])
		}

		return
	}

	t.Error("retirement.yml says nothing of the node's drain in a dry run its route bypasses")
}
