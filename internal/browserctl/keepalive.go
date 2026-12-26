package browserctl

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"net/url"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// ErrKeepAliveNotConfigured is a keep-alive asked of a control plane whose
// server.browsers.contexts.keep_alive is absent.
var ErrKeepAliveNotConfigured = errors.New("browserctl: this control plane keeps no browser context alive " +
	"(server.browsers.contexts.keep_alive is not configured)")

// keepAliveSettings is the keep-alive in force, and whether one is configured.
func (r *Requests) keepAliveSettings() (config.KeepAliveSettings, bool) {
	if r.cfg == nil || r.cfg.Contexts == nil || r.cfg.Contexts.KeepAlive == nil {
		return config.KeepAliveSettings{}, false
	}

	return r.cfg.Contexts.KeepAlive.Settings(), true
}

// KeepAliveRequest is a keep-alive as an application asks it (#1032).
type KeepAliveRequest struct {
	ApplicationID, ContextID string
	Every                    time.Duration
	Probe                    browser.KeepAliveProbe
	By                       string
}

// SetKeepAlive records a context's keep-alive: its interval within the configured bounds,
// its probe held to the probe's grammar and to https, and its first slot one interval from
// now, spread across the window so keep-alives set together do not start together.
func (r *Requests) SetKeepAlive(ctx context.Context, req KeepAliveRequest) (browser.KeepAlive, error) {
	set, ok := r.keepAliveSettings()
	if !ok {
		return browser.KeepAlive{}, ErrKeepAliveNotConfigured
	}

	if req.Every < set.MinEvery || req.Every > set.MaxEvery {
		return browser.KeepAlive{}, fmt.Errorf("%w: an interval of %s is outside %s to %s, "+
			"server.browsers.contexts.keep_alive's min_every and max_every", alloc.ErrKeepAliveRefused, req.Every,
			set.MinEvery, set.MaxEvery)
	}

	if err := CheckKeepAliveProbe(req.Probe, set.ProbeTimeout); err != nil {
		return browser.KeepAlive{}, err
	}

	return r.alloc.SetKeepAlive(ctx, alloc.KeepAliveSet{
		ApplicationID: req.ApplicationID, ContextID: req.ContextID, Every: req.Every, Probe: req.Probe,
		NextAt: r.nextSlot(req.ContextID, r.now(), req.Every, set.Window), By: req.By,
	})
}

// CheckKeepAliveProbe holds an application's probe to the probe's grammar (which the plane,
// the node and the engine hold it to again) and to https alone: the engine's http is for a
// page on its own loopback, never an application's. A refusal names the part refused and
// never quotes it.
func CheckKeepAliveProbe(p browser.KeepAliveProbe, within time.Duration) error {
	if err := guestbrowser.CheckProbe(guestbrowser.Probe{URL: p.URL, SignedIn: p.SignedIn, SignedOut: p.SignedOut,
		Within: within}); err != nil {
		return fmt.Errorf("%w: %w", alloc.ErrKeepAliveRefused, err)
	}

	if u, err := url.Parse(p.URL); err != nil || u.Scheme != "https" {
		return fmt.Errorf("%w: a keep-alive's probe URL is an https one", alloc.ErrKeepAliveRefused)
	}

	return nil
}

// ClearKeepAlive stops keeping an application's context alive.
func (r *Requests) ClearKeepAlive(ctx context.Context, applicationID, contextID string) error {
	return r.alloc.ClearKeepAlive(ctx, applicationID, contextID)
}

// KeepAliveOf is an application's context's keep-alive and its newest run, nil for none.
func (r *Requests) KeepAliveOf(ctx context.Context, applicationID, contextID string) (browser.KeepAlive,
	*browser.KeepAliveRun, error,
) {
	return r.alloc.KeepAliveOf(ctx, applicationID, contextID)
}

// nextSlot is a context's next keep-alive slot counted from after: an interval on, spread across
// the window, or, where slots are shared (WithSharedSlots), its first shared slot past after.
func (r *Requests) nextSlot(contextID string, after time.Time, every, window time.Duration) time.Time {
	if r.shareSlots <= 0 {
		return after.Add(every + jitter(window))
	}

	return sharedSlot(contextID, after, every, r.shareSlots)
}

// sharedSlot is the first time past after that is a whole number of intervals since the Unix
// epoch, and the context's own offset below within on. Contexts on one interval, or on ones that
// divide each other, so come due within within of each other whenever they were set, and a host
// woken for one is up for the rest. The offset is the context's for good, drawn from its id, so
// slots stay apart without drifting. A slot is never more than an interval past after and may be
// much less: a keep-alive run early costs a run, and one run late may cost the sign-in.
func sharedSlot(contextID string, after time.Time, every, within time.Duration) time.Time {
	h := fnv.New64a()
	_, _ = h.Write([]byte(contextID))

	// IN WHOLE SECONDS, as intervals and stored slots are: a nanosecond count of the clock and a long
	// interval together pass what an int64 holds.
	offset, interval := int64(h.Sum64()%uint64(max(within/time.Second, 1))), int64(every/time.Second)
	past := ((after.Unix()-offset)%interval + interval) % interval

	return time.Unix(after.Unix()-past+interval, 0).UTC()
}

