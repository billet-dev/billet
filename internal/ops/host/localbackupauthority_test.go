package host

import (
	"errors"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/hostauthority"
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

	// READ BEFORE ANYTHING LOADS IT: a load backfills a missing marker, so the marker is
	// asked first, and the fingerprint read from the certificate rather than a loader.
	if _, err := os.Stat(wirecert.AuthorityMarkerPath(f.stateDir)); err != nil {
		t.Errorf("the backup made an authority without the marker that it exists: %v", err)
	}

	if names := caFiles(t, f.stateDir); !slices.Contains(names, "ca.crt") || !slices.Contains(names, "ca.key") {
		t.Fatalf("the backup left %v in the CA directory; want ca.crt and ca.key", names)
	}

	certPEM, err := os.ReadFile(filepath.Join(wirecert.CADir(f.stateDir), "ca.crt"))
	if err != nil {
		t.Fatalf("read the authority's certificate: %v", err)
	}

	onDisk, err := wirecert.FingerprintOfCAPEM(certPEM)
	if err != nil {
		t.Fatalf("the authority's certificate does not read: %v", err)
	}

	a, err := deployarchive.Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("the archive it wrote does not open: %v", err)
	}

	if a.Manifest.Authority.Fingerprint != onDisk {
		t.Errorf("the archive carries authority %q, and the one on disk is %q", a.Manifest.Authority.Fingerprint, onDisk)
	}
}

// TestTheBackupMakesNoAuthorityForAnIdentityThatChanged. The identity the backup peeked
// before its exclusion is read again under it, and an authority is made only for the
// deployment the directory holds then: one for another would sit beside an identity it
// does not belong to.
func TestTheBackupMakesNoAuthorityForAnIdentityThatChanged(t *testing.T) {
	stubLifecycleLock(t)

	f := newAuthoritylessBackupFixture(t, "127.0.0.1:7717")

	acc, err := hostauthority.Open(t.Context(), f.stateDir, hostauthority.Intent{Wait: hostauthority.Wait})
	if err != nil {
		t.Fatalf("take the exclusion: %v", err)
	}

	t.Cleanup(func() {
		if err := acc.Release(); err != nil {
			t.Errorf("release the exclusion: %v", err)
		}
	})

	other := strings.Repeat("0", len(f.deployment))
	if other == f.deployment {
		t.Fatalf("the fixture's deployment %q is the stand-in for another", f.deployment)
	}

	err = mintLoopbackAuthority(acc, f.stateDir, other)
	if err == nil || !strings.Contains(err.Error(), "the one this backup began with") {
		t.Fatalf("making an authority for %s beside %s answered %v; want the refusal", other, f.deployment, err)
	}

	if names := caFiles(t, f.stateDir); len(names) != 0 {
		t.Errorf("the refused mint left %v in the CA directory", names)
	}

	if err := mintLoopbackAuthority(acc, f.stateDir, f.deployment); err != nil {
		t.Fatalf("making the authority for the deployment the directory holds: %v", err)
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

// firstCalls is the position of the first call to each name in fn's body.
func firstCalls(fn *ast.FuncDecl) map[string]token.Pos {
	first := map[string]token.Pos{}

	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if name := calleeName(call); name != "" {
				if _, seen := first[name]; !seen {
					first[name] = call.Pos()
				}
			}
		}

		return true
	})

	return first
}

// TestTheBackupMintsAfterItsLedgerAndHandsTheAuthorityBack holds the order the tests
// above cannot reach without root or a ledger that refuses (#2379): the backup makes the
// authority only once its ledger's source is resolved and before its archive is written,
// and the mint reads the identity again, makes the authority, then hands it back.
func TestTheBackupMintsAfterItsLedgerAndHandsTheAuthorityBack(t *testing.T) {
	for _, tc := range []struct {
		fn    string
		order []string
	}{
		{"runLocalBackup", []string{"ledgerSource", "mintLoopbackAuthority", "Write"}},
		{"mintLoopbackAuthority", []string{"PeekDeploymentID", "LoadOrCreateCA", "HandBack"}},
	} {
		first := firstCalls(findFunc(t, tc.fn))

		for i, name := range tc.order {
			if _, ok := first[name]; !ok {
				t.Fatalf("%s calls no %s", tc.fn, name)
			}

			if i > 0 && first[tc.order[i-1]] >= first[name] {
				t.Errorf("%s calls %s before %s; want %v in that order", tc.fn, name, tc.order[i-1], tc.order)
			}
		}
	}
}
