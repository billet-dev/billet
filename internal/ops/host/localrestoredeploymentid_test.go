package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/wirecert"
)

// nameDeployment writes server.deployment_id into f's configuration (#2367).
func nameDeployment(t *testing.T, f backupFixture, id string) {
	t.Helper()

	body, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("read the config: %v", err)
	}

	at := "  state_dir: " + f.stateDir + "\n"
	if !strings.Contains(string(body), at) {
		t.Fatalf("the fixture's config has no %q to name a deployment beside", at)
	}

	named := strings.Replace(string(body), at, at+"  deployment_id: "+id+"\n", 1)
	if err := os.WriteFile(f.configPath, []byte(named), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}
}

// anotherDeployment is a valid identity that is not id.
func anotherDeployment(t *testing.T, id string) string {
	t.Helper()

	other := strings.Repeat("e", len(id))
	if other == id {
		t.Fatalf("the deployment %s is the stand-in for another", id)
	}

	return other
}

// requireRefusalNames holds err to a refusal naming each of want.
func requireRefusalNames(t *testing.T, what string, err error, want ...string) {
	t.Helper()

	if err == nil {
		t.Fatalf("%s succeeded; want its refusal", what)
	}

	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%s's refusal does not name %s: %v", what, w, err)
		}
	}
}

// TestARestoreRefusesABackupOfAnotherDeploymentThanTheConfigNames: a host whose
// configuration names its deployment (server.deployment_id, #2367) takes no backup of
// another, through restore's own planner, the dry run and the restore alike, and installs
// nothing: no identity, ledger, authority or App key, and no fence.
func TestARestoreRefusesABackupOfAnotherDeploymentThanTheConfigNames(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	archive := backupInto(t, src)
	other := anotherDeployment(t, src.deployment)

	for _, dry := range []bool{true, false} {
		tgt := newBackupFixture(t, false)
		clearAppKey(t, tgt)
		nameDeployment(t, tgt, other)

		args := []string{"--config", tgt.configPath, "--from", archive, "--old-controller-fenced"}
		if dry {
			args = append(args, "--dry-run")
		}

		err := cmdLocalRestore(t.Context(), processEnv(), args)
		requireRefusalNames(t, "a restore (dry run "+map[bool]string{true: "yes", false: "no"}[dry]+")", err,
			src.deployment, other, "server.deployment_id")

		if probe := state.ProbeDeploymentID(tgt.stateDir); probe != state.IdentityAbsent {
			t.Fatalf("a refused restore (dry run %v) left the identity %v; want it absent", dry, probe)
		}

		for _, path := range []string{
			filepath.Join(tgt.stateDir, "billet.db"), wirecert.CADir(tgt.stateDir),
			wirecert.AuthorityMarkerPath(tgt.stateDir), tgt.keyPath, state.MaintenanceFencePath(tgt.stateDir),
		} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Errorf("a refused restore (dry run %v) left %s (%v)", dry, path, err)
			}
		}
	}
}

// TestARestoreTakesTheBackupOfTheDeploymentTheConfigNames: the same host, its
// configuration naming the backup's own deployment, is restored as any other.
func TestARestoreTakesTheBackupOfTheDeploymentTheConfigNames(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	archive := backupInto(t, src)

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)
	nameDeployment(t, tgt, src.deployment)

	if err := cmdLocalRestore(t.Context(), processEnv(), []string{
		"--config", tgt.configPath, "--from", archive, "--old-controller-fenced",
	}); err != nil {
		t.Fatalf("billet local restore of the deployment the config names: %v", err)
	}

	id, found, err := state.PeekDeploymentID(tgt.stateDir)
	if err != nil || !found || id != src.deployment {
		t.Fatalf("restored identity %q (found %v, %v); want %s", id, found, err, src.deployment)
	}
}

// TestARecoveryRefusesABackupOfAnotherDeploymentThanTheConfigNames: recover builds its own
// target, and over the deployment's own populated host whose configuration names another
// it is refused by the same planner, its ledger left exactly as it was.
func TestARecoveryRefusesABackupOfAnotherDeploymentThanTheConfigNames(t *testing.T) {
	stubLifecycleLock(t)

	f := newBackupFixture(t, true)
	archive := backupInto(t, f)
	other := anotherDeployment(t, f.deployment)
	nameDeployment(t, f, other)

	before := digestOf(t, filepath.Join(f.stateDir, "billet.db"))

	err := cmdLocalRecover(t.Context(), processEnv(), []string{
		"--config", f.configPath, "--from", archive, "--old-controller-fenced",
	})
	// THE PLANNER'S OWN WORDS, which the ledger verification's refusal does not say: recover
	// builds its target in a place of its own, and this is the test that it names the identity.
	requireRefusalNames(t, "a recovery", err, f.deployment, other, "server.deployment_id", "this backup is of deployment")

	if after := digestOf(t, filepath.Join(f.stateDir, "billet.db")); after != before {
		t.Fatal("a refused recovery changed the ledger")
	}

	if id, _, err := state.PeekDeploymentID(f.stateDir); err != nil || id != f.deployment {
		t.Fatalf("a refused recovery left the identity %q (%v); want %s untouched", id, err, f.deployment)
	}

	if _, err := os.Lstat(state.MaintenanceFencePath(f.stateDir)); !os.IsNotExist(err) {
		t.Fatalf("a refused recovery fenced the ledger: %v", err)
	}
}
