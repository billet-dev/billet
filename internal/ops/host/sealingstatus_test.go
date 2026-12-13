package host

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/sealing"
	"github.com/billet-dev/billet/internal/state"
)

// BILLET STATUS WARNS OF A KEY VALUES WAIT ON THAT THIS HOST PROVES ABSENT (#1599), and of
// one it could not read as could-not-tell; a host holding every key says nothing.
func TestBilletStatusWarnsOfAWaitedOnKeyThisHostLacks(t *testing.T) {
	stateDir := t.TempDir()
	cfgPath := writeCAConfig(t, stateDir)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	deployment, err := state.DeploymentID(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	statusPlane(t, stateDir, func(db *state.DB) {
		ctx := t.Context()

		if _, err := db.ClaimController(ctx, "control-01", deployment); err != nil {
			t.Fatal(err)
		}

		a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
		if err != nil {
			t.Fatal(err)
		}

		id, _, _, err := app.MintSealingKey(ctx, a, cfg.Server.IdentityDir, deployment, "operator")
		if err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer

		PrintUnheldSealingKeys(ctx, cli.Env{Stdout: &out}, cfg, db)

		if out.Len() != 0 {
			t.Fatalf("a host holding its key said:\n%s", out.String())
		}

		file := filepath.Join(sealing.Dir(cfg.Server.IdentityDir), sealing.FileName(id))

		// A FILE IT CANNOT READ IS COULD-NOT-TELL, never absent.
		if os.Geteuid() != 0 {
			if err := os.Chmod(file, 0); err != nil {
				t.Fatal(err)
			}

			out.Reset()
			PrintUnheldSealingKeys(ctx, cli.Env{Stdout: &out}, cfg, db)

			if !strings.Contains(out.String(), "could not be read here") || strings.Contains(out.String(), "not held") {
				t.Fatalf("a host that could not read its key said:\n%s", out.String())
			}
		}

		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}

		out.Reset()
		PrintUnheldSealingKeys(ctx, cli.Env{Stdout: &out}, cfg, db)

		if !strings.Contains(out.String(), "secrets  WARN key "+id) || !strings.Contains(out.String(), "not held on this host") {
			t.Fatalf("a host lacking its key said:\n%s", out.String())
		}
	})
}
