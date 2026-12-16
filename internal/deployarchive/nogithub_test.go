package deployarchive

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// noGitHubRequest is a backup of a deployment that serves no GitHub (ADR-065), its ledger
// external.
func noGitHubRequest(d deployment, dest string) BackupRequest {
	return BackupRequest{
		Dest:           dest,
		StateDir:       d.stateDir,
		ConfigPath:     d.configPath,
		DeploymentID:   d.id,
		NoGitHub:       true,
		ConfigBody:     []byte("server: {jobs: false}\n"),
		ExternalLedger: &ExternalLedger{Backend: "postgres", DSNEnv: "BILLET_STATE_DSN"},
		Now:            nowStub,
		Hostname:       "test-host",
	}
}

// noGitHubArchive writes and opens one.
func noGitHubArchive(t *testing.T) *Archive {
	t.Helper()

	d := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "archive")

	if _, err := Write(t.Context(), noGitHubRequest(d, dest)); err != nil {
		t.Fatalf("Write: %v", err)
	}

	a, err := Open(t.Context(), dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	return a
}

// AN ARCHIVE OF A DEPLOYMENT THAT SERVES NO GITHUB CARRIES NO KEY AND SAYS SO (ADR-065), at the
// schema that can say it, which an older billet refuses by version rather than as truncated.
func TestAnArchiveOfADeploymentWithNoGitHubCarriesNoKeyAndSaysSo(t *testing.T) {
	a := noGitHubArchive(t)

	if a.Manifest.Schema != 7 || !a.Manifest.NoGitHub || !a.Manifest.GitHub.IsZero() {
		t.Fatalf("schema %d, no GitHub %v, App %v; want 7, true and none", a.Manifest.Schema, a.Manifest.NoGitHub,
			a.Manifest.GitHub)
	}

	if _, held := a.Entry(EntryAppKey); held {
		t.Fatal("the archive of a deployment with no GitHub carries an App key")
	}
}

