package main

import (
	"context"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// printIdleMissed says what a deployment that stops its host when idle missed for it (#2256):
// nothing for one that configures no wake.
func printIdleMissed(ctx context.Context, env cli.Env, a *alloc.Allocator, cfg *config.Config) {
	if cfg.Server.IdleStop == nil || cfg.Server.IdleStop.Wake == nil {
		return
	}

	report, err := a.IdleMissedReport(ctx)
	if err != nil {
		// COULD-NOT-TELL, said as such, never as nothing missed.
		fmt.Fprintf(env.Stdout, "idle stop unavailable: %v\n", err)

		return
	}

	for _, line := range idleMissedLines(&report, cfg.Server.IdleStop.Wake.DeadLetter != "") {
		fmt.Fprintln(env.Stdout, line)
	}
}

// idleMissedLines renders the wakes that failed and the keep-alive slots found overdue, and what
// is not known of either; queued says failed wakes land in a queue at all.
func idleMissedLines(r *alloc.IdleMissedReport, queued bool) []string {
	var (
		wakes, slots int64
		lastWake     alloc.IdleMissed
	)

	for _, m := range r.Missed {
		switch m.Kind {
		case alloc.IdleMissedWake:
			// THE NEWEST FOUND IS FIRST.
			if wakes == 0 {
				lastWake = m
			}

			wakes += m.Missed
		case alloc.IdleMissedKeepAlive:
			slots += m.Missed
		}
	}

	var lines []string

	switch {
	case wakes > 0:
		line := fmt.Sprintf("idle stop %d scheduled wake(s) could not start this host in the last 30 days; the last "+
			"found %s", wakes, lastWake.FoundAt.UTC().Format(time.RFC3339))
		if !lastWake.DueAt.IsZero() {
			line += ", due " + lastWake.DueAt.UTC().Format(time.RFC3339)
		}

		if lastWake.ErrorCode != "" {
			line += " (" + lastWake.ErrorCode + ")"
		}

		lines = append(lines, line)
	case queued && !r.QueueRead.IsZero() && r.QueueFailed.IsZero():
		lines = append(lines, "idle stop no scheduled wake is known to have failed in the last 30 days")
	}

	switch {
	case !queued:
		lines = append(lines, "idle stop a scheduled wake that fails is recorded nowhere: "+
			"server.idle_stop.wake.dead_letter is not set")
	case !r.QueueFailed.IsZero():
		line := "idle stop could not read the queue failed wakes land in at " +
			r.QueueFailed.UTC().Format(time.RFC3339) + ", so one may be unsaid"
		if !r.QueueRead.IsZero() {
			line += "; it was last read at " + r.QueueRead.UTC().Format(time.RFC3339)
		}

		lines = append(lines, line)
	case r.QueueRead.IsZero():
		lines = append(lines, "idle stop the queue failed wakes land in has not been read yet")
	}

	if slots > 0 {
		lines = append(lines, fmt.Sprintf("idle stop %d keep-alive slot(s) were found overdue as the control plane "+
			"started, in the last 30 days", slots))
	}

	return lines
}