// jitter is a duration drawn evenly from [0, window): it spreads slots, and decides
// nothing else.
func jitter(window time.Duration) time.Duration {
	if window <= 0 {
		return 0
	}

	return rand.N(window) //nolint:gosec // a slot's spread, never a secret
}

// keepAlivesAPass bounds the slots one pass fires. sharedSlotsAPass is its bound where contexts
// share a wake: a slot waiting its turn stays at the head of the due ones, so a pass has to reach
// past every such slot, or one application at its quota holds up another's contexts. Only a
// deployment of one host whose ledger is a file of its own shares them.
const (
	keepAlivesAPass  = 16
	sharedSlotsAPass = 512
)

// turnWait is how long a slot due on a shared wake waits in its place for room or a quota, from when
// either first refused it, before it is skipped and tried again after its back-off as any crowded slot is.
const turnWait = time.Hour

// waitsItsTurn says a due slot nothing could run now stays due, where contexts share a wake
// (WithSharedSlots): one wake makes them all due at once, more than its host may have room for, so
// they run in turn, the most overdue first, and a due slot is what keeps the host up until the last
// of them has started. It is for room or a quota others give back, never for want of a golden; and
// for the slot's first try alone, since one that has waited and been skipped may be one no host
// ever has room for, which must not hold the host up for good.
func (c *Controller) waitsItsTurn(k browser.KeepAlive, reason browser.RunReason, err error) bool {
	if c.shareSlots <= 0 || k.Attempts > 0 || errors.Is(err, ErrNoGolden) ||
		(reason != browser.RunNoCapacity && reason != browser.RunQuota) {
		return false
	}

	// FROM ITS FIRST REFUSAL, which is recorded: a control plane begun since, or the same keep-alive set
	// again, starts no other hour, and one the deployment's cap or a stopped host held first loses none.
	// ONE THE CLOCK HAS SINCE BEEN SET BACK FROM has had it, rather than wait for the clock to catch up.
	waited := c.now().Sub(k.RefusedAt)

	return k.RefusedAt.IsZero() || (waited >= 0 && waited < turnWait)
}

// fireKeepAlives fires the keep-alives that are due, at most a pass's bound of them, and
// answers what it could not read or record; a slot left due is asked again next pass.
func (c *Controller) fireKeepAlives(ctx context.Context) error {
	set, ok := c.keepAliveSettings()
	if !ok {
		return nil
	}

	limit := keepAlivesAPass
	if c.shareSlots > 0 {
		limit = sharedSlotsAPass
	}

	due, err := c.alloc.DueKeepAlives(ctx, c.now(), limit)
	if err != nil {
		return err
	}

	var errs []error

	for i := range due {
		err := c.fire(ctx, due[i], set)

		// A FULL WINDOW IS FULL FOR EVERY ONE: the rest wait for the next pass.
		if errors.Is(err, alloc.ErrKeepAliveWindowFull) {
			break
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("context %s: %w", due[i].ContextID, err))
		}
	}

	return errors.Join(errs...)
}

