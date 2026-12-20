package host

import (
	"os"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/state"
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

// TestARestoreRefusesABackupOfAnotherDeploymentThanTheConfigNames: a host whose
// configuration names its deployment (server.deployment_id, #2367) takes no backup of
// another, through restore's own planner, and installs nothing; the dry run says so too.
func TestARestoreRefusesABackupOfAnotherDeploymentThanTheConfigNames(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	archive := backupInto(t, src)

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	other := strings.Repeat("e", len(src.deployment))
	if other == src.deployment {
		t.Fatalf("the source's deployment %s is the stand-in for another", src.deployment)
	}

	nameDeployment(t, tgt, other)

	for _, dry := range []bool{true, false} {
		args := []string{"--config", tgt.configPath, "--from", archive, "--old-controller-fenced"}
		if dry {
			args = append(args, "--dry-run")
		}

		err := cmdLocalRestore(t.Context(), processEnv(), args)
		if err == nil {
			t.Fatalf("a restore (dry run %v) of deployment %s beside a config naming %s succeeded",
				dry, src.deployment, other)
		}

		for _, want := range []string{src.deployment, other, "server.deployment_id"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal (dry run %v) does not name %s: %v", dry, want, err)
			}
		}

		if probe := state.ProbeDeploymentID(tgt.stateDir); probe == state.IdentityPresent {
			t.Fatalf("a refused restore (dry run %v) installed a deployment identity", dry)
		}

		if _, err := os.Lstat(state.MaintenanceFencePath(tgt.stateDir)); !os.IsNotExist(err) {
			t.Fatalf("a refused restore (dry run %v) fenced the ledger: %v", dry, err)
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
