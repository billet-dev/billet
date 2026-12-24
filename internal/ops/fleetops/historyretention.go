package fleetops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// usageConfirm is `billet usage confirm`: a usage export's consumer saying it stored
// everything up to a cursor, which is what lets server.job_history_retention delete
// those jobs (#2519).
func usageConfirm(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet usage confirm", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	raw := fs.String("cursor", "", "the cursor of the last record that was stored, with every one before it")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	if *raw == "" || fs.NArg() != 0 {
		return errors.New("usage: billet usage confirm [--config PATH] --cursor CURSOR")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	deployment, err := usageDeploymentOf(cfg, "billet usage confirm", *cfgPath)
	if err != nil {
		return err
	}
	_, db, closeDB, err := ControlPlaneStores(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	cursor, err := proveUsageCursor(ctx, db, deployment, *raw)
	if err != nil {
		return fmt.Errorf("%w; nothing was confirmed", err)
	}
	if err := db.ConfirmUsage(ctx, state.UsageConfirmed{
		Sequence: cursor.sequence, LeaseID: cursor.lease, Mark: cursor.mark, ConfirmedAt: time.Now(),
	}); err != nil {
		return err
	}
	fmt.Fprintf(env.Stdout, "confirmed: every usage record up to %d is stored elsewhere\n", cursor.sequence)

	return nil
}

// retentionPreview is `billet jobs retention --json`.
type retentionPreview struct {
	Schema    int    `json:"schema"`
	Retention string `json:"retention"`
	Exported  bool   `json:"exported"`
	// Set says the retention is the configuration's, and not one --older-than tried.
	Set    bool   `json:"set"`
	Before string `json:"before"`
	// Hold is why nothing may go at all, empty when jobs may.
	Hold        string `json:"hold"`
	ConfirmedAt string `json:"confirmed_at"`
	OldEnough   int64  `json:"old_enough"`
	Unconfirmed int64  `json:"unconfirmed"`
	Deletable   int64  `json:"deletable"`
	Oldest      string `json:"oldest"`
	Newest      string `json:"newest"`
	// Deleted is what the retention has deleted so far.
	Deleted int64 `json:"deleted"`
	// CodeBuildHeld is why a CodeBuild job may be kept past its age.
	CodeBuildHeld string `json:"codebuild_held"`
}

// cmdJobsRetention is `billet jobs retention`: what server.job_history_retention would
// delete now, or one not set yet would. It deletes nothing.
func cmdJobsRetention(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet jobs retention", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	older := fs.Duration("older-than", 0, "try this retention, in hours, rather than the configured one")
	exported := fs.Bool("exported", false, "with --older-than: count only jobs whose usage export is confirmed")
	asJSON := fs.Bool("json", false, "print one JSON object")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: billet jobs retention [--config PATH] [--older-than 2160h [--exported]] [--json]")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	policy, err := cfg.Server.JobHistory()
	if err != nil {
		return err
	}
	set := *older == 0
	switch {
	case !set:
		policy = config.JobHistoryPolicy{Retention: *older, Exported: *exported}
	case *exported:
		return errors.New("billet jobs retention: --exported goes with --older-than; the configured retention " +
			"says it in server.job_history_exported")
	case policy.Retention == 0:
		return errors.New("billet jobs retention: server.job_history_retention is not set, so no job is ever " +
			"deleted; give --older-than 2160h to see what 90 days would delete")
	}
	if policy.Retention < config.MinJobHistoryRetention {
		return fmt.Errorf("billet jobs retention: %s is shorter than the least a retention may be, %s",
			RetentionDays(policy.Retention), RetentionDays(config.MinJobHistoryRetention))
	}

	a, db, closeDB, err := ControlPlaneStores(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	limits, err := a.JobHistoryLimits(ctx, policy)
	if err != nil {
		return err
	}
	preview, err := a.PreviewJobHistory(ctx, limits)
	if err != nil {
		return err
	}
	trims, err := db.JobHistoryTrims(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(retentionPreview{Schema: 1, Retention: policy.Retention.String(),
			Exported: policy.Exported, Set: set, Before: retentionTime(limits.Before), Hold: string(limits.Hold),
			ConfirmedAt: retentionTime(limits.Confirmed.ConfirmedAt), OldEnough: preview.Aged,
			Unconfirmed: preview.Unconfirmed, Deletable: preview.Jobs, Oldest: retentionTime(preview.Oldest),
			Newest: retentionTime(preview.Newest), Deleted: trims.Jobs,
			CodeBuildHeld: limits.CodeBuildHeld,
		}); err != nil {
			return fmt.Errorf("write the retention's preview: %w", err)
		}

		return nil
	}

	printRetention(env, policy, set, preview, trims)

	return nil
}

func retentionTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

func printRetention(env cli.Env, policy config.JobHistoryPolicy, set bool, p alloc.JobHistoryPreview,
	trims state.JobHistoryTrims,
) {
	whose := "server.job_history_retention"
	if !set {
		whose = "a retention of"
	}
	fmt.Fprintf(env.Stdout, "%s %s: jobs that finished before %s\n", whose, RetentionDays(policy.Retention),
		p.Limits.Before.UTC().Format(time.DateOnly))
	fmt.Fprintf(env.Stdout, "  old enough    %d\n", p.Aged)
	if policy.Exported {
		fmt.Fprintf(env.Stdout, "  unconfirmed   %d, whose usage no export is confirmed to hold\n", p.Unconfirmed)
	}
	switch p.Limits.Hold {
	case alloc.HoldUsageUnconfirmed:
		fmt.Fprintln(env.Stdout, "  would delete  0: no usage export was ever confirmed (`billet usage confirm`)")
	case alloc.HoldUsageStale:
		fmt.Fprintf(env.Stdout, "  would delete  0: the last usage export was confirmed on %s, over %s ago\n",
			p.Limits.Confirmed.ConfirmedAt.UTC().Format(time.DateOnly), RetentionDays(alloc.UsageConfirmedFor))
	default:
		fmt.Fprintf(env.Stdout, "  would delete  %d", p.Jobs)
		if p.Jobs > 0 {
			fmt.Fprintf(env.Stdout, ", finished %s to %s", p.Oldest.UTC().Format(time.DateOnly),
				p.Newest.UTC().Format(time.DateOnly))
		}
		fmt.Fprintln(env.Stdout)
		if kept := p.Aged - p.Unconfirmed - p.Jobs; kept > 0 {
			fmt.Fprintf(env.Stdout, "  would keep    %d, which something still needs\n", kept)
		}
		if p.Limits.CodeBuildHeld != "" {
			fmt.Fprintf(env.Stdout, "  CodeBuild     jobs may be kept longer: %s\n", p.Limits.CodeBuildHeld)
		}
	}
	if policy.Exported && p.Limits.Hold == "" {
		fmt.Fprintln(env.Stdout, "  The last confirmed record itself is kept, so an export can go on from it.")
	}
	if trims.Jobs > 0 {
		fmt.Fprintf(env.Stdout, "  deleted       %d so far, the last on %s\n", trims.Jobs,
			trims.LastAt.UTC().Format(time.DateOnly))
	}
}

// RetentionDays words a retention in days, or as a duration where it is not whole ones.
func RetentionDays(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", d/(24*time.Hour))
	}

	return d.String()
}

// notKept answers a job no record was found of. billet cannot know that it existed: it
// says how far back this deployment's records go.
func notKept(cfgPath string, err error) error {
	cfg, loadErr := config.Load(cfgPath)
	if loadErr != nil {
		return err
	}
	policy, policyErr := cfg.Server.JobHistory()
	if policyErr != nil || policy.Retention == 0 {
		return err
	}

	return fmt.Errorf("%w; it is not in the history this deployment keeps (%s)", err, RetentionDays(policy.Retention))
}
