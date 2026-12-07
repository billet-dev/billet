package app

import (
	"context"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
)

// edgeAlerts is the API's alert rules (#537): the rules this configuration names, each with
// the mute the ledger holds for it, and the ledger's newest notices. A mute of a rule the
// configuration no longer names is not shown, as `billet alerts list` shows none.
type edgeAlerts struct {
	rules []config.AlertRule
	a     *alloc.Allocator
}

func (e *edgeAlerts) Read(ctx context.Context, admit func(string) bool, repos, rows int,
) ([]api.AlertRuleSource, []api.AlertNoticeSource, error) {
	states, recent, err := e.a.ReaderAlerts(ctx, admit, repos, rows)
	if err != nil {
		return nil, nil, err
	}

	muted := make(map[string]alloc.AlertRuleState, len(states))
	for _, s := range states {
		muted[s.Name] = s
	}

	rules := make([]api.AlertRuleSource, 0, len(e.rules))
	for i := range e.rules {
		r := &e.rules[i]
		rules = append(rules, api.AlertRuleSource{Name: r.Name, InARow: r.InARowOrOne(), Cooldown: r.Cooldown,
			MutedUntil: muted[r.Name].MutedUntil,
			Match: api.AlertMatch{Repository: r.Match.Repository, Workflow: r.Match.Workflow, Job: r.Match.Job,
				Step: r.Match.Step, Branch: r.Match.Branch, Tier: r.Match.Tier},
			Conditions: api.AlertConditions{Failed: r.On.Failed, Cancelled: r.On.Cancelled, Disrupted: r.On.Disrupted,
				Stranded: r.On.Stranded, RunningLongerThan: r.On.RunningLongerThan,
				WaitedLongerThan: r.On.WaitedLongerThan}})
	}

	out := make([]api.AlertNoticeSource, 0, len(recent))
	for i := range recent {
		n := &recent[i]
		out = append(out, api.AlertNoticeSource{Rule: n.Rule, Lease: n.LeaseID, Condition: n.Condition, State: n.State,
			Repository: n.Repo, CreatedAt: n.CreatedAt, SettledAt: n.SettledAt})
	}

	return rules, out, nil
}

// alertsOption is the API's reader of the alert rules where the configuration names some.
func alertsOption(cfg *config.Config, a *alloc.Allocator) (api.Option, bool) {
	if cfg.Server == nil || cfg.Server.Alerts == nil {
		return nil, false
	}

	return api.WithAlerts(&edgeAlerts{rules: cfg.Server.Alerts.Rules, a: a}), true
}
