package host

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/ops/fleetops"
)

// reportJobHistory says how long job records are kept, where a retention is set, and
// that nothing is deleted while a usage export goes unconfirmed (#2519): the ledger
// then grows as if no retention were set, which nothing else would say. ADVISORY: a
// control plane runs either way.
func reportJobHistory(ctx context.Context, env cli.Env, cfg *config.Config, a *alloc.Allocator) {
	policy, err := cfg.Server.JobHistory()
	if err != nil || policy.Retention == 0 {
		return
	}
	limits, err := a.JobHistoryLimits(ctx, policy)
	if err != nil {
		fmt.Fprintf(env.Stdout, "history  could not read what the job history's retention may delete: %v\n", err)

		return
	}

	writeJobHistory(env.Stdout, policy.Retention, limits)
}

func writeJobHistory(w io.Writer, retention time.Duration, limits alloc.JobHistoryLimits) {
	kept := fleetops.RetentionDays(retention)
	switch limits.Hold {
	case alloc.HoldUsageUnconfirmed:
		fmt.Fprintf(w, "history  WARN jobs are kept for %s, but no usage export was ever confirmed, so none "+
			"is deleted; run `billet usage confirm --cursor <the last record stored>` after each export\n", kept)
	case alloc.HoldUsageStale:
		fmt.Fprintf(w, "history  WARN jobs are kept for %s, but the last usage export was confirmed on %s, "+
			"over %s ago, so none is deleted; run `billet usage confirm` after each export\n", kept,
			limits.Confirmed.ConfirmedAt.UTC().Format(time.DateOnly), fleetops.RetentionDays(alloc.UsageConfirmedFor))
	default:
		fmt.Fprintf(w, "history  jobs are kept for %s after they finish\n", kept)
	}
	if limits.CodeBuildHeld != "" {
		fmt.Fprintf(w, "history  WARN CodeBuild jobs may be kept longer, until every path runners' registrations are "+
			"staged under is swept: %s\n", limits.CodeBuildHeld)
	}
}
