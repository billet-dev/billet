package guestgolden

import (
	"context"
	"errors"
	"time"

	"github.com/billet-dev/billet/internal/deadline"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guestclone"
	"github.com/billet-dev/billet/internal/guestsetup"
)

// SetupSteps is what running a workspace's repository's setup does in its guest (#1588),
// each a function so a test runs it without one.
type SetupSteps struct {
	// Cloned is the commit the workspace's clone checked out, or an error when it holds
	// none: a clone refused, pending, or unread.
	Cloned func() (string, error)
	// Declaration is the repository's .billet/golden.yaml at commit, as the commit stores it
	// (guestclone.ReadFile); guestclone.ErrNoFile is a commit that declares none.
	Declaration func(ctx context.Context, commit string) ([]byte, error)
	// Docker is the guest's dockerd and the declared compose project, beneath the checkout.
	Docker func(compose goldenspec.Compose, checkout string) Docker
	// Probe asks one http or tcp check of the guest's loopback once.
	Probe func(ctx context.Context, h goldenspec.Health) bool
	// WarmUp runs the declaration's warm-up in the checkout as the workspace's account, and
	// waits for it.
	WarmUp func(ctx context.Context, argv []string, checkout string) error
	// Start starts the declaration's start.argv in the checkout as the workspace's account,
	// and does not wait for it: what it starts runs on in the workspace.
	Start func(ctx context.Context, argv []string, checkout string) error
	// Write records what became of the setup, the guest's word.
	Write func(guestsetup.Record) error
	// Now and Poll are the clock and how often the stack is looked at; zero is time.Now and
	// stackPoll.
	Now  func() time.Time
	Poll time.Duration
}

func (s SetupSteps) clock() time.Time {
	if s.Now == nil {
		return time.Now()
	}

	return s.Now()
}

// Setup runs a workspace's repository's setup (#1588), in its guest, once its checkout is
// cloned: the declaration read at the cloned commit as the commit stores it and held to every
// rule, then its compose stack brought up and healthy within build.timeout where it declares
// one, its warm-up run within what is left of that bound, and its start.argv started within
// start.timeout. The warm-up and the start run as the workspace's account, and dockerd and
// compose as root as the workspace's own Docker does, every step in the workspace's own
// network, never a build's, with its file secrets in place and no environment secret in its
// environment, as a golden's start has none. It records running when it begins and what
// became of it when it ends, and answers that record. Whatever failed, the workspace is left
// as it is: a setup never stops it.
func Setup(ctx context.Context, checkout string, s SetupSteps) guestsetup.Record {
	began := s.clock()

	rec := s.setup(ctx, checkout, began)
	rec.Seconds = s.clock().Sub(began).Seconds()

	if s.Write != nil {
		_ = s.Write(rec) //nolint:errcheck // nothing reads what could not be written, and nothing waits on it
	}

	return rec
}