// THE CLAIM DECIDES, AND NOTHING MAY CONTRADICT IT: an archive not saying so is truncated without
// its key, a schema that cannot say so is not read as saying it, and a claim beside an App, a
// target or a broker is no archive.
func TestTheNoGitHubClaimDecidesAndNothingContradictsIt(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Manifest)
		want string
	}{
		"no claim":                   {func(m *Manifest) { m.Schema, m.NoGitHub = 3, false }, EntryAppKey},
		"schema 7 without the claim": {func(m *Manifest) { m.NoGitHub = false }, "schema 7"},
		"a schema 3 claim":           {func(m *Manifest) { m.Schema = 3 }, "no GitHub"},
		"a schema 5 claim":           {func(m *Manifest) { m.Schema = 5 }, "no GitHub"},
		"a schema 6 claim":           {func(m *Manifest) { m.Schema = 6 }, "no GitHub"},
		"beside a second App": {func(m *Manifest) {
			m.SecondAppKeys = []SecondAppIdentity{workspacesOf}
		}, "no GitHub"},
		"beside an App":   {func(m *Manifest) { m.GitHub = GitHubIdentity{Org: "acme", AppID: 7, InstallationID: 9} }, "no GitHub"},
		"beside a broker": {func(m *Manifest) { m.KeysWithBroker = true }, "no GitHub"},
		"beside a target": {func(m *Manifest) {
			m.Targets = []TargetIdentity{{Name: "personal", GitHubIdentity: personal}}
		}, "no GitHub"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDeployment(t)
			dest := filepath.Join(t.TempDir(), "archive")

			if _, err := Write(t.Context(), noGitHubRequest(d, dest)); err != nil {
				t.Fatalf("Write: %v", err)
			}

			rewriteManifest(t, dest, tc.edit)

			if _, err := Open(t.Context(), dest); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Open answered %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
}

// AN ARCHIVE SAYING THERE IS NO GITHUB MAY NOT CARRY A KEY: a deployment that holds none would be
// handed one.
func TestAnArchiveSayingThereIsNoGitHubCarriesNoKey(t *testing.T) {
	d := newDeployment(t)
	dest := filepath.Join(t.TempDir(), "archive")
	backupTo(t, d, dest)

	rewriteManifest(t, dest, func(m *Manifest) {
		m.Schema, m.NoGitHub, m.GitHub, m.Targets, m.SecondAppKeys = 7, true, GitHubIdentity{}, nil, nil
	})

	if _, err := Open(t.Context(), dest); err == nil || !strings.Contains(err.Error(), EntryAppKey) {
		t.Fatalf("an archive saying there is no GitHub and carrying a key answered %v", err)
	}
}

// A BACKUP REFUSES TO SAY THERE IS NO GITHUB BESIDE ANYTHING OF GITHUB'S IT WAS HANDED.
func TestABackupHoldsTheNoGitHubClaimToWhatItWasHanded(t *testing.T) {
	for name, edit := range map[string]func(*BackupRequest, deployment){
		"a key":    func(r *BackupRequest, d deployment) { r.AppKeyPEM = d.appKey },
		"an App":   func(r *BackupRequest, d deployment) { r.GitHub = d.github },
		"a broker": func(r *BackupRequest, _ deployment) { r.KeysWithBroker = true },
		"a second App": func(r *BackupRequest, d deployment) {
			r.SecondAppKeys = []SecondAppKey{{SecondAppIdentity: workspacesOf, PEM: d.appKey}}
		},
		"a target": func(r *BackupRequest, _ deployment) {
			r.Targets = []TargetKey{{Name: "personal", GitHub: personal}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDeployment(t)
			req := noGitHubRequest(d, filepath.Join(t.TempDir(), "archive"))
			edit(&req, d)

			if _, err := Write(t.Context(), req); err == nil || !strings.Contains(err.Error(), "serves no GitHub") {
				t.Errorf("Write answered %v, want the contradiction refused", err)
			}
		})
	}
}

// A RESTORE KEEPS A DEPLOYMENT WITH NO GITHUB ON ONE WITH NONE, EITHER WAY: onto a config that
// serves none it plans no key and refuses nothing; beside an App it is refused; and an archive of
// a deployment with an App is refused onto a config that serves none.
func TestARestoreKeepsNoGitHubToAConfigWithNone(t *testing.T) {
	a := noGitHubArchive(t)

	none := externalTarget(t, true)
	none.GitHub, none.AppKeyPath, none.NoGitHub = GitHubIdentity{}, "", true

	p, err := PlanRestore(t.Context(), a, none)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	if len(p.Refusals) != 0 {
		t.Errorf("a restore with no GitHub onto a config with none is refused: %+v", p.Refusals)
	}

	var planned []string
	for _, act := range p.Actions {
		planned = append(planned, act.Entry)
	}

	if slices.Contains(planned, EntryAppKey) || !slices.Contains(planned, EntryIdentity) {
		t.Errorf("the restore plans %v; want the identity and no App key", planned)
	}

	withApp := externalTarget(t, true)

	refused, err := PlanRestore(t.Context(), a, withApp)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	if got := refusalsMentioning(refused, "served no GitHub"); len(got) != 1 {
		t.Errorf("an archive with no GitHub onto a config with an App was refused for %+v", refused.Refusals)
	}

	for _, act := range refused.Actions {
		if act.Entry == EntryAppKey {
			t.Errorf("a refused restore with no GitHub plans an App key: %+v", act)
		}
	}

	refused, err = PlanRestore(t.Context(), externalArchive(t), none)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}

	if got := refusalsMentioning(refused, "serves no GitHub"); len(got) != 1 {
		t.Errorf("an archive with an App onto a config with none was refused for %+v", refused.Refusals)
	}
}

// A RECOVER HOLDS A DEPLOYMENT WITH NO GITHUB TO A CONFIG WITH NONE TOO: no App key planned, and
// refused beside an App, whatever else a recover decides.
func TestARecoverKeepsNoGitHubToAConfigWithNone(t *testing.T) {
	a := noGitHubArchive(t)

	none := externalTarget(t, true)
	none.GitHub, none.AppKeyPath, none.NoGitHub = GitHubIdentity{}, "", true

	p, err := PlanRecover(t.Context(), a, none)
	if err != nil {
		t.Fatalf("PlanRecover: %v", err)
	}

	if got := refusalsMentioning(p, "GitHub"); len(got) != 0 {
		t.Errorf("a recover with no GitHub onto a config with none is refused for its GitHub: %v", got)
	}

	for _, act := range p.Actions {
		if act.Entry == EntryAppKey {
			t.Errorf("a recover with no GitHub plans an App key: %+v", act)
		}
	}

	refused, err := PlanRecover(t.Context(), a, externalTarget(t, true))
	if err != nil {
		t.Fatalf("PlanRecover: %v", err)
	}

	if got := refusalsMentioning(refused, "served no GitHub"); len(got) != 1 {
		t.Errorf("a recover with no GitHub onto a config with an App was refused for %+v", refused.Refusals)
	}
}
