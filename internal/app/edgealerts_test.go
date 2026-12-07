package app

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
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

	rules, notices, err := (&edgeAlerts{rules: cfg.Server.Alerts.Rules, a: a}).Read(t.Context(), 10)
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
	if s.Name != "slow" || !s.MutedUntil.IsZero() || s.Conditions.RunningLongerThan != "2h" {
		t.Errorf("slow = %+v", s)
	}
}