// fire fires one keep-alive's slot: a persisting session of its context, chosen as any of
// its sessions is and recorded by FireKeepAlive with its run, inside the deployment's
// window and its cap. A slot nothing can run is skipped, recorded with why, and the next
// counted from it; one a moment's answer kept (the window full, the context or a golden
// moved) is left due for the next pass.
func (c *Controller) fire(ctx context.Context, k browser.KeepAlive, set config.KeepAliveSettings) error {
	// THE NEXT SLOT FROM THIS ONE, or from now for a slot long overdue (a control plane that
	// was down), so one firing never leaves a backlog of slots due at once.
	next := c.nextSlot(k.ContextID, k.NextAt, k.Every, set.Window)
	if now := c.now(); !next.After(now) {
		next = c.nextSlot(k.ContextID, now, k.Every, set.Window)
	}

	view, err := c.alloc.BrowserContextOf(ctx, k.ApplicationID, k.ContextID)

	switch {
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		// ITS CONTEXT'S DELETION REMOVES ITS KEEP-ALIVE, in the same transaction.
		return nil
	case err != nil:
		return err
	}

	// A KEEP-ALIVE'S SESSION IS BILLET'S: no key, never interactive, never idle before its
	// probe, and ended by its own lifetime however its run went.
	req := StartRequest{ApplicationID: k.ApplicationID, ContextID: k.ContextID, Persist: true}

	s, err := c.contextStartOnce(ctx, req, view.Context, set.Lifetime, set.Lifetime, c.cfg.Timeouts().Start,
		func(ctx context.Context, base alloc.BrowserSessionRequest) (browser.Session, error) {
			s, _, err := c.alloc.FireKeepAlive(ctx, alloc.KeepAliveFire{ContextID: k.ContextID, Epoch: k.Epoch,
				Slot: k.NextAt, Session: base, Window: set.Window, Cap: set.MaxPerWindow, Next: next})

			return s, err
		})
	if err == nil {
		c.log.Info("a browser context's keep-alive started its session", "context", k.ContextID, "session", s.ID)

		return nil
	}

	// A MOMENT'S ANSWER IS ASKED AGAIN NEXT PASS, before any reason to skip is read: a golden
	// retired under the firing is joined to no capacity, and is no reason to lose a slot.
	switch {
	case errors.Is(err, alloc.ErrKeepAliveMoved):
		return nil
	case errors.Is(err, alloc.ErrKeepAliveWindowFull):
		return err
	case errors.Is(err, alloc.ErrFenced), errors.Is(err, alloc.ErrGoldenRetired), errors.Is(err, alloc.ErrAdmissionSealed):
		// A DEPLOYMENT THAT ADMITS NOTHING NOW (sealed for a drain or a retirement) is no
		// reason to lose the slot either.
		c.log.Debug("a browser context's keep-alive waits for its next pass", "context", k.ContextID, "error", err)

		return nil
	}

	reason := skipReason(err)
	if c.waitsItsTurn(k, reason, err) {
		c.log.Debug("a browser context's keep-alive waits its turn", "context", k.ContextID, "reason", reason)

		if !k.RefusedAt.IsZero() {
			return nil
		}

		return c.alloc.RefuseKeepAliveSlot(ctx, k.ContextID, k.NextAt)
	}

	switch reason {
	case browser.RunNoCapacity, browser.RunQuota:
		// ROOM OR A QUOTA COMES BACK SOONER THAN AN INTERVAL: the slot is tried again after
		// the keep-alive's back-off, so a context near the end of its sign-in is not left a
		// whole interval for a moment's crowding.
		retry := browser.RetryAfter(k.Attempts, k.Every)
		next = c.now().Add(min(retry+jitter(min(set.Window, retry)/4), k.Every))
	case "":
		// ANY OTHER ANSWER is not run this slot, and tried again after the keep-alive's own
		// back-off rather than next pass, so a context that cannot start never holds the head
		// of the due list from every other keep-alive.
		c.log.Warn("a browser context's keep-alive could not start its session; it tries again later",
			"context", k.ContextID, "error", err)

		reason, next = browser.RunNotRun, c.now().Add(browser.RetryAfter(k.Attempts, k.Every))
	}

	c.log.Info("a browser context's keep-alive skipped its slot", "context", k.ContextID, "reason", reason)

	if err := c.alloc.SkipKeepAliveSlot(ctx, k.ContextID, k.Epoch, k.NextAt, reason, next); err != nil &&
		!errors.Is(err, alloc.ErrKeepAliveMoved) {
		return err
	}

	return nil
}

// skipReason is the reason a slot is skipped for an answer no asking again this slot
// changes, or empty for one a later pass may find otherwise.
func skipReason(err error) browser.RunReason {
	if skip, ok := errors.AsType[*alloc.KeepAliveSkip](err); ok && skip != nil {
		return skip.Reason
	}

	switch {
	case errors.Is(err, alloc.ErrContextLocked), errors.Is(err, alloc.ErrContextNotReady):
		return browser.RunLocked
	case errors.Is(err, alloc.ErrAllowedHostsNotEnforced), errors.Is(err, alloc.ErrSessionTooLong),
		errors.Is(err, ErrNoGoldenFits),
		errors.Is(err, alloc.ErrGoldenStale) && !errors.Is(err, alloc.ErrNoCapacity):
		// A LIST NO HOST ENFORCES (#1031), a lifetime no host that could run it lets a session live
		// (ADR-057), every golden no host can restore any more (#1678), or every golden refusing for
		// one of those, mixed (#1726), is no room a moment brings back: not run. One stale golden
		// beside one wanting room is no room.
		return ""
	case errors.Is(err, alloc.ErrNoCapacity), errors.Is(err, ErrNoGolden):
		return browser.RunNoCapacity
	}

	if exceeded, ok := errors.AsType[*application.Exceeded](err); ok && exceeded != nil {
		return browser.RunQuota
	}

	return ""
}

// probeSlack is how long past a probe's bound its asking waits for the node's answer, and
// probeDispatch how long past it a node may still take it: the plane runs a probe with what
// is left of its bound when taken, and refuses one left with less than the engine's least.
const (
	probeSlack    = 30 * time.Second
	probeDispatch = 30 * time.Second
)

