package fleetops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// exitHostHoldsWork is `billet drain --node --wait`'s answer for a host cordoned, its leases
// gone, and still holding workspaces, goldens or browser sessions: not drained, and not one
// waiting would end, since only an explicit request ends one (#1673).
const exitHostHoldsWork = 3

// drainNode cordons one host (#1673) and, with wait, waits until it is drained: no lease
// left on it, and the host's own proof that it runs nothing, a run of empty answers to
// the plane's inventory spanning the absence grace (alloc.RecordCordonClearance). The
// ledger's word alone is never drained, and could-not-tell (a host not in contact, too old
// to be asked, or not yet proved) is never 0. It stops nothing and ends nothing running. A
// host still holding a workspace compute is named and never called drained. A session whose
// save was already asked for is waited for (#2557), no longer than its save may take: it ends
// by itself, and a host taken down before it does loses its sign-in.
func drainNode(ctx context.Context, env cli.Env, cfgPath, node string, wait bool, timeout time.Duration) error {
	db, cfg, err := OpenLedgerForAdmission(ctx, cfgPath)
	if err != nil {
		return err
	}

	defer db.Close()

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		return fmt.Errorf("capacity allocator: %w", err)
	}

	// A CORDON ASKED AGAIN KEEPS THE FIRST, and says whose it is, as the write answers it.
	cordon, err := a.Cordon(ctx, node, Actor(env))
	if err != nil {
		return err
	}

	if cordon.Already {
		fmt.Fprintf(env.Stdout, "%s was already cordoned by %s at %s; that cordon stands, and whoever took it "+
			"lifts it, which a host role's converge does when its operation is done: to keep the host out "+
			"after that, cordon it again once it is resumed. Nothing running on it was stopped.\n", node,
			cordon.Actor, cordon.CordonedAt)
	} else {
		fmt.Fprintf(env.Stdout, "Cordoned %s: nothing new is placed on it until `billet resume --node %s`, "+
			"whatever its process does. Nothing running on it was stopped.\n", node, node)
	}

	waitCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc

		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	poll := time.NewTicker(drainPollInterval)
	defer poll.Stop()

	var (
		held           alloc.NodeDrain
		read           bool
		waitingOnProof bool
	)

	saves := newSaveWait(a, env.Stdout, node, cfg)
	defer saves.tellRest(ctx)

	// stopped is the answer of a wait that ended before the host was drained: why it is
	// not, from the last read, and whether the timeout or an interrupt ended it.
	stopped := func() error {
		how := "stopped waiting (interrupted)"
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			how = "stopped waiting (--timeout)"
		}

		why := fmt.Sprintf("before %s was proved drained", node)
		if read {
			why = notDrainedWhy(node, held)
		}

		return &cli.ExitError{Code: 2, Msg: fmt.Sprintf("%s: %s; it remains cordoned", how, why)}
	}

	for {
		// THE READ IS NOT BOUNDED BY --timeout, so a deadline that passes in a read still
		// answers why the host is not drained; an interrupt ends it.
		next, err := a.NodeDrainState(ctx, node)
		if err != nil {
			if wait && ctx.Err() != nil {
				return stopped()
			}

			return err
		}

		held, read = next, true

		// WITHOUT --wait THE CORDON IS THE ANSWER, whatever the host holds: it says what is
		// there and exits 0, as the deployment drain returns at once.
		if !wait {
			if held.Leases > 0 {
				fmt.Fprintf(env.Stdout, "%s still holds %d lease(s); `billet drain --node %s --wait` waits for them.\n",
					node, held.Leases, node)
			}
			printNodeComputes(env.Stdout, node, held.Computes)
			printNodeSuspended(env.Stdout, node, held.Suspended)

			return nil
		}

		// A CORDON CLEARED UNDER THE WAIT (a resume, or a proved decommission) is no drain,
		// and nothing will prove it one.
		if !held.Cordoned {
			return &cli.ExitError{Code: 2, Msg: fmt.Sprintf("%s's cordon was cleared while this waited (`billet "+
				"resume --node`, or a proved decommission); it is not drained", node)}
		}

		if ending := saves.waits(ctx, held.Releasing); ending && held.Leases == 0 {
			select {
			case <-waitCtx.Done():
				return stopped()
			case <-poll.C:
			}

			continue
		}

		if held.Leases == 0 && len(held.Computes) > 0 {
			printNodeComputes(env.Stdout, node, held.Computes)
			printNodeSuspended(env.Stdout, node, held.Suspended)

			return &cli.ExitError{Code: exitHostHoldsWork, Msg: fmt.Sprintf("%s is cordoned and holds no lease, "+
				"but %d workspace compute(s) still run there, which only an explicit request ends; it is not "+
				"drained", node, len(held.Computes))}
		}

		if held.Drained() {
			fmt.Fprintf(env.Stdout, "Drained: %s holds no lease and no workspace compute, and has said it runs "+
				"nothing for %s without a break.\n", node, alloc.CordonProofSpan)
			printNodeSuspended(env.Stdout, node, held.Suspended)

			return nil
		}

		if held.Leases == 0 && !waitingOnProof {
			waitingOnProof = true
			fmt.Fprintf(env.Stdout, "No lease is left on %s; waiting for it to say it runs nothing for %s without "+
				"a break.\n", node, alloc.CordonProofSpan)
		}

		select {
		case <-waitCtx.Done():
			return stopped()
		case <-poll.C:
		}
	}
}

