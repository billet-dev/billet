package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// printBrowsers says what a control plane that runs browser sessions holds of them, and that one
// that runs no job runs none and one that serves no GitHub serves none (ADR-065), where its tiers
// would otherwise have been: nothing for a deployment that configures no browsers and holds none.
func printBrowsers(ctx context.Context, env cli.Env, a *alloc.Allocator, cfg *config.Config) {
	if cfg.ServesNoGitHub() {
		fmt.Fprintln(env.Stdout, "github    none: this control plane serves no GitHub, and runs applications alone")
	} else if !cfg.Server.RunsJobs() {
		fmt.Fprintln(env.Stdout, "jobs      none: server.jobs is false, so this control plane runs no GitHub Actions job")
	}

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

// browserStatusLine renders the open browser sessions by state and how many applications they
// are of; none open is said only where browsers are configured, and nothing otherwise.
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
	for s, n := range byState {
		states = append(states, fmt.Sprintf("%d %s", n, s))
	}

	sort.Strings(states)

	return fmt.Sprintf("browsers  %d open (%s) for %d application(s); each is released only on its VMM's "+
		"proof", len(open), strings.Join(states, ", "), len(apps))
}
