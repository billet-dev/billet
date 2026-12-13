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

// continuationAt is a continuation's mode, row and input as the role's continue route
// sends them for an intent with no status: a round of this run started a minute ago, this
// host's own report, and the survivor's, from survivor, whose status carries sealing.
func continuationAt(survivor string, sealing any) (retireMode, state.Retirement, *retireInput) {
	now := retireNow()
	started := now.Add(-time.Minute)
	collected := started.Add(time.Second)

	m := retireMode{run: "holder-1", retiringHost: "control-01", survivorHost: "control-02",
		reportMaxAge: 10 * time.Minute}
	row := state.Retirement{ReservedAt: now.Add(-2 * time.Minute).Format(time.RFC3339Nano)}
	in := survivorSaying(sealing)
	in.Round = retireRound{ID: m.run + "-" + started.Format(time.RFC3339Nano), StartedAt: started.Format(time.RFC3339Nano)}
	in.Self = &retireEnvelope{Host: m.retiringHost, CollectedAt: collected.Format(time.RFC3339Nano), collected: collected}
	in.Survivor.Host, in.Survivor.CollectedAt, in.Survivor.collected = survivor, collected.Format(time.RFC3339Nano), collected

	return m, row, in
}

// A RESUMED INTENT WITH NO STATUS JUDGES THE KEYS AGAIN BEFORE IT PUBLISHES ONE (#1598): a
// request that wrote the journal and was stopped before its status left a host where a key
// command saw no retirement. The continuation must carry the survivor's report, bound as a
// request's is: none is could-not-tell, another host's is refused, and one lacking this
// host's key refuses, each before anything is published. A published status is left
// alone; one that cannot be read refuses; past intent nothing is asked. NOT PARALLEL:
// retirement.Root is the package's.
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
	lacking := keysSaying(map[string]any{})

	unpublished := func(t *testing.T) {
		t.Helper()

		if _, presence, err := retirement.ReadStatus(); presence != retirement.StatusAbsent {
			t.Fatalf("a refusal published a status (%v, %v)", presence, err)
		}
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

		if _, _, _, err := app.MintSealingKey(ctx, a, cfg.Server.IdentityDir, deployment, "operator"); err != nil {
			t.Fatal(err)
		}

		// NO SURVIVOR REPORT, as the continue route sent before #1598: could-not-tell.
		m, row, in := continuationAt("control-02", lacking)
		in.Survivor = nil

		if r := publishMissingIntentStatus(ctx, m, db, j, deployment, row, in, cfg); r == nil ||
			r.Reason != retireReasonSurvivor || !strings.Contains(r.Next, "retirement-continue.yml") {
			t.Fatalf("a continuation with no survivor report answered %+v, want could-not-tell naming the fix", r)
		}

		unpublished(t)

		// ANOTHER HOST'S REPORT is refused by the binding.
		m, row, in = continuationAt("control-03", lacking)
		if r := publishMissingIntentStatus(ctx, m, db, j, deployment, row, in, cfg); r == nil ||
			r.Reason != retireReasonReportHost {
			t.Fatalf("another host's report answered %+v, want the binding's refusal", r)
		}

		unpublished(t)

		// THE SURVIVOR LACKS THIS HOST'S KEY: refused, nothing published.
		m, row, in = continuationAt("control-02", lacking)
		if r := publishMissingIntentStatus(ctx, m, db, j, deployment, row, in, cfg); r == nil ||
			r.Reason != retireReasonSealing {
			t.Fatalf("a key the survivor lacks answered %+v, want the sealing refusal", r)
		}

		unpublished(t)

		// A PUBLISHED STATUS IS LEFT ALONE, whatever the continuation carries.
		if err := retirement.WriteStatus(retirement.PhaseIntent, j.Variant, time.Now()); err != nil {
			t.Fatal(err)
		}

		if r := publishMissingIntentStatus(ctx, m, db, j, deployment, row, nil, cfg); r != nil {
			t.Fatalf("a published status answered %+v", r)
		}

		// ONE THAT CANNOT BE READ REFUSES.
		if err := os.WriteFile(retirement.StatusPath(), []byte("not a status\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if r := publishMissingIntentStatus(ctx, m, db, j, deployment, row, in, cfg); r == nil ||
			r.Reason != retireReasonStatus {
			t.Fatalf("an unreadable status answered %+v, want the status refusal", r)
		}

		// PAST INTENT, nothing is asked, and no survivor report is needed.
		past := j
		past.Phase = retirement.PhaseStopped

		if r := publishMissingIntentStatus(ctx, m, db, past, deployment, row, nil, cfg); r != nil {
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
