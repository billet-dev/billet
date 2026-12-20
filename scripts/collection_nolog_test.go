package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// serverEnvironment is a read of the server's environment, whose values are credentials
// (a PostgreSQL ledger's DSN, #2359), and never one of the variables that share its prefix.
var serverEnvironment = regexp.MustCompile(`\bbillet_server_environment([^_A-Za-z0-9]|$)`)

// serverEnvironmentCounted is a read that exposes only how many names it holds, which
// is not a credential: what a condition or a flag reads.
var serverEnvironmentCounted = regexp.MustCompile(
	`billet_server_environment\s*(\|\s*default\(\{\}\)\s*)?\)?\s*\|\s*length`)

// taskKeysNotLogged are a task's keys whose values Ansible evaluates without printing them:
// a condition, a register's name. Everything else (a module's arguments, vars, a loop, and
// the task's name, which is templated and printed even under no_log) can reach the log.
var taskKeysNotLogged = map[string]bool{
	"when": true, "changed_when": true, "failed_when": true, "until": true,
	"register": true, "tags": true, "become": true, "become_user": true, "delegate_to": true,
	"check_mode": true, "no_log": true, "retries": true, "delay": true, "run_once": true,
	"ignore_errors": true, "any_errors_fatal": true,
}

// TestNoTaskLogsTheServersEnvironment holds every task of the collection that reads the
// server's environment (its values, not only how many there are), or renders a template
// that does, to no_log, its own or a block's around it: the environment carries the
// ledger's DSN, which a converge's output must never print (#2359).
func TestNoTaskLogsTheServersEnvironment(t *testing.T) {
	root := filepath.Join("..", "ansible_collections", "billet_dev", "billet")
	files, err := filepath.Glob(filepath.Join(root, "roles", "*", "tasks", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	handlers, err := filepath.Glob(filepath.Join(root, "roles", "*", "handlers", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, handlers...)
	playbooks, err := filepath.Glob(filepath.Join(root, "playbooks", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, playbooks...)
	if len(files) < 50 {
		t.Fatalf("found %d task files under %s: the walk is not reading the collection", len(files), root)
	}

	readers := 0
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var doc yaml.Node
		if err := yaml.Unmarshal(body, &doc); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		templates := filepath.Join(filepath.Dir(filepath.Dir(file)), "templates")
		walkTasks(t, file, templates, &doc, false, &readers)
	}
	// THE WALK REACHED THE READERS IT IS ABOUT: the server.env template's install and the
	// environment's one resolution, at least.
	if readers < 2 {
		t.Fatalf("found %d tasks reading the server's environment: the walk is not finding them", readers)
	}
}

// walkTasks visits every task under n: a play's task lists, a block's three lists, and a
// document's top-level list, carrying whether an enclosing block or play is no_log.
func walkTasks(t *testing.T, file, templates string, n *yaml.Node, hidden bool, readers *int) {
	t.Helper()
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			walkTasks(t, file, templates, c, hidden, readers)
		}
	case yaml.MappingNode:
		// A TASK'S OWN no_log WINS: false un-hides it inside a no_log block.
		if v := value(n, "no_log"); v != nil {
			hidden = truthy(v)
		}
		nested := false
		for _, list := range []string{"block", "rescue", "always", "tasks", "pre_tasks", "post_tasks", "handlers"} {
			if v := value(n, list); v != nil {
				nested = true
				walkTasks(t, file, templates, v, hidden, readers)
			}
		}
		if nested {
			return
		}
		if !readsServerEnvironment(t, n, templates) {
			return
		}
		*readers++
		if !hidden {
			t.Errorf("%s:%d: task %q reads the server's environment and is not no_log: its values, a DSN among them, can reach the converge's output",
				file, n.Line, scalar(value(n, "name")))
		}
	}
}

// readsServerEnvironment says whether a task's logged keys read the environment's
// values, or it renders a template of its role's that does.
func readsServerEnvironment(t *testing.T, task *yaml.Node, templates string) bool {
	t.Helper()
	for i := 0; i+1 < len(task.Content); i += 2 {
		key, v := task.Content[i].Value, task.Content[i+1]
		if taskKeysNotLogged[key] {
			continue
		}
		if readsInExpressions(v, key == "that") {
			return true
		}
		if key == "ansible.builtin.template" || key == "template" {
			src := scalar(value(v, "src"))
			if src == "" || strings.Contains(src, "{{") {
				continue
			}
			body, err := os.ReadFile(filepath.Join(templates, src))
			if err != nil {
				t.Fatalf("template %s: %v", src, err)
			}
			if expressionsRead(string(body)) {
				return true
			}
		}
	}
	return false
}

// jinja is a Jinja expression or statement in a string: what Ansible evaluates, as against
// prose a message carries around it.
var jinja = regexp.MustCompile(`(?s)\{\{.*?\}\}|\{%.*?%\}`)

// expressionsRead says whether a string's Jinja reads the environment's values.
func expressionsRead(text string) bool {
	for _, expr := range jinja.FindAllString(text, -1) {
		if serverEnvironment.MatchString(serverEnvironmentCounted.ReplaceAllString(expr, "")) {
			return true
		}
	}
	return false
}

// readsInExpressions walks a task argument's scalars: an assert's `that` items are bare
// expressions, read whole; every other string is read only where it holds Jinja, so a
// message naming the variable in prose reads nothing.
func readsInExpressions(n *yaml.Node, bare bool) bool {
	switch n.Kind {
	case yaml.ScalarNode:
		if bare {
			return serverEnvironment.MatchString(serverEnvironmentCounted.ReplaceAllString(n.Value, ""))
		}
		return expressionsRead(n.Value)
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if readsInExpressions(n.Content[i+1], n.Content[i].Value == "that") {
				return true
			}
		}
	default:
		for _, c := range n.Content {
			if readsInExpressions(c, bare) {
				return true
			}
		}
	}
	return false
}

func value(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalar(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

func truthy(n *yaml.Node) bool {
	switch strings.ToLower(scalar(n)) {
	case "true", "yes", "on":
		return true
	}
	return false
}
