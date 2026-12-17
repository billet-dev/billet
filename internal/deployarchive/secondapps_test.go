package deployarchive

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/state"
)

// workspacesOf is the default target's workspaces App these tests carry.
var workspacesOf = SecondAppIdentity{Target: "default", Kind: SecondAppWorkspaces, AppID: 501, InstallationID: 5010}

// backupWithSecondApps captures d plus the second Apps' keys given.
func backupWithSecondApps(t *testing.T, d deployment, dest string, keys []SecondAppKey) (Manifest, error) {
	t.Helper()

	db, err := state.OpenAdmin(t.Context(), d.stateDir)
	if err != nil {
		t.Fatalf("OpenAdmin: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	m, err := Write(t.Context(), BackupRequest{
		Dest: dest, StateDir: d.stateDir, ConfigPath: d.configPath, DeploymentID: d.id, GitHub: d.github,
		AppKeyPEM: d.appKey, SecondAppKeys: keys, ConfigBody: []byte("server: {}\n"), Snapshot: db.SnapshotInto,
		Now: nowStubAt(), Hostname: "test-host",
	})

	if cerr := db.Close(); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}

	return m, err
}

// targetWithWorkspaces is an empty target whose config declares the default target's workspaces
// App, its key at a path of its own.
func targetWithWorkspaces(t *testing.T) Target {
	t.Helper()

	tgt := newTarget(t, GitHubIdentity{Org: "acme", AppID: 42, InstallationID: 4242})
	tgt.SecondApps = []SecondAppPath{{
		SecondAppIdentity: workspacesOf,
		KeyPath:           filepath.Join(filepath.Dir(tgt.AppKeyPath), "app-private-key-workspaces.pem"),
		Field:             "github.workspaces_app.private_key_path",
	}}

	return tgt
}

// A SECOND APP'S KEY TRAVELS AND LANDS: the archive is schema 6, lists it, carries it under an entry
// of its own, and a restore installs it at the path the config gives it, a second run converging on
// it already there.
func TestASecondAppsKeyTravelsAndLands(t *testing.T) {
	src := newDeployment(t)
	key := otherAppKeyPEM(t)
	dest := filepath.Join(t.TempDir(), "archive")

	m, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf, PEM: key}})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	if m.Schema != 6 || len(m.SecondAppKeys) != 1 || m.SecondAppKeys[0] != workspacesOf {
		t.Fatalf("manifest = schema %d, second Apps %+v", m.Schema, m.SecondAppKeys)
	}

	if _, ok := m.Record("github-second-apps/workspaces/default.pem"); !ok {
		t.Fatalf("the manifest does not record the key's entry: %+v", m.Files)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := targetWithWorkspaces(t)
	restoreInto(t, a, tgt)

	if got := read(t, tgt.SecondApps[0].KeyPath); !bytes.Equal(got, key) {
		t.Error("the workspaces App's key did not land at its own path")
	}

	plan, err := PlanRestore(t.Context(), a, tgt)
	if err != nil {
		t.Fatalf("PlanRestore again: %v", err)
	}

	if len(plan.Refusals) > 0 || !plan.Nothing() {
		t.Errorf("the second plan is not a no-op: refusals %v, actions %+v", plan.Refusals, plan.Actions)
	}

	if paths := plan.SecondAppKeyPaths(); len(paths) != 1 || paths[0] != tgt.SecondApps[0].KeyPath {
		t.Errorf("the plan's second App key paths are %v, want the one it found there", paths)
	}

	// AN ABANDON CAN VOUCH FOR IT: its path maps back to the entry it came from.
	if entry, ok := entryForTargetPath(a, tgt, tgt.SecondApps[0].KeyPath); !ok || entry != workspacesOf.Entry() {
		t.Errorf("entryForTargetPath(%s) = %q, %v; want %s", tgt.SecondApps[0].KeyPath, entry, ok,
			workspacesOf.Entry())
	}
}

