package ws

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api/apiwire"
)

// `billet ws new` ASKS ITS TASK OF THE EDGE (#519), from --prompt or --prompt-file, in the mode
// named, and refuses what the API would before asking: a mode without a task, a task beside
// --resume, an empty task, and both forms at once.
func TestANewWorkspacesTaskReachesTheEdge(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)
	if err := saveCredentials(configDir(t, env), &credentials{Server: e.srv.URL, LoginID: "one",
		AccessToken: "bat_first", AccessExpiresAt: time.Now().Add(time.Hour), RefreshToken: "brt_first"}); err != nil {
		t.Fatal(err)
	}

	creates := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()

		return e.creates
	}

	e.mu.Lock()
	e.createAnswer = &apiwire.WorkspaceResponse{ID: strings.Repeat("3", 32), Name: "feature", Repository: "acme/api"}
	e.mu.Unlock()

	if err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature", "--prompt",
		"Fix the flaky test.", "--permission-mode", "acceptEdits"}); err != nil {
		t.Fatalf("a new workspace with a task: %v", err)
	}
	e.mu.Lock()
	if e.created.Prompt != "Fix the flaky test." || e.created.PermissionMode != "acceptEdits" {
		t.Errorf("the edge was asked %+v, want the task in acceptEdits", e.created)
	}
	e.mu.Unlock()

	file := filepath.Join(t.TempDir(), "task.md")
	if err := os.WriteFile(file, []byte("From a file.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature", "--prompt-file",
		file}); err != nil {
		t.Fatalf("a new workspace with a task from a file: %v", err)
	}
	e.mu.Lock()
	if e.created.Prompt != "From a file.\n" || e.created.PermissionMode != "" {
		t.Errorf("the edge was asked %+v, want the file's task in the API's default mode", e.created)
	}
	e.mu.Unlock()

	before := creates()

	for name, args := range map[string][]string{
		"a mode without a task":  {"--permission-mode", "auto"},
		"a task beside a resume": {"--prompt", "Fix it.", "--resume", "11111111-2222-4333-8444-555555555555"},
		"a task file not there":  {"--prompt-file", filepath.Join(t.TempDir(), "missing")},
		"both forms":             {"--prompt", "Fix it.", "--prompt-file", file},
	} {
		err := Run(t.Context(), env, append([]string{"new", "--repository", "acme/api", "--name", "feature"}, args...))
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	// A TASK FLAG GIVEN EMPTY, as an unset variable gives it, is refused, never a workspace
	// whose agent is asked nothing.
	for _, flag := range []string{"--prompt", "--prompt-file"} {
		err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature", flag, ""})
		if err == nil || !strings.Contains(err.Error(), "given empty") {
			t.Errorf("%s given empty: %v", flag, err)
		}
	}

	if got := creates(); got != before {
		t.Errorf("a refused new asked the edge %d more times", got-before)
	}

	empty := filepath.Join(t.TempDir(), "empty.md")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), env, []string{"new", "--repository", "acme/api", "--name", "feature", "--prompt-file",
		empty}); err == nil || !strings.Contains(err.Error(), "empty task") {
		t.Errorf("an empty task file: %v", err)
	}
}
