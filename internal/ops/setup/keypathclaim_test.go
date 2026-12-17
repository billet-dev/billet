package setup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// A RUNNER CREATE NEVER SPENDS ITS KEY ON ANOTHER APP'S KEY PATH (#2015), even where that key's file is missing,
// as a restored host's second App's is, and by another spelling of the same file; and it may still reuse its own
// target's runner key path, which it is replacing.
func TestARunnerCreateRefusesAnotherAppsKeyPath(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "billet.yaml")
	wsKey := filepath.Join(dir, "workspaces.pem")
	commentsKey := filepath.Join(dir, "comments.pem")
	ownKey := filepath.Join(dir, "app-private-key.pem")
	if err := os.WriteFile(cfgPath, []byte("github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n"+
		"  private_key_path: "+ownKey+"\n"+
		"  workspaces_app:\n    app_id: 3\n    installation_id: 4\n    private_key_path: "+wsKey+"\n"+
		"  comments_app:\n    app_id: 5\n    installation_id: 6\n    private_key_path: "+commentsKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(dir, linked); err != nil {
		t.Fatal(err)
	}
	spelled := dir + "/./sub/../comments.pem"
	if spelled == filepath.Clean(spelled) {
		t.Fatal("the other spelling is the same string")
	}

	for name, tc := range map[string]struct{ path, want string }{
		"the workspaces App's":         {wsKey, "github.workspaces_app.private_key_path"},
		"the comments App's":           {commentsKey, "github.comments_app.private_key_path"},
		"another spelling of the same": {spelled, "github.comments_app.private_key_path"},
		"the same through a link":      {filepath.Join(linked, "comments.pem"), "--key-path and github.comments_app.private_key_path are one file"},
	} {
		calls := stubOnboard(t, testKey(t), errors.New("stop here"))
		err := GitHubAppCreate(t.Context(), processEnv(), []string{"--org", "acme", "--config", cfgPath, "--key-path",
			tc.path, "--no-browser"})
		if err == nil || !strings.Contains(err.Error(), tc.want) || *calls != 0 {
			t.Errorf("%s: %v with %d flows; want it refused naming %s before any flow", name, err, *calls, tc.want)
		}
		if _, err := os.Stat(StagingPath(tc.path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a reservation was left behind: %v", name, err)
		}
	}

	// ITS OWN RUNNER KEY PATH, whose App it is replacing, is not refused here.
	calls := stubOnboard(t, testKey(t), errors.New("stop here"))
	err := GitHubAppCreate(t.Context(), processEnv(), []string{"--org", "acme", "--config", cfgPath, "--key-path",
		ownKey, "--no-browser"})
	if err == nil || strings.Contains(err.Error(), "already names") || *calls != 1 {
		t.Errorf("its own runner key path: %v with %d flows; want the flow reached", err, *calls)
	}
}

// A PORT NO LISTENER CAN TAKE IS REFUSED BEFORE ANY KEY IS RESERVED (#2015), for every App's create alike, so no
// reservation is left to refuse the next run.
func TestAPortOutOfRangeReservesNothing(t *testing.T) {
	for _, mode := range [][]string{{"--org", "acme"}, {"--workspaces"}, {"--comments"}} {
		for _, port := range []string{"65536", "-1"} {
			dir := t.TempDir()
			cfgPath := workspacesFixture(t, "")
			key := filepath.Join(dir, "k.pem")
			calls := stubOnboard(t, testKey(t), errors.New("stop here"))
			args := append(append([]string{}, mode...), "--config", cfgPath, "--key-path", key, "--port", port,
				"--no-browser")
			err := GitHubAppCreate(t.Context(), processEnv(), args)
			if err == nil || !strings.Contains(err.Error(), "is no TCP port") || *calls != 0 {
				t.Errorf("%v --port %s: %v with %d flows; want it refused first", mode, port, err, *calls)
			}
			if _, err := os.Stat(StagingPath(key)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%v --port %s: a reservation was left behind: %v", mode, port, err)
			}
		}
	}
}

// A RUNNER CREATE'S KEY PATH IS COMPARED ABSOLUTELY TOO: a comments App's key written relative, and the same file
// given absolute, are one key.
func TestARunnerCreateRefusesAnotherAppsKeyByItsAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(cfgPath, []byte("github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n"+
		"  private_key_path: "+filepath.Join(dir, "app.pem")+"\n"+
		"  comments_app:\n    app_id: 5\n    installation_id: 6\n    private_key_path: comments-rel.pem\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs("comments-rel.pem")
	if err != nil {
		t.Fatal(err)
	}
	calls := stubOnboard(t, testKey(t), errors.New("stop here"))
	err = GitHubAppCreate(t.Context(), processEnv(), []string{"--org", "acme", "--config", cfgPath, "--key-path", abs,
		"--no-browser"})
	if err == nil || !strings.Contains(err.Error(), "github.comments_app.private_key_path") || *calls != 0 {
		t.Errorf("the comments key by its absolute path: %v with %d flows; want it refused first", err, *calls)
	}
}

// A KEY PASTED AS --key-path IS NEVER PRINTED, whichever App is created: refused before any create dispatches.
func TestAPastedKeyPathIsRefusedUnprintedForEveryApp(t *testing.T) {
	for _, mode := range [][]string{{"--org", "acme"}, {"--workspaces"}, {"--comments"}} {
		var out bytes.Buffer
		env := cli.Env{Stdout: &out, Stderr: &out, Stdin: strings.NewReader(""), Getenv: os.Getenv}
		calls := stubOnboard(t, testKey(t), errors.New("stop here"))
		args := append(slices.Clone(mode), "--config", workspacesFixture(t, ""), "--key-path",
			"-----BEGIN PRIVATE KEY-----\nKEYSENTINEL\n", "--no-browser")
		err := GitHubAppCreate(t.Context(), env, args)
		if err == nil || !strings.Contains(err.Error(), "--key-path is not a path") ||
			strings.Contains(err.Error()+out.String(), "KEYSENTINEL") || *calls != 0 {
			t.Errorf("%v: %v (printed %q) with %d flows; want it refused unprinted", mode, err, out.String(), *calls)
		}
	}
}

// A KEY PASTED AS ANY APP'S KEY PATH IN THE CONFIG, THE RUNNER'S OWN TOO, is refused by its field before the
// ownership probe copies the config's bytes, even where --key-path names another file for the new key.
func TestAPastedKeyInTheConfigIsRefusedBeforeItIsCopied(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(cfgPath, []byte("github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n"+
		"  private_key_path: \"-----BEGIN PRIVATE KEY----- KEYSENTINEL\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	probed := 0
	prev := ownershipPreservable
	t.Cleanup(func() { ownershipPreservable = prev })
	ownershipPreservable = func(string, []byte) error { probed++; return nil }
	calls := stubOnboard(t, testKey(t), errors.New("stop here"))
	err := GitHubAppCreate(t.Context(), processEnv(), []string{"--org", "acme", "--config", cfgPath, "--key-path",
		filepath.Join(dir, "new.pem"), "--no-browser"})
	if probed != 0 {
		t.Errorf("the ownership probe copied a config holding a pasted key %d times", probed)
	}
	// "--config" BEGINS ONLY THE REFUSAL MADE AS THE CONFIG IS READ, before the probe; the runner create's
	// own peek, later, would refuse the same field without it.
	if err == nil || !strings.HasPrefix(err.Error(), "--config ") ||
		!strings.Contains(err.Error(), "github.private_key_path is not a path") ||
		strings.Contains(err.Error(), "KEYSENTINEL") || *calls != 0 {
		t.Errorf("a pasted runner key under a new --key-path: %v with %d flows; want it refused first", err, *calls)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".billet-config-probe") {
			t.Errorf("the probe copied the config to %s", e.Name())
		}
	}
}

// ANOTHER APP'S KEY DECLARED THROUGH A LINK AND `..` is the file the kernel reaches, not the cleaned spelling:
// a runner create naming that file, still missing, is refused before any flow.
func TestARunnerCreateResolvesADeclaredKeyPathAsTheKernelDoes(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if err := os.MkdirAll(filepath.Join(keys, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "cfg", "link")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(keys, "sub"), link); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(cfgPath, []byte("github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n"+
		"  private_key_path: "+filepath.Join(dir, "app.pem")+"\n"+
		"  comments_app:\n    app_id: 5\n    installation_id: 6\n    private_key_path: "+link+"/../comments.pem\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	calls := stubOnboard(t, testKey(t), errors.New("stop here"))
	err := GitHubAppCreate(t.Context(), processEnv(), []string{"--org", "acme", "--config", cfgPath, "--key-path",
		filepath.Join(keys, "comments.pem"), "--no-browser"})
	if err == nil || !strings.Contains(err.Error(), "--key-path and github.comments_app.private_key_path are one file") ||
		*calls != 0 {
		t.Errorf("the comments key through link/..: %v with %d flows; want it refused first", err, *calls)
	}
}

// WHAT THIS HOST CANNOT TELL BETWEEN TWO OTHER APPS DECIDES NOTHING ABOUT THE CREATE'S OWN DESTINATION, but
// what it cannot tell about the destination refuses it.
func TestARunnerCreateWeighsOnlyItsOwnPairs(t *testing.T) {
	dir := t.TempDir()
	declared := []config.KeyPath{{Where: "github.workspaces_app.private_key_path", Path: filepath.Join(dir, "Case.pem")},
		{Where: "github.comments_app.private_key_path", Path: filepath.Join(dir, "case.pem")}}
	if err := keyPathDistinctOnHost(filepath.Join(dir, "runner.pem"), declared); err != nil {
		t.Errorf("a distinct destination beside two Apps this host cannot tell apart: %v", err)
	}
	if err := keyPathDistinctOnHost(filepath.Join(dir, "CASE.pem"), declared); err == nil ||
		!strings.Contains(err.Error(), "could not tell") {
		t.Errorf("a destination differing from both only in case: %v; want could-not-tell", err)
	}
}

// A WORKSPACES OR COMMENTS CREATE NEVER SPENDS ITS KEY ON ANOTHER APP'S MISSING KEY FILE through a link.
func TestASecondAppCreateComparesItsKeyPathOnTheHost(t *testing.T) {
	cfgPath := workspacesFixture(t, "")
	current := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(filepath.Dir(cfgPath), current); err != nil {
		t.Fatal(err)
	}
	calls := stubOnboard(t, testKey(t), errors.New("stop here"))
	err := GitHubAppCreate(t.Context(), processEnv(), []string{"--comments", "--config", cfgPath, "--key-path",
		filepath.Join(current, "beta.pem"), "--no-browser"})
	// REFUSED FIRST either way: by the host's file check, or by the render once the path is resolved to
	// the other target's own spelling.
	if err == nil || (!strings.Contains(err.Error(), "--key-path and targets[0].private_key_path are one file") &&
		!strings.Contains(err.Error(), "cannot take the comments App")) || *calls != 0 {
		t.Errorf("a comments create at another target's missing key through a link: %v with %d flows; want it "+
			"refused first", err, *calls)
	}
}

// ANOTHER RUNNER KEY IS REFUSED BY SPELLING ONLY AS CONFIG REFUSES IT: a relative destination whose absolute
// spelling matches another runner's `link/..` path, which the kernel reads as another directory, is two files.
func TestARunnerCreateLeavesAnAbsoluteSpellingToTheHost(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "cfg")
	vaultSub := filepath.Join(dir, "vault", "sub")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(vaultSub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(vaultSub, filepath.Join(cfgDir, "link")); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(cfgPath, []byte("github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n"+
		"  private_key_path: "+filepath.Join(dir, "own.pem")+"\n"+
		"targets:\n  - name: other\n    org: other\n    app_id: 5\n    installation_id: 6\n"+
		"    private_key_path: "+cfgDir+"/link/../app.pem\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cfgDir)
	calls := stubOnboard(t, testKey(t), errors.New("stop here"))
	err := GitHubAppCreate(t.Context(), processEnv(), []string{"--org", "acme", "--config", cfgPath, "--key-path",
		"app.pem", "--no-browser"})
	if err == nil || strings.Contains(err.Error(), "already names") || strings.Contains(err.Error(), "one file") ||
		*calls != 1 {
		t.Errorf("a distinct relative destination: %v with %d flows; want the flow reached", err, *calls)
	}
}