// notDrainedWhy says why a host the wait ran out on is not drained: what the ledger still
// holds there, or why the host has not proved it runs nothing, each could-not-tell.
func notDrainedWhy(node string, held alloc.NodeDrain) string {
	switch {
	case held.Leases > 0:
		return fmt.Sprintf("%s still holds %d lease(s)", node, held.Leases)
	case !held.Live:
		return fmt.Sprintf("%s holds no lease, but it is not in contact, so it cannot be asked what it runs; "+
			"could not tell whether it is drained", node)
	case len(held.Releasing) > 0:
		return fmt.Sprintf("%s is still saving or stopping %d browser session(s)", node, len(held.Releasing))
	case held.WireVersion > 0 && held.WireVersion < alloc.BarrierWireVersion:
		return fmt.Sprintf("%s holds no lease, but it speaks wire %d, below the %d that answers what it runs; "+
			"could not tell whether it is drained", node, held.WireVersion, alloc.BarrierWireVersion)
	default:
		return fmt.Sprintf("%s holds no lease, but has not yet said it runs nothing for %s without a break; "+
			"could not tell whether it is drained", node, alloc.CordonProofSpan)
	}
}

// printNodeSuspended names each workspace whose suspension only node resumes: it runs
// nothing and holds no drain, but decommissioning the host strands it.
func printNodeSuspended(w io.Writer, node string, suspended []string) {
	if len(suspended) == 0 {
		return
	}

	fmt.Fprintf(w, "  %s holds the suspension of %d workspace(s), which only it resumes; decommissioning it "+
		"strands them: %s\n", node, len(suspended), strings.Join(suspended, ", "))
}

func printNodeComputes(w io.Writer, node string, computes []alloc.NodeCompute) {
	for _, c := range computes {
		owner := c.WorkspaceID
		if owner == "" {
			owner = c.GoldenID
		}
		fmt.Fprintf(w, "  %s still runs %s %s (%s, %s)\n", node, c.Kind, c.ID, owner, c.Phase)
	}
}

// CordonAnswer is `billet drain --node --json`'s answer: the cordon that stands on the host
// once the drain was asked, and whether it stood already, so the host role lifts only the
// cordon it took (#1673). Its members are pinned by name in the test that writes the role's
// fixtures.
type CordonAnswer struct {
	Node       string `json:"node"`
	CordonedAt string `json:"cordoned_at"`
	Actor      string `json:"actor"`
	Already    bool   `json:"already"`
}

