package host

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/sealing"
	"github.com/billet-dev/billet/internal/state"
)

// survivorSaying is a request's input whose survivor's status carries sealing as its
// sealing member, or no member at all when sealing is absentMember.
func survivorSaying(sealingMember any) *retireInput {
	m := map[string]any{"schema": float64(1)}
	if sealingMember != absentMember {
		m["sealing"] = sealingMember
	}

	return &retireInput{Survivor: &retireEnvelope{Host: "control-02", status: report{m: m}}}
}

// absentMember stands for a status from a billet older than #1531's.
var absentMember = &struct{}{}

func keysSaying(fingerprints map[string]any) map[string]any {
	list := []any{}

	ids := make([]string, 0, len(fingerprints))
	for id := range fingerprints {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	for _, id := range ids {
		list = append(list, map[string]any{"id": id, "fingerprint": fingerprints[id]})
	}

	return map[string]any{"keys": list}
}

// A RETIREMENT IS REFUSED WHILE THE SURVIVOR LACKS A KEY THIS HOST HOLDS (#1531): every
// key the ledger registers as a file that values wait on, and this host holds as
// recorded, must be held by the survivor at the ledger's fingerprint. Another key under
// its id, or none, refuses; what the survivor could not say, a key its report does not
// name and a report from a billet that says nothing of keys are could-not-tell. A key
// this host proves it does not hold is no refusal and is named for standard error.
func TestARetirementIsRefusedWhileTheSurvivorLacksAKeyThisHostHolds(t *testing.T) {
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

		// NOTHING SEALED, NOTHING AT STAKE: even a survivor that says nothing of keys.
		if unheld, r := judgeSealingKeys(ctx, db, survivorSaying(absentMember), cfg, deployment); r != nil ||
			len(unheld) != 0 {
			t.Fatalf("a ledger with no keys answered %v, %+v", unheld, r)
		}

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

		if _, _, _, err := app.RotateSealingKey(ctx, a, app.SealingRing(ctx, cfg, deployment, a),
			cfg.Server.IdentityDir, "operator"); err != nil {
			t.Fatal(err)
		}

		keys, err := a.SealingKeys(ctx)
		if err != nil || len(keys) != 2 {
			t.Fatalf("the ledger registers %+v, %v", keys, err)
		}

		recorded := map[string]any{}
		for i := range keys {
			recorded[keys[i].ID] = keys[i].Fingerprint
		}

		ids := []string{keys[0].ID, keys[1].ID}
		slices.Sort(ids)
		first, second := ids[0], ids[1]

		with := func(id string, v any) map[string]any {
			out := map[string]any{}
			for k, fp := range recorded {
				out[k] = fp
			}

			if v == absentMember {
				delete(out, id)
			} else {
				out[id] = v
			}

			return keysSaying(out)
		}

		if unheld, r := judgeSealingKeys(ctx, db, survivorSaying(keysSaying(recorded)), cfg, deployment); r != nil ||
			len(unheld) != 0 {
			t.Fatalf("a survivor holding every key answered %v, %+v", unheld, r)
		}

		for name, c := range map[string]struct {
			sealing any
			outcome string
			says    string
		}{
			"no file":         {with(second, nil), retireOutcomeRefused, second + " (no file on the survivor"},
			"another key":     {with(second, "ab"), retireOutcomeRefused, second + " (the survivor holds another"},
			"a file unread":   {with(first, map[string]any{"unknown": "permission denied"}), retireOutcomeUnknown, "permission denied"},
			"a key not named": {with(first, absentMember), retireOutcomeUnknown, first + " (the survivor's report names no such key"},
			"keys unknown":    {map[string]any{"unknown": "no key files here"}, retireOutcomeUnknown, "no key files here"},
			"an older billet": {absentMember, retireOutcomeUnknown, "carries no sealing.keys"},
			"a null member":   {nil, retireOutcomeUnknown, "carries no sealing.keys"},
			"no list":         {map[string]any{"keys": "x"}, retireOutcomeUnknown, "not a list"},
			"a key named twice": {map[string]any{"keys": []any{map[string]any{"id": first, "fingerprint": recorded[first]},
				map[string]any{"id": first, "fingerprint": recorded[first]}}}, retireOutcomeUnknown, "twice"},
		} {
			_, r := judgeSealingKeys(ctx, db, survivorSaying(c.sealing), cfg, deployment)
			if r == nil || r.Reason != retireReasonSealing || r.Outcome != c.outcome || !strings.Contains(r.Why, c.says) {
				t.Errorf("%s: answered %+v, want %s %s saying %q", name, r, c.outcome, retireReasonSealing, c.says)
				continue
			}

			if c.outcome == retireOutcomeRefused && !strings.Contains(r.Next, "billet sealing key export") {
				t.Errorf("%s: the refusal names no remedy: %+v", name, r)
			}
		}

		// A KEY FILE UNDER THE STORE IDENTITY BACKEND IS NOT USED HERE AND IS STILL ARCHIVED
		// WITH THE IDENTITY DIRECTORY, so it is still this retirement's to keep.
		store := *cfg
		server := *cfg.Server
		server.Identity = &config.IdentityConfig{Backend: config.IdentitySSM}
		store.Server = &server

		if _, r := judgeSealingKeys(ctx, db, survivorSaying(with(second, nil)), &store, deployment); r == nil ||
			r.Outcome != retireOutcomeRefused {
			t.Errorf("a key file under the store backend, which the survivor lacks, answered %+v", r)
		}

		// A KEY THIS HOST CANNOT READ IS STILL ITS TO KEEP.
		dir := sealing.Dir(cfg.Server.IdentityDir)
		chmodded := 0

		for _, d := range []string{dir, filepath.Join(dir, sealing.RetiredName)} {
			err := os.Chmod(filepath.Join(d, sealing.FileName(second)), 0o644)
			if err == nil {
				chmodded++
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		}

		if chmodded != 1 {
			t.Fatalf("made %d files of key %s readable by others, want its one", chmodded, second)
		}

		if _, r := judgeSealingKeys(ctx, db, survivorSaying(with(second, nil)), cfg, deployment); r == nil ||
			r.Outcome != retireOutcomeRefused {
			t.Errorf("a key this host could not read, which the survivor lacks, answered %+v", r)
		}

		// A KEY THIS HOST PROVES IT DOES NOT HOLD IS NOT THIS RETIREMENT'S TO KEEP.
		for _, d := range []string{dir, filepath.Join(dir, sealing.RetiredName)} {
			_ = os.Remove(filepath.Join(d, sealing.FileName(second)))
		}

		unheld, r := judgeSealingKeys(ctx, db, survivorSaying(with(second, nil)), cfg, deployment)
		if r != nil || !slices.Equal(unheld, []string{second}) {
			t.Fatalf("a key neither host holds answered %v, %+v; want it unheld and no refusal", unheld, r)
		}

		var stderr bytes.Buffer
		warnUnheldKeys(cli.Env{Stderr: &stderr}, unheld)
		if !strings.Contains(stderr.String(), second) || !strings.Contains(stderr.String(), "billet check") {
			t.Errorf("the warning said %q", stderr.String())
		}
	})
}

