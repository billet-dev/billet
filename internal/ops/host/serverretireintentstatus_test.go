package host

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/retirement"
	"github.com/billet-dev/billet/internal/state"
)

// A RESUMED INTENT WITH NO STATUS JUDGES THE KEYS AGAIN BEFORE IT PUBLISHES ONE (#1598): a
// request that wrote the journal and was stopped before its status left a host where a key
// command saw no retirement. A published status is left alone; one that cannot be read
// refuses; and with no status, a key this host holds and the survivor lacks refuses
// before anything is published. NOT PARALLEL: retirement.Root is the package's.
func TestAResumedIntentWithNoStatusJudgesTheKeysBeforeItPublishes(t *testing.T) {
	old := retirement.Root
	retirement.Root = t.TempDir()

	t.Cleanup(func() { retirement.Root = old })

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

	j := retirement.Journal{Phase: retirement.PhaseIntent, Variant: retirement.VariantServerOnly}

	statusPlane(t, stateDir, func(db *state.DB) {
		ctx := t.Context()

		if _, err := db.ClaimController(ctx, "control-01", deployment); err != nil {
			t.Fatal(err)
		}

		a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
		if err != nil {
			t.Fatal(err)
		}

		if _, _, _, err := app.MintSealingKey(ctx, a, cfg.Server.IdentityDir, deployment, "operator"); err != nil {
			t.Fatal(err)
		}

		// NO STATUS, AND THE SURVIVOR HOLDS NONE OF THIS HOST'S KEY: refused, nothing published.
		r := publishMissingIntentStatus(ctx, db, j, deployment, survivorSaying(keysSaying(map[string]any{})),
			cfg)
		if r == nil || r.Reason != retireReasonSealing {
			t.Fatalf("a key the survivor lacks answered %+v, want the sealing refusal", r)
		}

		if _, presence, err := retirement.ReadStatus(); presence != retirement.StatusAbsent {
			t.Fatalf("the refusal published a status (%v, %v)", presence, err)
		}

		// A PUBLISHED STATUS IS LEFT ALONE, whatever the survivor says.
		if err := retirement.WriteStatus(retirement.PhaseIntent, j.Variant, time.Now()); err != nil {
			t.Fatal(err)
		}

		if r := publishMissingIntentStatus(ctx, db, j, deployment,
			survivorSaying(keysSaying(map[string]any{})), cfg); r != nil {
			t.Fatalf("a published status answered %+v", r)
		}

		// ONE THAT CANNOT BE READ REFUSES.
		if err := os.WriteFile(retirement.StatusPath(), []byte("not a status\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		r = publishMissingIntentStatus(ctx, db, j, deployment, survivorSaying(keysSaying(map[string]any{})),
			cfg)
		if r == nil || r.Reason != retireReasonStatus {
			t.Fatalf("an unreadable status answered %+v, want the status refusal", r)
		}

		// PAST INTENT, nothing is asked.
		past := j
		past.Phase = retirement.PhaseStopped

		if r := publishMissingIntentStatus(ctx, db, past, deployment, nil, cfg); r != nil {
			t.Fatalf("a stopped journal answered %+v", r)
		}
	})
}

// THE RESUME PUBLISHES A MISSING STATUS, AND ONLY AFTER THE KEYS ARE JUDGED (#1598): a
// structural test of the order, since the publication's admission reads the host's units.
func TestTheResumeJudgesTheKeysBeforeItPublishesAMissingStatus(t *testing.T) {
	src, err := os.ReadFile("serverretirerequest.go")
	if err != nil {
		t.Fatal(err)
	}

	file, err := parser.ParseFile(token.NewFileSet(), "serverretirerequest.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}

	var resume, publish *ast.FuncDecl

	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok {
			switch f.Name.Name {
			case "resumeRetirement":
				resume = f
			case "publishMissingIntentStatus":
				publish = f
			}
		}
	}

	if resume == nil || publish == nil {
		t.Fatal("resumeRetirement or publishMissingIntentStatus is gone; this gate is watching a name that moved")

		return
	}

	if !strings.Contains(string(src[resume.Pos()-1:resume.End()-1]), "publishMissingIntentStatus(") {
		t.Error("resumeRetirement does not publish a missing intent status")
	}

	body := string(src[publish.Pos()-1 : publish.End()-1])

	judge, write := strings.Index(body, "judgeSealingKeys("), strings.Index(body, "retirement.WriteStatus(")
	if judge < 0 || write < 0 || judge > write {
		t.Errorf("publishMissingIntentStatus does not judge the keys before it writes the status (%d, %d)", judge, write)
	}
}