// ResumeAnswer is `billet resume --node --json`'s answer: whether this cleared a cordon,
// and the cordon that stands after it, empty when none does.
type ResumeAnswer struct {
	Node       string `json:"node"`
	Resumed    bool   `json:"resumed"`
	CordonedAt string `json:"cordoned_at"`
	Actor      string `json:"actor"`
}

// cordonNodeJSON cordons one host and answers the cordon that stands as JSON (#1673).
func cordonNodeJSON(ctx context.Context, env cli.Env, cfgPath, node string) error {
	db, cfg, err := OpenLedgerForAdmission(ctx, cfgPath)
	if err != nil {
		return err
	}

	defer db.Close()

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		return fmt.Errorf("capacity allocator: %w", err)
	}

	cordon, err := a.Cordon(ctx, node, Actor(env))
	if err != nil {
		return err
	}

	return printJSON(env, "cordon", CordonAnswer{Node: cordon.Node, CordonedAt: cordon.CordonedAt, Actor: cordon.Actor,
		Already: cordon.Already})
}

// resumeNode clears an operator's cordon of one host (#1673), only the one taken at
// cordonedAt when it names one.
func resumeNode(ctx context.Context, env cli.Env, cfgPath, node, cordonedAt string, asJSON bool) error {
	db, cfg, err := OpenLedgerForAdmission(ctx, cfgPath)
	if err != nil {
		return err
	}

	defer db.Close()

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		return fmt.Errorf("capacity allocator: %w", err)
	}

	cleared, err := a.UncordonNodeAt(ctx, node, cordonedAt)
	if err != nil {
		return err
	}

	if asJSON {
		answer := ResumeAnswer{Node: node, Resumed: cleared}

		after, err := a.NodeDrainState(ctx, node)
		if err != nil {
			return err
		}

		answer.CordonedAt, answer.Actor = after.CordonedAt, after.CordonActor

		return printJSON(env, "resume", answer)
	}

	if !cleared && cordonedAt != "" {
		fmt.Fprintf(env.Stdout, "%s is not cordoned by the cordon taken at %s; nothing changed.\n", node, cordonedAt)

		return nil
	}

	if !cleared {
		fmt.Fprintf(env.Stdout, "%s was not cordoned; nothing changed.\n", node)

		return nil
	}

	fmt.Fprintf(env.Stdout, "Resumed %s: it is placed on again, unless its pool host's release keeps it out.\n",
		node)

	return nil
}

// PrintCordoned says each host an operator cordoned, for `billet status`.
func PrintCordoned(ctx context.Context, env cli.Env, a *alloc.Allocator) {
	cordoned, err := a.CordonedNodes(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "cordoned hosts: could not tell: %v\n", err)

		return
	}

	for _, c := range cordoned {
		contact := ""
		if !c.Live {
			contact = " (not in contact)"
		}

		fmt.Fprintf(env.Stdout, "cordoned: %s since %s by %s%s; nothing new is placed on it until `billet resume "+
			"--node %s`\n", c.Name, c.CordonedAt, c.CordonActor, contact, c.Name)
	}
}

// stopGrace is how long past its save's settling, or its bound, a session's VMM may take to be proved
// gone before the drain stops waiting for it.
const stopGrace = time.Minute

// saveReadWithin bounds the last read of what became of the saves, which an interrupt does not cut off.
const saveReadWithin = 5 * time.Second

// saveWait is a drain's wait for the browser sessions already asked to release.
type saveWait struct {
	a      *alloc.Allocator
	out    io.Writer
	node   string
	within time.Duration
	// saves is every session the wait met with a save to make.
	saves map[string]*waitedSave
	// stopBy is, by session with no save to make, when its stop is waited for no longer.
	stopBy map[string]time.Time
}

// waitedSave is one save a drain waits for.
type waitedSave struct {
	context string
	// until is the bound last said, and told whether what became of the save was said.
	until time.Time
	told  bool
}

