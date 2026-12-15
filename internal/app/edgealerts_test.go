package app

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/webauth"
)

// THE EDGE'S ALERTS ARE THE RULES THE CONFIGURATION NAMES, each with the mute the ledger holds
// for it, and nothing where the configuration names no alerts.
func TestTheEdgesAlertsAreTheConfiguredRulesWithTheirMutes(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	if _, err := a.EnsureAlertRules(t.Context(), []string{"deploys", "gone"}); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	for _, rule := range []string{"deploys", "gone"} {
		if err := a.MuteAlertRule(t.Context(), rule, until, "alex"); err != nil {
			t.Fatal(err)
		}
	}

	cfg := &config.Config{Server: &config.ServerConfig{Alerts: &config.AlertsConfig{Rules: []config.AlertRule{
		{Name: "deploys", Match: config.AlertMatch{Repository: "acme/api", Workflow: "deploy.yml", Tier: "large"},
			On: config.AlertConditions{Failed: true, Stranded: true, WaitedLongerThan: "10m"}, InARow: 2, Cooldown: "1h"},
		{Name: "slow", On: config.AlertConditions{RunningLongerThan: "2h"}},
	}}}}

	if _, ok := alertsOption(&config.Config{Server: &config.ServerConfig{}}, a); ok {
		t.Error("a configuration naming no alerts was offered them")
	}
	if _, ok := alertsOption(cfg, a); !ok {
		t.Fatal("a configuration naming alerts was not offered them")
	}

	rules, notices, err := (&edgeAlerts{rules: cfg.Server.Alerts.Rules, a: a}).Read(t.Context(), func(alloc.JobRepository) bool { return true }, 10)
	if err != nil || len(notices) != 0 {
		t.Fatalf("Read: %v, %d notices", err, len(notices))
	}
	if len(rules) != 2 {
		t.Fatalf("rules = %+v; want the two the configuration names, never the mute of one it no longer does", rules)
	}

	d, s := rules[0], rules[1]
	if d.Name != "deploys" || !d.MutedUntil.Equal(until) || d.Match.Repository != "acme/api" ||
		d.Match.Workflow != "deploy.yml" || d.Match.Tier != "large" || !d.Conditions.Failed || !d.Conditions.Stranded ||
		d.Conditions.Cancelled || d.Conditions.WaitedLongerThan != "10m" || d.InARow != 2 || d.Cooldown != "1h" {
		t.Errorf("deploys = %+v", d)
	}
	if s.Name != "slow" || !s.MutedUntil.IsZero() || s.Conditions.RunningLongerThan != "2h" || s.InARow != 1 {
		t.Errorf("slow = %+v; want in a row 1 where the configuration leaves it out", s)
	}
}

