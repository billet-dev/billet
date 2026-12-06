package guestgolden

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsetup"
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
// network and with its own secrets, never a build's. It records running when it begins and what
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
		return failed(guestsetup.ReasonCheckoutUnread, "", commit)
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

	if !spec.Stackless() {
		if reason, step := s.stack(build, spec, checkout); reason != "" {
			return failed(reason, step, commit)
		}
	}

	if len(spec.Build.WarmUp) > 0 {
		if err := s.WarmUp(build, spec.Build.WarmUp, checkout); err != nil {
			if pastBound(build) {
				return failed(guestsetup.ReasonTimedOut, "warm_up", commit)
			}

			return failed(guestsetup.ReasonWarmUpFailed, "warm_up", commit)
		}
	}

	if len(spec.Start.Argv) > 0 {
		start, cancel := context.WithTimeout(ctx, spec.Start.Timeout)
		defer cancel()

		if err := s.Start(start, spec.Start.Argv, checkout); err != nil {
			if pastBound(start) {
				return failed(guestsetup.ReasonTimedOut, "start", commit)
			}

			return failed(guestsetup.ReasonStartFailed, "start", commit)
		}
	}

	return guestsetup.Record{State: guestsetup.StateRan, Commit: commit}
}

// pastBound is whether ctx ended at its deadline: a setup stopped by its guest's shutdown is
// not one that ran past its bound.
func pastBound(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded)
}

// stack brings the declared compose stack up and waits for every declared service to be
// healthy as the declaration judges it, within ctx: the reason and the step when it is not.
// Unlike a golden's build it classes nothing and removes nothing: the stack is the
// workspace's own, every service of it running on.
func (s SetupSteps) stack(ctx context.Context, spec goldenspec.Spec, checkout string) (guestsetup.Reason, string) {
	timedOut := func(why guestsetup.Reason) guestsetup.Reason {
		if pastBound(ctx) {
			return guestsetup.ReasonTimedOut
		}

		return why
	}

	if s.Docker == nil || s.Probe == nil {
		return guestsetup.ReasonStackFailed, ""
	}

	d := s.Docker(spec.Compose, checkout)
	if d == nil {
		return guestsetup.ReasonStackFailed, ""
	}

	if err := d.Start(ctx); err != nil {
		return timedOut(guestsetup.ReasonStackFailed), ""
	}

	if err := d.Up(ctx); err != nil {
		return timedOut(guestsetup.ReasonStackFailed), ""
	}

	steps := StackSteps{Probe: s.Probe, Poll: s.Poll, Now: s.Now}

	// A SERVICE THAT NEVER CAME UP WITHIN THE BOUND IS TIMED OUT THERE, and one whose check
	// says it never will is unhealthy, each named.
	for _, name := range spec.ServiceNames() {
		if why := awaitHealthySince(ctx, spec, []string{name}, time.Time{}, d, steps); why != "" {
			if pastBound(ctx) || (why == guesthold.RefusedTimedOut && ctx.Err() == nil) {
				return guestsetup.ReasonTimedOut, name
			}

			return guestsetup.ReasonStackUnhealthy, name
		}
	}

	return "", ""
}