// AN ARCHIVE CARRYING NO SECOND APP IS THE ARCHIVE IT WAS: schema 3, nothing listed, and a config
// declaring one plans nothing for it, as every archive before schema 6 restores.
func TestAnArchiveWithoutASecondAppIsUnchanged(t *testing.T) {
	src := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "archive")

	m, err := backupWithSecondApps(t, src, dest, nil)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	if m.Schema != 3 || len(m.SecondAppKeys) != 0 {
		t.Fatalf("manifest = schema %d, second Apps %+v", m.Schema, m.SecondAppKeys)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := targetWithWorkspaces(t)
	restoreInto(t, a, tgt)

	if _, err := os.Lstat(tgt.SecondApps[0].KeyPath); !os.IsNotExist(err) {
		t.Errorf("a restore of an archive carrying no workspaces key wrote one: %v", err)
	}
}

// A KEY THE CONFIG HAS NOWHERE FOR IS REFUSED, never dropped: no such App, another App, a key kept in
// the identity store, or a file already there with other bytes.
func TestASecondAppsKeyIsHeldToTheConfig(t *testing.T) {
	src := newDeployment(t)
	key := otherAppKeyPEM(t)
	dest := filepath.Join(t.TempDir(), "archive")

	if _, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf,
		PEM: key}}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	cases := []struct {
		name  string
		edit  func(*Target)
		refus string
	}{
		{"no such App", func(tgt *Target) { tgt.SecondApps = nil }, "declares no workspaces App for target default"},
		{"the comments App, not the workspaces App", func(tgt *Target) {
			tgt.SecondApps[0].Kind = SecondAppComments
		}, "declares no workspaces App for target default"},
		{"another App", func(tgt *Target) { tgt.SecondApps[0].AppID = 502 }, "names that App as"},
		{"another installation", func(tgt *Target) { tgt.SecondApps[0].InstallationID = 5011 }, "names that App as"},
		{"the identity store", func(tgt *Target) {
			tgt.SecondApps[0].InStore = true
		}, "keeps that key in its identity store"},
		{"a file with other bytes", func(tgt *Target) {
			if err := os.WriteFile(tgt.SecondApps[0].KeyPath, appKeyPEM(t), 0o600); err != nil {
				t.Fatal(err)
			}
		}, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tgt := targetWithWorkspaces(t)
			c.edit(&tgt)

			plan, err := PlanRestore(t.Context(), a, tgt)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}

			if len(plan.Refusals) == 0 {
				t.Fatalf("a key with nowhere to land planned %+v", plan.Actions)
			}

			if c.refus != "" && !refusedWith(plan, c.refus) {
				t.Errorf("refusals %v, want one saying %q", plan.Refusals, c.refus)
			}

			for _, act := range plan.Actions {
				if act.Entry == workspacesOf.Entry() && act.Disposition == Install {
					t.Errorf("a refused plan still installs the key: %+v", act)
				}
			}
		})
	}
}