func newSaveWait(a *alloc.Allocator, out io.Writer, node string, cfg *config.Config) *saveWait {
	var contexts *config.BrowserContextsConfig
	if cfg.Server != nil && cfg.Server.Browsers != nil {
		contexts = cfg.Server.Browsers.Contexts
	}

	return &saveWait{a: a, out: out, node: node, within: contexts.SaveTimeoutDuration(),
		saves: map[string]*waitedSave{}, stopBy: map[string]time.Time{}}
}

// waits reports whether any session may still end within its bound, saying each save it waits for,
// again when its bound moves, and each that settled.
func (w *saveWait) waits(ctx context.Context, releasing []alloc.NodeRelease) bool {
	waiting := false
	now := w.a.Now()

	for _, r := range releasing {
		until := w.until(r, now)
		waiting = waiting || now.Before(until)

		if !r.Saves {
			continue
		}

		known := w.saves[r.Session]
		if known == nil {
			known = &waitedSave{context: r.Context}
			w.saves[r.Session] = known
		}

		if now.Before(until) && !known.until.Equal(until) {
			fmt.Fprintf(w.out, "%s is saving browser session %s to context %s; waiting for it until %s at most, or "+
				"longer if the host goes away meanwhile.\n", w.node, r.Session, r.Context, until.UTC().Format(time.RFC3339))
			known.until = until
		}
	}

	w.tellSettled(ctx)

	return waiting
}

// until is when r is waited for no longer: its save's own bound, the later of the one it records and the
// one its host's contact gives it now, and its VMM's stop after it; or, with no save to make, its VMM's
// stop alone.
func (w *saveWait) until(r alloc.NodeRelease, now time.Time) time.Time {
	if !r.Saves {
		if _, ok := w.stopBy[r.Session]; !ok {
			w.stopBy[r.Session] = now.Add(stopGrace)
		}

		return w.stopBy[r.Session]
	}

	by := browser.SaveBy(r.RequestedAt, w.within, r.Node)
	if r.SaveBy.After(by) {
		by = r.SaveBy
	}

	return by.Add(stopGrace)
}

// tellSettled says what became of each save that settled and was not said yet.
func (w *saveWait) tellSettled(ctx context.Context) {
	for _, id := range slices.Sorted(maps.Keys(w.saves)) {
		// COULD-NOT-TELL IS ASKED AGAIN, and said at the end if it still is (tellRest).
		save := w.saves[id]
		if save.told {
			continue
		}

		if told, err := w.tell(ctx, id, save); err == nil {
			save.told = told
		}
	}
}

// tellRest says what became of every save not said yet, one that did not settle included, however the
// wait ended.
func (w *saveWait) tellRest(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveReadWithin)
	defer cancel()

	for _, id := range slices.Sorted(maps.Keys(w.saves)) {
		save := w.saves[id]
		if save.told {
			continue
		}

		told, err := w.tell(ctx, id, save)

		switch {
		case err != nil:
			fmt.Fprintf(w.out, "  could not tell whether browser session %s was saved to context %s: %v\n", id,
				save.context, err)
		case !told:
			fmt.Fprintf(w.out, "  browser session %s is not saved to context %s yet, and may not be\n", id, save.context)
		}
	}
}

// tell says what became of session id's save, and whether it settled.
func (w *saveWait) tell(ctx context.Context, id string, save *waitedSave) (bool, error) {
	s, err := w.a.BrowserSession(ctx, id)
	if err != nil {
		return false, err
	}

	if s.SaveLost() {
		fmt.Fprintf(w.out, "  browser session %s was NOT saved to context %s, which keeps the sign-in it had: %s\n", id,
			save.context, s.Detail)

		return true, nil
	}

	v, err := w.a.BrowserContextVersionOfSession(ctx, id)

	switch {
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		// ENDED WITH NO SAVE AND NONE LOST: it had none to make, a keep-alive that proved no sign-in.
		return !s.Persist || s.State.Terminal(), nil
	case err != nil:
		return false, err
	case v.State == browser.VersionReady || v.State == browser.VersionSuperseded:
		fmt.Fprintf(w.out, "  browser session %s was saved to context %s\n", id, save.context)

		return true, nil
	default:
		return false, nil
	}
}
