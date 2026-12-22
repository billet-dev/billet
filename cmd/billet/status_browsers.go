package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// servedLine says, where a control plane's tiers are printed, that one that serves no GitHub
// serves none, or one that runs no job runs none (ADR-065); nothing for one that runs jobs.
func servedLine(cfg *config.Config) string {
	switch {
	case cfg.ServesNoGitHub():
		return "github    none: this control plane serves no GitHub, and runs applications alone"
	case !cfg.Server.RunsJobs():
		return "jobs      none: server.jobs is false, so this control plane runs no GitHub Actions job"
	default:
		return ""
	}
}

// printBrowsers says what a control plane holds of browser sessions: nothing for a deployment
// that configures no browsers and holds none.
func printBrowsers(ctx context.Context, env cli.Env, a *alloc.Allocator, cfg *config.Config) {
	open, err := a.OpenBrowserSessions(ctx)
	if err != nil {
		// COULD-NOT-TELL, said as such, never as none open.
		fmt.Fprintf(env.Stdout, "browsers  unavailable: %v\n", err)

		return
	}

	if line := browserStatusLine(open, cfg.Server.Browsers != nil); line != "" {
		fmt.Fprintln(env.Stdout, line)
	}
}

// openStates are a session's states before its end, in the order a session passes them.
var openStates = []browser.State{browser.StateStarting, browser.StateRunning, browser.StateReleasing}

// browserStatusLine renders the open browser sessions by state, in the order a session passes them,
// and how many applications they are of; none open is said only where browsers are configured,
// and nothing otherwise.
func browserStatusLine(open []browser.Session, configured bool) string {
	if len(open) == 0 {
		if !configured {
			return ""
		}

		return "browsers  none open"
	}

	byState := map[browser.State]int{}
	apps := map[string]struct{}{}

	for i := range open {
		byState[open[i].State]++
		apps[open[i].ApplicationID] = struct{}{}
	}

	states := make([]string, 0, len(byState))

	for _, s := range openStates {
		if n := byState[s]; n > 0 {
			states = append(states, fmt.Sprintf("%d %s", n, s))
			delete(byState, s)
		}
	}

	// A STATE THE LEDGER HOLDS THAT THIS LIST DOES NOT is still counted, after the rest.
	for s, n := range byState {
		states = append(states, fmt.Sprintf("%d %s", n, s))
	}

	return fmt.Sprintf("browsers  %d open (%s) for %d application(s); each is released only on its compute's "+
		"proof", len(open), strings.Join(states, ", "), len(apps))
}
