package host

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/deployarchive"
)

// A BACKUP SAYS IT DOES NOT CARRY A WORKSPACES APP'S KEY (#991), and does not: a
// restore leaves it missing, which refuses workspaces alone, and the operator hears
// that now rather than after a restore.
func TestALocalBackupSaysItCarriesNoWorkspacesKey(t *testing.T) {
	f := newBackupFixture(t, true)

	wsKey := filepath.Join(filepath.Dir(f.keyPath), "app-private-key-workspaces.pem")
	if err := os.WriteFile(wsKey, []byte("WORKSPACES-KEY-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}

	edited := strings.Replace(string(body), "tiers:\n", "  workspaces_app:\n    app_id: 777\n"+
		"    installation_id: 888\n    private_key_path: "+wsKey+"\ntiers:\n", 1)
	if err := os.WriteFile(f.configPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	var runErr error

	out := capture(t, func() {
		runErr = cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
			"--no-upload"})
	})
	if runErr != nil {
		t.Fatalf("billet local backup: %v\n%s", runErr, out)
	}

	if !strings.Contains(out, "target default's workspaces App key ("+wsKey+") is NOT in this backup") {
		t.Errorf("the backup does not say the workspaces key is not in it:\n%s", out)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("open the archive: %v", err)
	}

	for _, file := range a.Manifest.Files {
		got, ok := a.Entry(file.Path)
		if ok && bytes.Contains(got, []byte("WORKSPACES-KEY-BYTES")) {
			t.Errorf("the archive carries the workspaces key in %s", file.Path)
		}
	}
}

// A BACKUP SAYS IT DOES NOT CARRY A COMMENTS APP'S KEY EITHER (#519), and does not.
func TestALocalBackupSaysItCarriesNoCommentsKey(t *testing.T) {
	f := newBackupFixture(t, true)

	cKey := filepath.Join(filepath.Dir(f.keyPath), "comments-app-private-key.pem")
	if err := os.WriteFile(cKey, []byte("COMMENTS-KEY-BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}

	edited := strings.Replace(string(body), "tiers:\n", "  comments_app:\n    app_id: 999\n"+
		"    installation_id: 1000\n    private_key_path: "+cKey+"\ntiers:\n", 1)
	if err := os.WriteFile(f.configPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	var runErr error

	out := capture(t, func() {
		runErr = cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
			"--no-upload"})
	})
	if runErr != nil {
		t.Fatalf("billet local backup: %v\n%s", runErr, out)
	}

	if !strings.Contains(out, "target default's comments App key ("+cKey+") is NOT in this backup") {
		t.Errorf("the backup does not say the comments key is not in it:\n%s", out)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("open the archive: %v", err)
	}

	for _, file := range a.Manifest.Files {
		got, ok := a.Entry(file.Path)
		if ok && bytes.Contains(got, []byte("COMMENTS-KEY-BYTES")) {
			t.Errorf("the archive carries the comments key in %s", file.Path)
		}
	}
}

// A BACKUP IS REFUSED WHERE TWO APPS' KEYS ARE ONE FILE THROUGH A LINK (#2015): it would archive the comments App's
// key as the runner's while saying it carried none.
func TestALocalBackupRefusesTwoAppsSharingAKeyFile(t *testing.T) {
	f := newBackupFixture(t, true)

	linked := filepath.Join(filepath.Dir(f.keyPath), "comments-app-private-key.pem")
	if err := os.Symlink(f.keyPath, linked); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(body), "tiers:\n", "  comments_app:\n    app_id: 999\n"+
		"    installation_id: 1000\n    private_key_path: "+linked+"\ntiers:\n", 1)
	if err := os.WriteFile(f.configPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "backup")
	err = cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest, "--no-upload"})
	if err == nil || !strings.Contains(err.Error(), "are one file") {
		t.Errorf("a backup of two Apps sharing a key file: %v; want it refused", err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("a refused backup wrote %s: %v", dest, err)
	}
}
