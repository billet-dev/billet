package app

import (
	"context"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
)

// edgeAlerts is the API's alert rules (#537): the rules this configuration names, each with
// the mute the ledger holds for it, and the ledger's newest notices. A mute of a rule the
// configuration no longer names is not shown, as `billet alerts list` shows none.
type edgeAlerts struct {
	rules []config.AlertRule
	a     *alloc.Allocator
	// terminals are the tiers whose VMs open a terminal in a browser (debug.ssh): a hold on
	// another is the operator's `billet jobs attach`'s, and no notice says it.
	terminals map[string]bool
}

func (e *edgeAlerts) Read(ctx context.Context, admit func(alloc.JobRepository) bool, notices int,
) ([]api.AlertRuleSource, []api.AlertNoticeSource, error) {
	states, recent, err := e.a.ReaderAlerts(ctx, admit, notices)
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

	leases := make(map[string]bool, len(recent))
	for i := range recent {
		leases[recent[i].LeaseID] = true
	}

	held, err := e.heldUntil(ctx, leases)
	if err != nil {
		return nil, nil, err
	}

	out := make([]api.AlertNoticeSource, 0, len(recent))
	for i := range recent {
		n := &recent[i]
		out = append(out, api.AlertNoticeSource{Rule: n.Rule, Lease: n.LeaseID, Condition: n.Condition, State: n.State,
			Repository: n.Repo, Admission: n.Admission, CreatedAt: n.CreatedAt, SettledAt: n.SettledAt,
			HeldUntil: held[n.LeaseID]})
	}

	return rules, out, nil
}

// heldUntil is when the hold of each of leases' failed VMs ends, for those held now, as `billet
// status` lists them (alloc.LiveLeaseHolds). A READ THAT FAILED FAILS THE ALERTS, since a hold
// left out would read as none.
func (e *edgeAlerts) heldUntil(ctx context.Context, leases map[string]bool) (map[string]time.Time, error) {
	holds, err := e.a.LiveLeaseHolds(ctx)
	if err != nil {
		return nil, err
	}

	out := map[string]time.Time{}
	for _, h := range holds {
		if leases[h.LeaseID] && e.terminals[h.Tier] {
			out[h.LeaseID] = h.Until
		}
	}

	return out, nil
}

// alertsOption is the API's reader of the alert rules where the configuration names some.
func alertsOption(cfg *config.Config, a *alloc.Allocator) (api.Option, bool) {
	if cfg.Server == nil || cfg.Server.Alerts == nil {
		return nil, false
	}

	terminals := map[string]bool{}
	for i := range cfg.Tiers {
		if cfg.Tiers[i].SSHAttachable() {
			terminals[cfg.Tiers[i].Label] = true
		}
	}

	return api.WithAlerts(&edgeAlerts{rules: cfg.Server.Alerts.Rules, a: a, terminals: terminals}), true
}