// THE ROLE KNOWS THE REFUSAL'S WORD: retire-answer.yml judges an answer's reason against
// its own list, and an answer whose reason it does not list is no answer to it.
func TestTheRoleKnowsTheSealingRefusal(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile(filepath.Join("..", "..", "..", "ansible_collections", "junioryono", "billet", "roles",
		"host", "tasks", "retire-answer.yml"))
	if err != nil {
		t.Fatal(err)
	}

	for line := range strings.SplitSeq(string(body), "\n") {
		list, found := strings.CutPrefix(strings.TrimSpace(line), "billet_retire_reasons: [")
		if !found {
			continue
		}

		if !slices.Contains(strings.Split(strings.TrimSuffix(list, "]"), ", "), retireReasonSealing) {
			t.Fatalf("retire-answer.yml's billet_retire_reasons does not list %q", retireReasonSealing)
		}

		return
	}

	t.Fatal("retire-answer.yml carries no billet_retire_reasons")
}

// THE REQUEST ASKS IT, LAST, OF THE SURVIVOR'S OWN STATUS (#1531): a key this host made
// and holds alone refuses the request, a survivor whose status names no such key or says
// nothing of keys is could-not-tell, and one that holds the key at the ledger's
// fingerprint is admitted.
func TestServerRetireRequestRefusesWhileTheSurvivorLacksAKey(t *testing.T) {
	f := newRequestFixture(t)
	f.reserve(t)

	keyID, _ := sealedSecret(t, backupFixture{configPath: f.cfg, stateDir: f.stateDir, deployment: f.identity},
		"kept-value")

	cfg, err := config.Load(f.cfg)
	mustOK(t, err)

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	mustOK(t, err)

	keys, err := a.SealingKeys(t.Context())
	closeDB()
	mustOK(t, err)

	if len(keys) != 1 || keys[0].ID != keyID {
		t.Fatalf("the ledger registers %+v, want %s alone", keys, keyID)
	}

	saying := func(sealingMember any) string {
		env := f.survivorReport(t)
		status, ok := env["status"].(map[string]any)
		if !ok {
			t.Fatalf("the survivor's report carries no status: %v", env)
		}

		if sealingMember == absentMember {
			delete(status, "sealing")
		} else {
			setPath(t, status, sealingMember, "sealing")
		}

		return f.input(t, map[string]any{"survivor": env})
	}

	for name, c := range map[string]struct {
		sealing any
		outcome string
	}{
		"a survivor without it":      {keysSaying(map[string]any{keyID: nil}), retireOutcomeRefused},
		"a survivor that names none": {keysSaying(map[string]any{}), retireOutcomeUnknown},
		"an older survivor":          {absentMember, retireOutcomeUnknown},
	} {
		out, code := f.request(t, saying(c.sealing), "--dry-run")

		m := retireAnswer(t, out)
		if code == 0 || m["outcome"] != c.outcome || m["reason"] != retireReasonSealing {
			t.Errorf("%s: exit %d, %s; want %s %s", name, code, out, c.outcome, retireReasonSealing)
		}
	}

	out, code := f.request(t, saying(keysSaying(map[string]any{keyID: keys[0].Fingerprint})), "--dry-run")
	if m := retireAnswer(t, out); code != 0 || m["outcome"] != retireOutcomeReported {
		t.Fatalf("a survivor holding the key: exit %d, %s", code, out)
	}
}