// A BACKUP IS REFUSED BEFORE ANYTHING IS WRITTEN for a second App's key beside a broker, without
// bytes, of an unknown kind, or listed twice.
func TestABackupRefusesASecondAppItCannotList(t *testing.T) {
	src := newDeployment(t)
	key := otherAppKeyPEM(t)

	cases := map[string][]SecondAppKey{
		"no bytes":     {{SecondAppIdentity: workspacesOf}},
		"unknown kind": {{SecondAppIdentity: SecondAppIdentity{Target: "default", Kind: "deploys", AppID: 1, InstallationID: 2}, PEM: key}},
		"twice": {
			{SecondAppIdentity: workspacesOf, PEM: key},
			{SecondAppIdentity: workspacesOf, PEM: key},
		},
		"a path for a name": {{SecondAppIdentity: SecondAppIdentity{Target: "../x", Kind: SecondAppComments, AppID: 1,
			InstallationID: 2}, PEM: key}},
		"larger than any key": {{SecondAppIdentity: workspacesOf, PEM: append(append([]byte(nil), key...),
			bytes.Repeat([]byte("\n"), 64<<10)...)}},
	}

	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "archive")

			if _, err := backupWithSecondApps(t, src, dest, keys); err == nil {
				t.Fatal("the backup was written")
			}

			if _, err := os.Lstat(dest); !os.IsNotExist(err) {
				t.Errorf("a refused backup created %s: %v", dest, err)
			}
		})
	}

	t.Run("beside a broker", func(t *testing.T) {
		db, err := state.OpenAdmin(t.Context(), src.stateDir)
		if err != nil {
			t.Fatalf("OpenAdmin: %v", err)
		}

		defer func() { _ = db.Close() }()

		dest := filepath.Join(t.TempDir(), "archive")

		_, err = Write(t.Context(), BackupRequest{
			Dest: dest, StateDir: src.stateDir, DeploymentID: src.id, GitHub: src.github, KeysWithBroker: true,
			SecondAppKeys: []SecondAppKey{{SecondAppIdentity: workspacesOf, PEM: key}}, Snapshot: db.SnapshotInto,
			Now: nowStubAt(),
		})
		if err == nil || !strings.Contains(err.Error(), "broker") {
			t.Fatalf("Write = %v, want a refusal naming the broker", err)
		}

		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			t.Errorf("a refused backup created %s: %v", dest, err)
		}
	})
}

// A MANIFEST CANNOT LIST A SECOND APP HONESTLY under a schema before 6, beside a broker's claim, of an
// unknown kind, twice, for a name no entry can carry, or naming no App.
func TestAManifestListingASecondAppDishonestlyIsRefused(t *testing.T) {
	base := Manifest{Schema: 6, Kind: Kind, DeploymentID: "d", SecondAppKeys: []SecondAppIdentity{workspacesOf}}

	if _, err := decodeManifest(encodeForTest(t, base)); err != nil {
		t.Fatalf("an honest manifest is refused: %v", err)
	}

	cases := map[string]func(*Manifest){
		"schema 5":   func(m *Manifest) { m.Schema = 5 },
		"a broker":   func(m *Manifest) { m.KeysWithBroker = true },
		"a kind":     func(m *Manifest) { m.SecondAppKeys[0].Kind = "deploys" },
		"twice":      func(m *Manifest) { m.SecondAppKeys = append(m.SecondAppKeys, workspacesOf) },
		"a path":     func(m *Manifest) { m.SecondAppKeys[0].Target = "a/b" },
		"no target":  func(m *Manifest) { m.SecondAppKeys[0].Target = "" },
		"no App":     func(m *Manifest) { m.SecondAppKeys[0].AppID = 0 },
		"no install": func(m *Manifest) { m.SecondAppKeys[0].InstallationID = 0 },
		"none at 6":  func(m *Manifest) { m.SecondAppKeys = nil },
		"its parent": func(m *Manifest) { m.SecondAppKeys[0].Target = ".." },
	}

	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			m := base
			m.SecondAppKeys = append([]SecondAppIdentity(nil), base.SecondAppKeys...)
			edit(&m)

			if _, err := decodeManifest(encodeForTest(t, m)); err == nil {
				t.Fatalf("decodeManifest accepted %+v", m.SecondAppKeys)
			}
		})
	}
}

// encodeForTest renders a manifest as a backup writes one.
func encodeForTest(t *testing.T, m Manifest) []byte {
	t.Helper()

	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return body
}