// keepAliveStep carries a running keep-alive session one step: its probe asked once and its
// answer recorded, then its release. A probe that cannot be asked is asked again until twice
// its bound has passed since the session started, after which the session is released and
// its run ends unknown (not_run).
func (c *Controller) keepAliveStep(ctx context.Context, s browser.Session, cmp workspace.Compute) error {
	run, err := c.alloc.KeepAliveRun(ctx, s.KeepAliveRun)
	if err != nil {
		return err
	}

	if run.Answer == "" {
		if set, ok := c.keepAliveSettings(); ok {
			if err := c.probe(ctx, s, cmp, run, set); err != nil {
				if c.now().Before(s.StartedAt.Add(2 * set.ProbeTimeout)) {
					return err
				}

				c.log.Warn("a keep-alive session's probe could not be asked within its bound; it is released",
					"session", s.ID, "context", s.ContextID, "error", err)
			}
		}
	}

	if err := c.alloc.RequestBrowserRelease(ctx, s.ID, browser.ReleaseKeepAlive, controllerName); err != nil {
		return err
	}

	c.wake()

	return nil
}

// probe asks a keep-alive session's engine whether its context is signed in, within the
// configured bound, and records the answer; a keep-alive cleared meanwhile is probed for
// nothing.
func (c *Controller) probe(ctx context.Context, s browser.Session, cmp workspace.Compute, run browser.KeepAliveRun,
	set config.KeepAliveSettings,
) error {
	k, _, err := c.alloc.KeepAliveOf(ctx, s.ApplicationID, s.ContextID)

	switch {
	case errors.Is(err, alloc.ErrKeepAliveNotFound), errors.Is(err, alloc.ErrBrowserContextNotFound):
		return nil
	case err != nil:
		return err
	case k.Settings != run.Settings:
		// SET AGAIN SINCE THIS RUN FIRED: its probe would be the new settings' on a session
		// the old ones started, and its answer would count for neither. It is released
		// unasked and saves nothing; the new settings' first slot asks.
		return nil
	}

	bounded, cancel := context.WithTimeout(ctx, set.ProbeTimeout+probeDispatch+probeSlack)
	defer cancel()

	res, _, err := c.computes.Ask(bounded, cmp.Node, nodeapi.CommandBrowserProbe,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider, Browser: &nodeapi.BrowserStart{
			Session: s.ID, Launch: s.Launch, Probe: &nodeapi.BrowserProbe{URL: k.Probe.URL, SignedIn: k.Probe.SignedIn,
				SignedOut: k.Probe.SignedOut, Within: set.ProbeTimeout.Milliseconds()},
		}},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionBrowserProbe,
			ProbeBy: c.now().Add(set.ProbeTimeout + probeDispatch)})
	if err != nil || !res.OK {
		return workspacectl.ResultErr(res, err)
	}

	answer, reason, err := probedOf(res.Workspace)
	if err != nil {
		return fmt.Errorf("the probe of session %s: %w", s.ID, err)
	}

	raised, err := c.alloc.RecordKeepAliveProbe(ctx, run.ID, answer, reason)
	if err != nil {
		return err
	}

	c.log.Info("a keep-alive session's probe answered", "session", s.ID, "context", s.ContextID, "answer", answer,
		"reason", reason, "needs_sign_in", raised)

	return nil
}

// probedOf reads a probe's answer strictly: signed_in or signed_out with no reason, or
// unknown with one of the probe's own reasons. Anything else is no answer.
func probedOf(res *nodeapi.WorkspaceResult) (browser.SignIn, browser.RunReason, error) {
	if res == nil || res.Probed == nil {
		return "", "", errors.New("it answered no probe")
	}

	answer, reason := browser.SignIn(res.Probed.Answer), browser.RunReason(res.Probed.Reason)

	switch answer {
	case browser.SignInSignedIn, browser.SignInSignedOut:
		if reason == "" {
			return answer, "", nil
		}
	case browser.SignInUnknown:
		switch reason {
		case browser.RunNeither, browser.RunBoth, browser.RunNotLoaded, browser.RunNavigationFailed,
			browser.RunInvalidSelector, browser.RunNotOffered:
			return answer, reason, nil
		}
	}

	return "", "", errors.New("its answer is not one a probe gives")
}

// keepAliveSaves answers whether a keep-alive session saves its profile: only once its probe
// proved it signed in (#1032). Anything else (signed out, unknown, never answered) keeps the
// READY version it started from, which a save of a signed-out profile would replace.
func (c *Controller) keepAliveSaves(ctx context.Context, s browser.Session) (bool, error) {
	run, err := c.alloc.KeepAliveRun(ctx, s.KeepAliveRun)
	if err != nil {
		return false, err
	}

	return run.Answer == browser.SignInSignedIn, nil
}