// THE KEYS ARE THE REQUEST'S LAST JUDGEMENT, AND A REAL REQUEST SAYS WHAT IT DOES NOT
// REFUSE BEFORE ITS INTENT: judgeRetireRequest calls judgeSealingKeys after every other
// judge, and retireRequestUnder calls warnUnheldKeys before applyRetireIntent.
func TestTheSealingJudgementIsTheRequestsLast(t *testing.T) {
	t.Parallel()

	f, err := parser.ParseFile(token.NewFileSet(), "serverretirerequest.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	calls := map[string][]string{}

	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || (fn.Name.Name != "judgeRetireRequest" && fn.Name.Name != "retireRequestUnder") {
			continue
		}

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok &&
					(strings.HasPrefix(id.Name, "judge") || id.Name == "warnUnheldKeys" || id.Name == "applyRetireIntent") {
					calls[fn.Name.Name] = append(calls[fn.Name.Name], id.Name)
				}
			}

			return true
		})
	}

	judged := calls["judgeRetireRequest"]
	if len(judged) < 2 || judged[len(judged)-1] != "judgeSealingKeys" {
		t.Errorf("judgeRetireRequest judges in the order %v, want judgeSealingKeys last", judged)
	}

	under := calls["retireRequestUnder"]
	w, a := slices.Index(under, "warnUnheldKeys"), slices.Index(under, "applyRetireIntent")
	if w < 0 || a < 0 || w > a {
		t.Errorf("retireRequestUnder calls %v, want warnUnheldKeys before applyRetireIntent", under)
	}
}
