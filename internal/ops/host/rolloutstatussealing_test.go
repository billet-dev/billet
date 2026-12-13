package host

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/sealing"
	"github.com/billet-dev/billet/internal/state"
)

// statusSealingKeys is the report's sealing member as fingerprint by id, or a failed
// test when it is not the keys' list.
func statusSealingKeys(t *testing.T, raw map[string]any, out string) map[string]any {
	t.Helper()

	member, ok := raw["sealing"].(map[string]any)
	if !ok {
		t.Fatalf("sealing is %v, want an object\n%s", raw["sealing"], out)
	}

	list, ok := member["keys"].([]any)
	if !ok || len(member) != 1 {
		t.Fatalf("sealing is %v, want {\"keys\": [...]}\n%s", member, out)
	}

	got := map[string]any{}

	for _, e := range list {
		k, ok := e.(map[string]any)
		if !ok || len(k) != 4 {
			t.Fatalf("a key is %v, want {id, fingerprint, waited_on, recorded}\n%s", e, out)
		}

		id, ok := k["id"].(string)
		if !ok {
			t.Fatalf("a key names no id: %v\n%s", k, out)
		}

		// AS THE LEDGER RECORDS THEM (#1599): whether values wait on the key, and its fingerprint.
		if _, ok := k["waited_on"].(bool); !ok {
			t.Fatalf("key %s carries no waited_on: %v\n%s", id, k, out)
		}

		if r, ok := k["recorded"].(string); !ok || r == "" {
			t.Fatalf("key %s carries no recorded fingerprint: %v\n%s", id, k, out)
		}

		got[id] = k["fingerprint"]
	}

	return got
}

// statusSealingMember is one key's member of the report's sealing keys.
func statusSealingMember(t *testing.T, raw map[string]any, id, member string) any {
	t.Helper()

	sealingMember, ok := raw["sealing"].(map[string]any)
	if !ok {
		t.Fatalf("the report's sealing is %v", raw["sealing"])
	}

	list, ok := sealingMember["keys"].([]any)
	if !ok {
		t.Fatalf("the report's sealing keys are %v", sealingMember["keys"])
	}

	for _, e := range list {
		if k, ok := e.(map[string]any); ok && k["id"] == id {
			return k[member]
		}
	}

	t.Fatalf("the report names no key %s", id)

	return nil
}

// A CONTROLLER'S STATUS SAYS WHAT KEY FILES IT HOLDS, AS EVIDENCE (#1531): each key the
// ledger registers as a file, with the fingerprint of the file this host holds under
// its id, null where none is, and unknown where the file could not be read as the
// deployment's key; never a verdict, and never the key. A retirement on another host
// judges it against its own read of the registry.
func TestRolloutStatusReportsTheKeyFilesThisHostHolds(t *testing.T) {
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

	recorded := map[string]string{}
	retired := ""

	statusPlane(t, stateDir, func(db *state.DB) {
		if _, err := db.ClaimController(t.Context(), "control-01", deployment); err != nil {
			t.Fatalf("ClaimController: %v", err)
		}

		a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 256 * config.GiB}, nil)
		if err != nil {
			t.Fatal(err)
		}

		if _, _, _, err := app.MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, deployment,
			"operator test"); err != nil {
			t.Fatalf("MintSealingKey: %v", err)
		}

		if _, _, _, err := app.RotateSealingKey(t.Context(), a, app.SealingRing(t.Context(), cfg, deployment, a),
			cfg.Server.IdentityDir, "operator test"); err != nil {
			t.Fatalf("RotateSealingKey: %v", err)
		}

		keys, err := a.SealingKeys(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		for i := range keys {
			recorded[keys[i].ID] = keys[i].Fingerprint

			// THE ROTATED-OUT KEY WRAPS NOTHING, so it may be retired, and nothing waits on it.
			if keys[i].State == alloc.SealingKeyPrevious {
				if err := a.RetireSealingKey(t.Context(), keys[i].ID, "operator test"); err != nil {
					t.Fatalf("RetireSealingKey: %v", err)
				}

				retired = keys[i].ID
			}
		}
	})

	if len(recorded) != 2 || retired == "" {
		t.Fatalf("the ledger registers %v, retired %q, want two keys, one retired", recorded, retired)
	}

	_, raw, out := statusJSON(t, cfgPath)

	got := statusSealingKeys(t, raw, out)
	for id, fp := range recorded {
		if got[id] != fp {
			t.Errorf("key %s is reported %v, and its file holds %s\n%s", id, got[id], fp, out)
		}

		// THE CURRENT KEY IS WAITED ON AND THE RETIRED ONE, WRAPPING NOTHING, IS NOT; each one's
		// recorded print is the ledger's.
		if statusSealingMember(t, raw, id, "recorded") != fp || statusSealingMember(t, raw, id, "waited_on") != (id != retired) {
			t.Errorf("key %s is reported recorded %v, waited on %v; want %s and %t\n%s", id,
				statusSealingMember(t, raw, id, "recorded"), statusSealingMember(t, raw, id, "waited_on"), fp,
				id != retired, out)
		}
	}

	if len(got) != len(recorded) {
		t.Errorf("reported %v, want exactly the ledger's %v", got, recorded)
	}

	// ONE FILE GONE, ONE THAT ANOTHER ACCOUNT COULD READ: null, and unknown.
	var gone, open string

	for id := range recorded {
		if gone == "" {
			gone = id
		} else {
			open = id
		}
	}

	dir := sealing.Dir(cfg.Server.IdentityDir)
	for _, d := range []string{dir, filepath.Join(dir, sealing.RetiredName)} {
		if err := os.Remove(filepath.Join(d, sealing.FileName(gone))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}

		if err := os.Chmod(filepath.Join(d, sealing.FileName(open)), 0o644); err != nil &&
			!errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}

	_, raw, out = statusJSON(t, cfgPath)

	got = statusSealingKeys(t, raw, out)
	if fp, present := got[gone]; !present || fp != nil {
		t.Errorf("a key no file holds is reported %v (present %v), want null\n%s", fp, present, out)
	}

	if why, ok := got[open].(map[string]any); !ok || len(why) != 1 || why["unknown"] == nil {
		t.Errorf("a key file another account could read is reported %v, want unknown\n%s", got[open], out)
	}
}

// A LEDGER BOUND TO NO DEPLOYMENT HOLDS NO KEY TO A DEPLOYMENT: the member is unknown,
// and the report is still made.
func TestRolloutStatusSaysUnknownForAnUnboundLedgersKeys(t *testing.T) {
	stateDir := t.TempDir()
	cfgPath := writeCAConfig(t, stateDir)

	statusPlane(t, stateDir, func(*state.DB) {})

	_, raw, out := statusJSON(t, cfgPath)

	member, ok := raw["sealing"].(map[string]any)
	if !ok || len(member) != 1 || member["unknown"] == nil {
		t.Fatalf("an unbound ledger's sealing is %v, want unknown\n%s", raw["sealing"], out)
	}
}