// AN ARCHIVE MISSING A LISTED KEY IS TRUNCATED, and one carrying a key it does not list cannot account
// for it: both are refused at Open.
func TestOpenHoldsTheSecondAppKeysToTheirList(t *testing.T) {
	src := newDeployment(t)
	key := otherAppKeyPEM(t)

	t.Run("a listed key missing", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "archive")
		if _, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf,
			PEM: key}}); err != nil {
			t.Fatalf("Write: %v", err)
		}

		if err := os.Remove(filepath.Join(dest, workspacesOf.Entry())); err != nil {
			t.Fatal(err)
		}

		// ITS RECORD GONE TOO, as a truncated write leaves it: the list is what still names the key.
		raw := read(t, filepath.Join(dest, EntryManifest))

		var m Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}

		kept := m.Files[:0]
		for _, f := range m.Files {
			if f.Path != workspacesOf.Entry() {
				kept = append(kept, f)
			}
		}

		if len(kept) == len(m.Files) {
			t.Fatal("the manifest records no such key, so this case removes nothing")
		}

		m.Files = kept

		body, err := m.encode()
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dest, EntryManifest), body, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := Open(t.Context(), dest); err == nil || !strings.Contains(err.Error(), workspacesOf.Entry()) {
			t.Fatalf("Open of an archive missing a listed key and its record = %v; want a refusal naming it", err)
		}
	})

	t.Run("a key not listed", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "archive")
		comments := SecondAppIdentity{Target: "default", Kind: SecondAppComments, AppID: 601, InstallationID: 6010}

		if _, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf, PEM: key},
			{SecondAppIdentity: comments, PEM: appKeyPEM(t)}}); err != nil {
			t.Fatalf("Write: %v", err)
		}

		// ITS RECORD KEPT, its file whole: only the list's claim is gone, which alone must refuse it.
		raw := read(t, filepath.Join(dest, EntryManifest))

		var m Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}

		m.SecondAppKeys = []SecondAppIdentity{workspacesOf}

		body, err := m.encode()
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dest, EntryManifest), body, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := Open(t.Context(), dest); err == nil || !strings.Contains(err.Error(), comments.Entry()) {
			t.Fatalf("Open of an archive carrying a key it does not list = %v; want a refusal naming it", err)
		}
	})
}

// THE SECOND APP'S ENTRIES ARE NO RUNNER APP'S, whatever the target is called, and both are installed
// as App keys.
func TestASecondAppsEntryIsNeverARunnerKey(t *testing.T) {
	for _, target := range []string{"default", "app-private-key", "workspaces", "personal"} {
		for kind := range secondAppKinds {
			entry := EntrySecondAppKeyFor(kind, target)

			// A RUNNER APP'S KEY IS UNDER appKeyPrefix, which no second App's entry is.
			if entry == EntryAppKey || strings.HasPrefix(entry, appKeyPrefix) {
				t.Errorf("%s reads as a runner App's key", entry)
			}

			if !isAppKeyEntry(entry) || !isSecondAppKeyEntry(entry) {
				t.Errorf("%s is not installed as an App key", entry)
			}
		}
	}

	if isSecondAppKeyEntry(EntryAppKey) || isSecondAppKeyEntry(EntryAppKeyFor("personal")) {
		t.Error("a runner App's key reads as a second App's")
	}
}

// A SECOND APP'S KEY NEVER RENDERS, by any verb or as JSON.
func TestASecondAppKeyNeverRendersItsKey(t *testing.T) {
	k := SecondAppKey{SecondAppIdentity: workspacesOf, PEM: []byte("-----BEGIN SECRET-----")}

	body, err := json.Marshal(k)
	if err != nil {
		t.Fatal(err)
	}

	if bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString(k.PEM))) {
		t.Errorf("the JSON carries the key, as base64: %s", body)
	}

	outs := []string{string(body)}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		outs = append(outs, fmt.Sprintf(verb, k))
	}

	for _, out := range outs {
		if strings.Contains(out, "SECRET") || strings.Contains(out, "534543524554") {
			t.Errorf("a rendering carries the key: %s", out)
		}
	}
}

// TWO KEYS THE CONFIG SPELLS APART AND THE HOST HOLDS AS ONE FILE ARE REFUSED before anything is
// published: the second install would fail only after the ledger had landed.
func TestTwoKeysLandingAtOneFileAreRefused(t *testing.T) {
	src := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "archive")

	if _, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf,
		PEM: otherAppKeyPEM(t)}}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := targetWithWorkspaces(t)

	// THE RUNNER KEY'S DIRECTORY, REACHED THROUGH A LINK, so its spelling differs and its file does not.
	link := filepath.Join(t.TempDir(), "keys")
	if err := os.Symlink(filepath.Dir(tgt.AppKeyPath), link); err != nil {
		t.Fatal(err)
	}

	tgt.SecondApps[0].KeyPath = filepath.Join(link, filepath.Base(tgt.AppKeyPath))

	plan, err := PlanRestore(t.Context(), a, tgt)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	if !refusedWith(plan, "are one file on this host") {
		t.Fatalf("two keys at one file planned %+v, refusals %v", plan.Actions, plan.Refusals)
	}
}

