package config

import (
	"fmt"
	"strings"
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
	// PreApproved names the repositories whose request for a first golden is approved as it is
	// asked, each built with the image and shape its entry names; absent, every request waits for
	// an operator.
	PreApproved []GoldenPreApproval `yaml:"pre_approved,omitempty"`
}

// GoldenPreApproval is one entry of server.workspaces.goldens.pre_approved (#1588): a repository,
// owner/name or every repository of an owner, owner/*, and what a first golden it asks for is
// built with. The network is its declaration's alone, held to server.workspaces.network.
type GoldenPreApproval struct {
	Repository string   `yaml:"repository"`
	Image      string   `yaml:"image"`
	VCPU       int      `yaml:"vcpu"`
	Memory     ByteSize `yaml:"memory"`
}

// maxGoldenPreApprovals bounds pre_approved.
const maxGoldenPreApprovals = 64

// PreApprovalFor is the entry that pre-approves repository's request for a first golden, an
// entry naming it exactly before one naming its owner, compared as GitHub does, without case;
// false for none.
func (w *WorkspacesConfig) PreApprovalFor(repository string) (GoldenPreApproval, bool) {
	if w == nil || w.Goldens == nil {
		return GoldenPreApproval{}, false
	}

	owner, _, ok := SplitRepository(repository)
	if !ok {
		return GoldenPreApproval{}, false
	}

	var wildcard *GoldenPreApproval

	for i := range w.Goldens.PreApproved {
		e := &w.Goldens.PreApproved[i]

		switch {
		case strings.EqualFold(e.Repository, repository):
			return *e, true
		case wildcard == nil && strings.EqualFold(e.Repository, owner+"/*"):
			wildcard = e
		}
	}

	if wildcard != nil {
		return *wildcard, true
	}

	return GoldenPreApproval{}, false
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

// validateWorkspaceGoldens checks server.workspaces.goldens, its pre-approvals held to w's
// golden images and shape.
func validateWorkspaceGoldens(w *WorkspacesConfig) []error {
	if w == nil || w.Goldens == nil {
		return nil
	}

	g := w.Goldens

	var errs []error

	errs = append(errs, validateGoldenPreApprovals(w)...)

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

// validateGoldenPreApprovals holds each pre-approval to a repository's or an owner's name, written
// once, and to an image and a shape server.workspaces allows.
func validateGoldenPreApprovals(w *WorkspacesConfig) []error {
	list := w.Goldens.PreApproved

	var errs []error

	if len(list) > maxGoldenPreApprovals {
		errs = append(errs, fmt.Errorf("server.workspaces.goldens.pre_approved names %d entries, past %d", len(list),
			maxGoldenPreApprovals))
	}

	seen := map[string]bool{}

	for i, e := range list {
		where := fmt.Sprintf("server.workspaces.goldens.pre_approved[%d]", i)

		// ONE OWNER'S EVERY REPOSITORY AT MOST: a star is only the name's, after one owner.
		owner, wildcard := strings.CutSuffix(e.Repository, "/*")

		switch {
		case strings.Contains(owner, "*") || (!wildcard && strings.Contains(e.Repository, "*")):
			errs = append(errs, fmt.Errorf("%s.repository %q pre-approves owner/name, or one owner's every "+
				"repository as owner/*, and no other pattern", where, e.Repository))
		case wildcard:
			if err := checkOrg(where+".repository", owner); err != nil {
				errs = append(errs, err)
			}
		default:
			if err := checkRepository(where+".repository", e.Repository); err != nil {
				errs = append(errs, err)
			}
		}

		if key := strings.ToLower(e.Repository); seen[key] {
			errs = append(errs, fmt.Errorf("%s names %q, which an earlier entry names", where, e.Repository))
		} else {
			seen[key] = true
		}

		if !w.AllowsGoldenImage(e.Image) {
			errs = append(errs, fmt.Errorf("%s.image %q is not in server.workspaces.golden_images", where, e.Image))
		}

		if err := w.FitsGoldenShape(e.VCPU, e.Memory); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
		}
	}

	return errs
}
