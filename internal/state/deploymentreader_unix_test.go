//go:build unix

package state

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// validTestID is an identity billet would mint.
const validTestID = "0123456789abcdef0123456789abcdef"

// EVERY READER OF THE IDENTITY REFUSES WHAT IS AT ITS NAME AND IS NOT ONE (#2393): a link to nothing, a FIFO and a
// file past the bound are each refused by the mint, the adoption and the peek, never read as absent, and the
// probe answers could-not-tell; nothing is minted or written over them, and a FIFO is never waited on.
func TestEveryIdentityReaderRefusesWhatIsNotOne(t *testing.T) {
	t.Parallel()

	for what, place := range map[string]func(t *testing.T, path string){
		"a link to nothing": func(t *testing.T, path string) {
			t.Helper()

			if err := os.Symlink(filepath.Join(filepath.Dir(path), "gone"), path); err != nil {
				t.Fatal(err)
			}
		},
		"a FIFO": func(t *testing.T, path string) {
			t.Helper()

			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a file holding no identity": func(t *testing.T, path string) {
			t.Helper()

			if err := os.WriteFile(path, []byte("not-an-identity\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a file past the bound": func(t *testing.T, path string) {
			t.Helper()

			if err := os.WriteFile(path, []byte(validTestID+strings.Repeat(" ", maxDeploymentIDBytes)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, deploymentIDFile)
		place(t, path)

		before, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})

		go func() {
			defer close(done)

			if id, err := DeploymentID(dir); err == nil {
				t.Errorf("%s: DeploymentID = %q; want it refused", what, id)
			}

			if id, err := AdoptDeploymentID(dir, validTestID); err == nil {
				t.Errorf("%s: AdoptDeploymentID = %q; want it refused", what, id)
			}

			if id, found, err := PeekDeploymentID(dir); err == nil || found {
				t.Errorf("%s: PeekDeploymentID = %q, %t, %v; want it refused, never absent", what, id, found, err)
			}

			if got := ProbeDeploymentID(dir); got != IdentityUnknown {
				t.Errorf("%s: ProbeDeploymentID = %v; want IdentityUnknown", what, got)
			}
		}()

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: a reader waited on it", what)
		}

		if after, err := os.Lstat(path); err != nil || after.Mode() != before.Mode() || after.Size() != before.Size() ||
			!after.ModTime().Equal(before.ModTime()) {
			t.Errorf("%s: the name was changed by a refused read: %v, %v", what, after, err)
		}
	}
}

// AN IDENTITY BEHIND A LINK TO A REGULAR FILE IS STILL READ (#2393): only a link to nothing is refused.
func TestAnIdentityBehindALinkIsRead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target := filepath.Join(dir, "real")

	if err := os.WriteFile(target, []byte(validTestID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(dir, deploymentIDFile)); err != nil {
		t.Fatal(err)
	}

	if id, err := DeploymentID(dir); err != nil || id != validTestID {
		t.Errorf("DeploymentID = %q, %v; want %s", id, err, validTestID)
	}

	if id, found, err := PeekDeploymentID(dir); err != nil || !found || id != validTestID {
		t.Errorf("PeekDeploymentID = %q, %t, %v; want %s", id, found, err, validTestID)
	}

	if got := ProbeDeploymentID(dir); got != IdentityPresent {
		t.Errorf("ProbeDeploymentID = %v; want IdentityPresent", got)
	}

	if id, err := AdoptDeploymentID(dir, validTestID); err != nil || id != validTestID {
		t.Errorf("AdoptDeploymentID of the id behind the link = %q, %v; want it adopted", id, err)
	}

	if _, err := AdoptDeploymentID(dir, "fedcba9876543210fedcba9876543210"); err == nil ||
		!strings.Contains(err.Error(), "belongs to deployment "+validTestID) {
		t.Errorf("AdoptDeploymentID of another id = %v; want it refused as another deployment's", err)
	}
}

// AN IDENTITY ABSENT IS ABSENT ONLY ON ITS NAME'S OWN ENOENT: the mint makes one, the peek finds none, and the probe
// says absent.
func TestAnIdentityIsAbsentOnlyWhenItsNameIs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, found, err := PeekDeploymentID(dir); err != nil || found {
		t.Fatalf("PeekDeploymentID of an empty directory = %t, %v; want absent", found, err)
	}

	if got := ProbeDeploymentID(dir); got != IdentityAbsent {
		t.Errorf("ProbeDeploymentID of an empty directory = %v; want IdentityAbsent", got)
	}

	minted, err := DeploymentID(dir)
	if err != nil {
		t.Fatalf("DeploymentID of an empty directory: %v; want one minted", err)
	}

	if id, found, err := PeekDeploymentID(dir); err != nil || !found || id != minted {
		t.Errorf("PeekDeploymentID after the mint = %q, %t, %v; want %s", id, found, err, minted)
	}
}
