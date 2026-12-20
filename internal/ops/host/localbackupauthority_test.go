package host

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/wirecert"
)

// newAuthoritylessBackupFixture is a commissioned deployment with no GitHub whose
// control plane serves its node wire at listen, and which has never minted an
// authority: neither the CA directory nor the marker that one was made (#2379).
func newAuthoritylessBackupFixture(t *testing.T, listen string) backupFixture {
	t.Helper()

	f := newBackupFixture(t, true)

	body := "server:\n  listen: " + listen + "\n  state_dir: " + f.stateDir +
		"\n  max_vcpu: 8\n  max_memory: 32GiB\n  jobs: false\n"
	if err := os.WriteFile(f.configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	for _, path := range []string{wirecert.CADir(f.stateDir), wirecert.AuthorityMarkerPath(f.stateDir)} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}

	return f
}

func caFiles(t *testing.T, stateDir string) []string {
	t.Helper()

	entries, err := os.ReadDir(wirecert.CADir(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		t.Fatalf("read the CA directory: %v", err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

// TestABackupOfALoopbackWireMakesTheAuthorityItCarries. A control plane whose node
// wire serves no TLS never reads an authority, so nothing ever minted one, and every
// backup of it refused (#2379: the nightly backup of every browser deployment). The
// backup now makes it, and the archive carries that authority.
func TestABackupOfALoopbackWireMakesTheAuthorityItCarries(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "127.0.0.1:7717")
	dest := filepath.Join(t.TempDir(), "backup")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest}); err != nil {
		t.Fatalf("billet local backup of a loopback wire with no authority yet: %v", err)
	}

	ca, err := wirecert.LoadOrCreateCA(f.stateDir, f.deployment)
	if err != nil {
		t.Fatalf("the authority the backup made does not load: %v", err)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("the archive it wrote does not open: %v", err)
	}

	if a.Manifest.Authority.Fingerprint != ca.Fingerprint() {
		t.Errorf("the archive carries authority %q, and the one on disk is %q",
			a.Manifest.Authority.Fingerprint, ca.Fingerprint())
	}

	if _, err := os.Stat(wirecert.AuthorityMarkerPath(f.stateDir)); err != nil {
		t.Errorf("the backup made an authority without the marker that it exists: %v", err)
	}
}

// TestABackupOfALoopbackWireNeverReplacesALostAuthority. Where the marker says an
// authority was made and its files are gone, the backup refuses as it always did and
// mints nothing: a replacement would fail every certificate the old one issued.
func TestABackupOfALoopbackWireNeverReplacesALostAuthority(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "127.0.0.1:7717")

	if err := os.WriteFile(wirecert.AuthorityMarkerPath(f.stateDir), []byte(f.deployment+"\n"), 0o600); err != nil {
		t.Fatalf("write the marker: %v", err)
	}

	if _, err := wirecert.LoadOrCreateCA(f.stateDir, f.deployment); !errors.Is(err, wirecert.ErrAuthorityLost) {
		t.Fatalf("the staged marker does not read as a lost authority (err %v), so this test stages nothing", err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest})
	if !errors.Is(err, wirecert.ErrAuthorityLost) {
		t.Fatalf("a backup over a lost authority answered %v; want ErrAuthorityLost", err)
	}

	if names := caFiles(t, f.stateDir); len(names) != 0 {
		t.Errorf("a refused backup left %v in the CA directory", names)
	}
}

// TestABackupOfATLSWireDoesNotMakeAnAuthority. A control plane serving its node wire
// over TLS minted its authority at its first start, so one missing here is not the
// backup's to make: it refuses, naming the authority, and mints nothing.
func TestABackupOfATLSWireDoesNotMakeAnAuthority(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "10.0.0.1:7717")
	dest := filepath.Join(t.TempDir(), "backup")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest})
	if !errors.Is(err, wirecert.ErrAuthorityLost) || !strings.Contains(err.Error(), "holds no certificate authority") {
		t.Fatalf("a backup of a TLS wire with no authority answered %v; want its refusal", err)
	}

	if names := caFiles(t, f.stateDir); len(names) != 0 {
		t.Errorf("the backup of a TLS wire made %v", names)
	}
}