// THE SERVED API SHOWS A PERSON THE NOTICES OF THE JOBS THEY MAY SEE AND NO OTHER'S, through the
// assembly the control plane serves: the ledger's notice, the repository its job was recorded
// with, the edge's reader and the API's scope.
func TestTheServedAlertsShowOnlyTheNoticesOfJobsAPersonMaySee(t *testing.T) {
	githubForWorkspaces(t, "admin")
	a, seen := jobOn(t)
	if err := a.RecordJobIdentity(t.Context(), seen, alloc.HistoryJob{JobID: "41", Owner: "acme",
		Repository: "api", RunID: 41000}); err != nil {
		t.Fatal(err)
	}

	other, err := a.Reserve(t.Context(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Assign(t.Context(), other.ID, other.Epoch, 8, 2); err != nil {
		t.Fatal(err)
	}
	if err := a.Bind(t.Context(), other.ID, other.Epoch, "n1"); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordJobIdentity(t.Context(), other.ID, alloc.HistoryJob{JobID: "42", Owner: "acme",
		Repository: "secret", RunID: 42000}); err != nil {
		t.Fatal(err)
	}
	// EACH JOB PROVED BY GITHUB'S IDS for its run, which alone admit a reader to it (#519).
	for _, proof := range []struct {
		repo           string
		run, id, owner int64
	}{{"acme/api", 41000, 501, 10}, {"acme/secret", 42000, 502, 10}} {
		if n, err := a.RecordRepositoryProof(t.Context(), proof.repo, proof.run, proof.id, proof.owner, alloc.RunPullRequests{}); err != nil ||
			n != 1 {
			t.Fatalf("prove %s: %d, %v", proof.repo, n, err)
		}
	}

	for _, lease := range []string{seen, other.ID} {
		if _, err := a.RecordAlertJudgement(t.Context(), &alloc.AlertJudgement{Rule: "deploys", LeaseID: lease,
			Condition: "failed", Key: lease, Outcome: alloc.AlertHit, InARow: 1,
			Notices: []alloc.AlertNotice{{Destination: "oncall", Payload: []byte(`{}`)}}}); err != nil {
			t.Fatal(err)
		}
	}

	cfg := workspacesConfig(writeTestKey(t))
	cfg.Server.Edge = &config.EdgeConfig{Listen: "127.0.0.1:0", PublicURL: "http://127.0.0.1:7718"}
	cfg.Server.Alerts = &config.AlertsConfig{Rules: []config.AlertRule{{Name: "deploys",
		On: config.AlertConditions{Failed: true}}}}
	// TIER T OPENS A TERMINAL IN A BROWSER, so its holds are said.
	cfg.Tiers = append(cfg.Tiers, config.Tier{Label: "t", Debug: &config.TierDebug{Attach: true, SSH: true}})

	_, served, _, err := edgeOptions(cfg, a, nil, Steering{}, func(string) string { return "" },
		slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatalf("edgeOptions: %v", err)
	}

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "mona"},
		webauth.NewScopeOf(nil, []webauth.Repository{{Name: "acme/api", ID: 501, OwnerID: 10}}),
		time.Now().Add(time.Hour))
	t.Cleanup(g.End)

	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodGet,
		"/api/v1/alerts", http.NoBody))

	var got api.AlertsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%d %v %s", rec.Code, err, rec.Body)
	}
	if len(got.Notices) != 1 || got.Notices[0].Lease != seen || strings.Contains(rec.Body.String(), other.ID) {
		t.Errorf("notices = %+v; want acme/api's alone, nothing of acme/secret's job", got.Notices)
	}
	if got.Notices[0].HeldUntil != "" {
		t.Errorf("a job whose VM is not held = %+v; want no hold", got.Notices[0])
	}

	// A JOB WHOSE FAILED VM IS HELD says until when; one whose hold has ended, or another
	// repository's, says nothing of it.
	until := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Second)
	for _, lease := range []string{seen, other.ID} {
		if _, err := a.OpenLeaseHold(t.Context(), lease, "t", until); err != nil {
			t.Fatal(err)
		}
	}
	read := func() api.AlertNotice {
		t.Helper()

		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, httptest.NewRequestWithContext(webauth.WithGrant(t.Context(), g), http.MethodGet,
			"/api/v1/alerts", http.NoBody))
		var got api.AlertsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Notices) != 1 ||
			strings.Contains(rec.Body.String(), other.ID) {
			t.Fatalf("%d %v %s; want acme/api's notice alone", rec.Code, err, rec.Body)
		}

		return got.Notices[0]
	}
	if n := read(); n.HeldUntil != until.Format(time.RFC3339) {
		t.Errorf("a held job's notice = %+v; want held until %s", n, until.Format(time.RFC3339))
	}
	if _, err := a.EndLeaseHold(t.Context(), seen, alloc.HoldEndedByDrain); err != nil {
		t.Fatal(err)
	}
	if n := read(); n.HeldUntil != "" {
		t.Errorf("a notice after its hold ended = %+v; want no hold", n)
	}
}

// A HOLD ON A TIER THAT OFFERS ITS OPERATOR ALONE A TERMINAL IS SAID BY NO NOTICE, nor one of a
// lease no notice names: only a held VM a person may open from a browser is.
func TestOnlyAHoldATerminalOpensInABrowserIsSaid(t *testing.T) {
	t.Parallel()

	now := time.Now()
	a, browser := jobOn(t)
	leases := map[string]string{browser: "ssh"}
	for _, tier := range []string{"attach", "ssh"} {
		l, err := a.Reserve(t.Context(), "t")
		if err != nil {
			t.Fatal(err)
		}
		leases[l.ID] = tier
	}
	var operator, unnamed string
	for lease, tier := range leases {
		if _, err := a.OpenLeaseHold(t.Context(), lease, tier, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		switch {
		case tier == "attach":
			operator = lease
		case lease != browser:
			unnamed = lease
		}
	}
	e := &edgeAlerts{a: a, terminals: map[string]bool{"ssh": true}}

	held, err := e.heldUntil(t.Context(), map[string]bool{browser: true, operator: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := held[browser]; !ok || len(held) != 1 || unnamed == "" {
		t.Errorf("held = %v; want %s's alone, not the operator tier's %s nor %s no notice names", held, browser,
			operator, unnamed)
	}
}
