package config

import (
	"fmt"
	"time"
)

// WorkspaceGoldensConfig is `server.workspaces.goldens` (#1588): whether the control plane
// rebuilds a repository's golden when its default branch changes what the golden was built
// from, as the repository's own `.billet/golden.yaml` opts in to, and how often it may.
type WorkspaceGoldensConfig struct {
	// Rebuild turns rebuilds on; absent, off, and a golden whose declaration opts in is
	// shown as declared and off by policy, its repository never polled.
	Rebuild bool `yaml:"rebuild,omitempty"`
	// Poll is how often each watched repository's default branch is asked for its head, a
	// Go duration of a minute to a day; absent, 5m.
	Poll string `yaml:"poll,omitempty"`
	// MinInterval is the least time between the starts of two rebuilds of one repository, a
	// Go duration up to a week, 0 for none; absent, 1h.
	MinInterval string `yaml:"min_interval,omitempty"`
	// MaxConcurrentBuilds bounds the rebuilds building at once across the deployment, 1 to
	// 16; absent, 1. An operator's own builds are not counted.
	MaxConcurrentBuilds int `yaml:"max_concurrent_builds,omitempty"`
}

// The defaults and bounds of server.workspaces.goldens.
const (
	DefaultGoldenPoll                = 5 * time.Minute
	DefaultGoldenMinInterval         = time.Hour
	DefaultGoldenMaxConcurrentBuilds = 1

	minGoldenPoll                = time.Minute
	maxGoldenPoll                = 24 * time.Hour
	maxGoldenMinInterval         = 7 * 24 * time.Hour
	maxGoldenMaxConcurrentBuilds = 16
)

// GoldenSettings are server.workspaces.goldens with its defaults applied.
type GoldenSettings struct {
	Rebuild             bool
	Poll, MinInterval   time.Duration
	MaxConcurrentBuilds int
}

// GoldenSettings is the goldens' settings in force: the configured ones, or the defaults.
// Validation has refused a value that does not parse.
func (w *WorkspacesConfig) GoldenSettings() GoldenSettings {
	out := GoldenSettings{Poll: DefaultGoldenPoll, MinInterval: DefaultGoldenMinInterval,
		MaxConcurrentBuilds: DefaultGoldenMaxConcurrentBuilds}

	if w == nil || w.Goldens == nil {
		return out
	}

	g := w.Goldens
	out.Rebuild = g.Rebuild

	if d, err := time.ParseDuration(g.Poll); err == nil && g.Poll != "" {
		out.Poll = d
	}

	if d, err := time.ParseDuration(g.MinInterval); err == nil && g.MinInterval != "" {
		out.MinInterval = d
	}

	if g.MaxConcurrentBuilds > 0 {
		out.MaxConcurrentBuilds = g.MaxConcurrentBuilds
	}

	return out
}

// validateWorkspaceGoldens checks server.workspaces.goldens.
func validateWorkspaceGoldens(g *WorkspaceGoldensConfig) []error {
	if g == nil {
		return nil
	}

	var errs []error

	if g.Poll != "" {
		d, err := time.ParseDuration(g.Poll)

		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("server.workspaces.goldens.poll %q is not a Go duration such as 5m",
				g.Poll))
		case d < minGoldenPoll || d > maxGoldenPoll:
			errs = append(errs, fmt.Errorf("server.workspaces.goldens.poll %s is outside a minute to a day", d))
		}
	}

	if g.MinInterval != "" {
		d, err := time.ParseDuration(g.MinInterval)

		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("server.workspaces.goldens.min_interval %q is not a Go duration such "+
				"as 1h", g.MinInterval))
		case d < 0 || d > maxGoldenMinInterval:
			errs = append(errs, fmt.Errorf("server.workspaces.goldens.min_interval %s is outside 0 to a week", d))
		}
	}

	if n := g.MaxConcurrentBuilds; n < 0 || n > maxGoldenMaxConcurrentBuilds {
		errs = append(errs, fmt.Errorf("server.workspaces.goldens.max_concurrent_builds is 1 to %d, got %d; absent "+
			"is 1", maxGoldenMaxConcurrentBuilds, n))
	}

	return errs
}
