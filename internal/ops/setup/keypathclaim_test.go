package setup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		"a key pasted as the path":     {"-----BEGIN PRIVATE KEY----- " + "KEYSENTINEL", "--key-path is not a path"},
	} {
		calls := stubOnboard(t, testKey(t), errors.New("stop here"))
		err := GitHubAppCreate(t.Context(), processEnv(), []string{"--org", "acme", "--config", cfgPath, "--key-path",
			tc.path, "--no-browser"})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "KEYSENTINEL") ||
			*calls != 0 {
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
