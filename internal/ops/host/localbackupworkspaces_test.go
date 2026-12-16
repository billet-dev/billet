package host

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/deployarchive"
)

// secondAppKeyPEM is a fresh App private key.
func secondAppKeyPEM(t *testing.T) []byte {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate an App key: %v", err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

// withSecondApps gives f's default target a workspaces App and a comments App, each with its key at a
// path beside the runner App's, written with the bytes given, or not at all for nil.
func withSecondApps(t *testing.T, f backupFixture, workspaces, comments []byte) (string, string) {
	t.Helper()

	dir := filepath.Dir(f.keyPath)
	wsKey := filepath.Join(dir, "app-private-key-workspaces.pem")
	cKey := filepath.Join(dir, "comments-app-private-key.pem")

	for path, body := range map[string][]byte{wsKey: workspaces, cKey: comments} {
		if body == nil {
			continue
		}

		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}

	edited := strings.Replace(string(body), "tiers:\n", "  workspaces_app:\n    app_id: 777\n"+
		"    installation_id: 888\n    private_key_path: "+wsKey+"\n  comments_app:\n    app_id: 999\n"+
		"    installation_id: 1000\n    private_key_path: "+cKey+"\ntiers:\n", 1)
	if err := os.WriteFile(f.configPath, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	return wsKey, cKey
}

// A BACKUP CARRIES EVERY SECOND APP'S KEY IT HOLDS IN A FILE (#991), AND A RESTORE LANDS EACH AT THE
// PATH ITS CONFIG NAMES: the workspaces App's and the comments App's, byte for byte, in a schema 6
// archive that lists both.
func TestALocalBackupCarriesTheSecondAppsKeysAndARestoreLandsThem(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	wsBytes, cBytes := secondAppKeyPEM(t), secondAppKeyPEM(t)
	withSecondApps(t, src, wsBytes, cBytes)

	dest := filepath.Join(t.TempDir(), "backup")

	var runErr error

	out := capture(t, func() {
		runErr = cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
			"--no-upload"})
	})
	if runErr != nil {
		t.Fatalf("billet local backup: %v\n%s", runErr, out)
	}

	if strings.Contains(out, "App key is NOT in this backup") {
		t.Errorf("the backup says a key it carries is not in it:\n%s", out)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("open the archive: %v", err)
	}

	if a.Manifest.Schema != 6 || len(a.Manifest.SecondAppKeys) != 2 {
		t.Fatalf("the archive is schema %d listing %+v; want schema 6 listing both", a.Manifest.Schema,
			a.Manifest.SecondAppKeys)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)
	wsAt, cAt := withSecondApps(t, tgt, nil, nil)

	if err := cmdLocalRestore(t.Context(), processEnv(), []string{
		"--config", tgt.configPath, "--from", dest, "--old-controller-fenced",
	}); err != nil {
		t.Fatalf("billet local restore: %v", err)
	}

	for path, want := range map[string][]byte{wsAt: wsBytes, cAt: cBytes} {
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s after the restore: %v, the backup's bytes %v", path, err, bytes.Equal(got, want))
		}
	}
}

// A SECOND APP'S KEY THAT IS NOT THERE IS SAID, AND THE BACKUP GOES ON: nothing reads it until a
// workspace is created or a pull request commented on, so the nightly backup does not stop for it.
func TestALocalBackupSaysWhichSecondAppKeyIsNotThere(t *testing.T) {
	f := newBackupFixture(t, true)
	wsKey, _ := withSecondApps(t, f, nil, secondAppKeyPEM(t))

	dest := filepath.Join(t.TempDir(), "backup")

	var runErr error

	out := capture(t, func() {
		runErr = cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
			"--no-upload"})
	})
	if runErr != nil {
		t.Fatalf("billet local backup: %v\n%s", runErr, out)
	}

	if !strings.Contains(out, "target default's workspaces App key is NOT in this backup: there is no key at "+
		wsKey) {
		t.Errorf("the backup does not say the workspaces key is not in it:\n%s", out)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("open the archive: %v", err)
	}

	if len(a.Manifest.SecondAppKeys) != 1 || a.Manifest.SecondAppKeys[0].Kind != deployarchive.SecondAppComments {
		t.Errorf("the archive lists %+v; want the comments App's key alone", a.Manifest.SecondAppKeys)
	}
}

// A SECOND APP'S KEY THAT IS THERE AND CANNOT BE READ REFUSES THE BACKUP before anything is written, as
// the runner App's key does: an archive without it would restore a host missing a key it had.
func TestALocalBackupRefusesASecondAppKeyItCannotRead(t *testing.T) {
	f := newBackupFixture(t, true)
	withSecondApps(t, f, []byte("WORKSPACES-KEY-BYTES"), secondAppKeyPEM(t))

	dest := filepath.Join(t.TempDir(), "backup")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload"})
	if err == nil || !strings.Contains(err.Error(), "target default's workspaces App key") ||
		!strings.Contains(err.Error(), "cannot be read") {
		t.Fatalf("a backup with a workspaces key that is not a key: %v; want it refused naming the key", err)
	}

	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Errorf("a refused backup wrote %s: %v", dest, err)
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