func (s SetupSteps) setup(ctx context.Context, checkout string, began time.Time) guestsetup.Record {
	failed := func(reason guestsetup.Reason, step, commit string) guestsetup.Record {
		return guestsetup.Record{State: guestsetup.StateFailed, Reason: reason, Step: step, Commit: commit}
	}

	if s.Cloned == nil || s.Declaration == nil || s.WarmUp == nil || s.Start == nil {
		return failed(guestsetup.ReasonCheckoutUnread, "", "")
	}

	commit, err := s.Cloned()
	if err != nil || !guestclone.IsCanonicalCommit(commit) {
		return failed(guestsetup.ReasonCheckoutUnread, "", "")
	}

	raw, err := s.Declaration(ctx, commit)

	switch {
	case errors.Is(err, guestclone.ErrNoFile):
		return guestsetup.Record{State: guestsetup.StateNoneDeclared, Commit: commit}
	case err != nil:
		return failed(ended(ctx, guestsetup.ReasonCheckoutUnread), "", commit)
	}

	spec, err := goldenspec.Parse(raw)
	if err != nil {
		return failed(guestsetup.ReasonDeclarationRefused, "", commit)
	}

	if s.Write != nil {
		running := guestsetup.Record{State: guestsetup.StateRunning, Commit: commit,
			Seconds: s.clock().Sub(began).Seconds()}
		_ = s.Write(running) //nolint:errcheck // the end's record is what matters, and it is written regardless
	}

	// THE BUILD'S BOUND FOR THE STACK AND THE WARM-UP, as a golden's build of the same
	// declaration has; the start's for the start.
	build, cancel := context.WithTimeout(ctx, spec.Build.Timeout)
	defer cancel()

	var d Docker

	if !spec.Stackless() {
		var reason guestsetup.Reason

		var step string
		if d, reason, step = s.stack(build, spec, checkout); reason != "" {
			return failed(reason, step, commit)
		}
	}

	if len(spec.Build.WarmUp) > 0 {
		if err := s.WarmUp(build, spec.Build.WarmUp, checkout); err != nil {
			return failed(ended(build, guestsetup.ReasonWarmUpFailed), "warm_up", commit)
		}
	}

	if len(spec.Start.Argv) > 0 {
		// THE START STARTS WHAT THE CHECKOUT SERVICES WOULD BE, as a workspace restored from a
		// golden of the same declaration starts it: compose's checkout services, up for the
		// warm-up, are stopped and removed first, so the start never runs on top of them.
		if d != nil {
			steps := StackSteps{Probe: s.Probe, Poll: s.Poll, Now: s.Now}
			if why := removeCheckoutServices(build, spec, d, steps); why != "" {
				return failed(ended(build, guestsetup.ReasonStackFailed), "start", commit)
			}
		}

		start, cancel := context.WithTimeout(ctx, spec.Start.Timeout)
		defer cancel()

		if err := s.Start(start, spec.Start.Argv, checkout); err != nil {
			return failed(ended(start, guestsetup.ReasonStartFailed), "start", commit)
		}
	}

	return guestsetup.Record{State: guestsetup.StateRan, Commit: commit}
}

// ended is why a step failed under ctx: past its bound where ctx ended at its deadline,
// stopped where its guest stopped it (its unit's stop, its guest's shutdown), else why, the
// step's own failure. A stop is never laid on the repository, nor a bound on a stop.
//
// THE BOUND BY ITS DEADLINE'S TIME TOO (#2342): a step that failed at it is in hand before its
// context's timer says so.
func ended(ctx context.Context, why guestsetup.Reason) guestsetup.Reason {
	switch err := deadline.Passed(ctx, time.Now()); {
	case errors.Is(err, context.DeadlineExceeded):
		return guestsetup.ReasonTimedOut
	case errors.Is(err, context.Canceled):
		return guestsetup.ReasonStopped
	}

	return why
}

// stack brings the declared compose stack up and waits for every declared service to be
// healthy as the declaration judges it, within ctx: its dockerd, or the reason and the step
// when it is not. Unlike a golden's build it classes nothing, and removes nothing but, before
// a declared start, the checkout services the start stands in for: the stack is the
// workspace's own, every service of it running on.
func (s SetupSteps) stack(ctx context.Context, spec goldenspec.Spec, checkout string) (Docker, guestsetup.Reason,
	string,
) {
	if s.Docker == nil || s.Probe == nil {
		return nil, guestsetup.ReasonStackFailed, ""
	}

	d := s.Docker(spec.Compose, checkout)
	if d == nil {
		return nil, guestsetup.ReasonStackFailed, ""
	}

	if err := d.Start(ctx); err != nil {
		return nil, ended(ctx, guestsetup.ReasonStackFailed), ""
	}

	if err := d.Up(ctx); err != nil {
		return nil, ended(ctx, guestsetup.ReasonStackFailed), ""
	}

	steps := StackSteps{Probe: s.Probe, Poll: s.Poll, Now: s.Now}

	// A SERVICE THAT NEVER CAME UP WITHIN THE BOUND IS TIMED OUT THERE, and one whose check
	// says it never will is unhealthy, each named.
	for _, name := range spec.ServiceNames() {
		if why := awaitHealthySince(ctx, spec, []string{name}, time.Time{}, d, steps); why != "" {
			return nil, ended(ctx, guestsetup.ReasonStackUnhealthy), name
		}
	}

	return d, "", ""
}