// A KEY PATH THAT CLIMBS WITH ".." IS REFUSED: a link before it and the spelling can name different
// directories, one of them inside the state directory.
func TestAKeyPathClimbingWithDotDotIsRefused(t *testing.T) {
	src := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "archive")

	if _, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf,
		PEM: otherAppKeyPEM(t)}}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := targetWithWorkspaces(t)
	dir := filepath.Dir(tgt.SecondApps[0].KeyPath)
	tgt.SecondApps[0].KeyPath = filepath.Join(dir, "sub") + "/../" + filepath.Base(tgt.SecondApps[0].KeyPath)

	plan, err := PlanRestore(t.Context(), a, tgt)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	if !refusedWith(plan, "climbs with") {
		t.Fatalf("a key path with \"..\" planned %+v, refusals %v", plan.Actions, plan.Refusals)
	}
}

// A KEY THE ARCHIVE CARRIES IS NEVER INSTALLED WHERE AN APP IT DOES NOT CARRY ALSO NAMES ITS KEY: the
// comments App's key, left out of the backup, would read as the workspaces App's once it landed.
func TestACarriedKeyNeverLandsAtAnOmittedAppsPath(t *testing.T) {
	src := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "archive")

	if _, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf,
		PEM: otherAppKeyPEM(t)}}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := targetWithWorkspaces(t)

	link := filepath.Join(t.TempDir(), "keys")
	if err := os.Symlink(filepath.Dir(tgt.SecondApps[0].KeyPath), link); err != nil {
		t.Fatal(err)
	}

	tgt.SecondApps = append(tgt.SecondApps, SecondAppPath{
		SecondAppIdentity: SecondAppIdentity{Target: "default", Kind: SecondAppComments, AppID: 601,
			InstallationID: 6010},
		KeyPath: filepath.Join(link, filepath.Base(tgt.SecondApps[0].KeyPath)),
		Field:   "github.comments_app.private_key_path",
	})

	plan, err := PlanRestore(t.Context(), a, tgt)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	if !refusedWith(plan, "github.workspaces_app.private_key_path and github.comments_app.private_key_path are "+
		"one file") {
		t.Fatalf("a key at an omitted App's path planned %+v, refusals %v", plan.Actions, plan.Refusals)
	}
}

// A HOST WHOSE BROKER HOLDS ITS KEYS NOW LEAVES AN ARCHIVE'S SECOND APP KEY IN THE ARCHIVE (ADR-025's
// amendment, #2149), as it does the runner App's: its config names the App by its ids alone, so there
// is no file to install it at, and that is no reason to refuse the restore.
func TestASecondAppsKeyStaysInTheArchiveOnAHostOnABroker(t *testing.T) {
	src := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "archive")

	if _, err := backupWithSecondApps(t, src, dest, []SecondAppKey{{SecondAppIdentity: workspacesOf,
		PEM: otherAppKeyPEM(t)}}); err != nil {
		t.Fatalf("Write: %v", err)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	tgt := targetWithWorkspaces(t)
	tgt.KeysWithBroker = true
	tgt.SecondApps[0].KeyPath = ""

	plan, err := PlanRestore(t.Context(), a, tgt)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	for _, r := range plan.Refusals {
		if strings.Contains(r.What, "workspaces") {
			t.Errorf("a brokered host refused the archive's second App key: %v", r)
		}
	}

	for _, act := range plan.Actions {
		if act.Entry == workspacesOf.Entry() && act.Disposition == Install {
			t.Errorf("a brokered host installs a second App's key: %+v", act)
		}
	}
}
