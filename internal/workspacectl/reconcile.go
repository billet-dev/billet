package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
)

// goldens carries every golden the ledger still has something to do for one step.
func (c *Controller) goldens(ctx context.Context) error {
	goldens, err := c.alloc.UnsettledGoldens(ctx)
	if err != nil {
		return err
	}

	var errs []error

	building := map[string]bool{}

	for idx := range goldens {
		g := &goldens[idx]
		var err error

		if g.State == workspace.GoldenBuilding {
			building[g.BuilderCompute] = true
		}

		switch g.State {
		case workspace.GoldenBuilding:
			err = c.build(ctx, *g)
		case workspace.GoldenPublishing:
			err = c.publish(ctx, *g)
		case workspace.GoldenRetired:
			if err = c.alloc.BeginGoldenRemoval(ctx, g.ID); errors.Is(err, alloc.ErrWorkspaceRefused) {
				err = nil
			}
		case workspace.GoldenRemoving:
			err = c.remove(ctx, *g)
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("golden %s: %w", g.ID, err))
		}
	}

	// A BUILD THAT ENDED, failed or captured, has its tokens revoked and is forgotten, and so is
	// when its guest first answered unfit (#2157).
	c.settleBuildTokens(building)

	for id := range c.unfitCaptures {
		if !building[id] {
			delete(c.unfitCaptures, id)
		}
	}

	for id := range c.buildingSaid {
		if !building[id] {
			delete(c.buildingSaid, id)
		}
	}

	return errors.Join(errs...)
}

// captureUnfitGrace is how long a golden's capture must go on being answered unfit at its hold
// before the golden fails (#2157): longer than a guest's barrier takes to judge again.
const captureUnfitGrace = 2 * time.Minute

// build starts a golden's builder, captures it once it runs, and records the
// evidence only from the node process that took the builder's launch.
func (c *Controller) build(ctx context.Context, g workspace.Golden) error {
	b, err := c.alloc.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		return err
	}

	switch b.Phase {
	case workspace.PhaseLaunching:
		// A BUILD HANDED TO A PROCESS SINCE REPLACED IS NEVER HANDED TO ANOTHER: its
		// evidence is accepted only from the process that took its launch, and a
		// replacement that found that VMM running would vouch for compute it never
		// started. The golden fails, and its builder is stopped on proof.
		if target, ok := c.wire.WorkspaceTargetOf(b.Node); ok && b.HolderIncarnation != "" &&
			target.Incarnation != b.HolderIncarnation {
			return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
				"the node process its launch was handed to was replaced before the launch was answered")
		}

		return c.launchBuild(ctx, g, b)

	case workspace.PhasePlaced:
		return c.launchBuild(ctx, g, b)

	case workspace.PhaseRunning:
	default:
		return nil
	}

	target, ok := c.wire.WorkspaceTargetOf(b.Node)
	if !ok {
		return nil
	}

	// A BUILD WHOSE PROCESS WAS REPLACED CAN NEVER BE CAPTURED: its evidence is
	// accepted only from the process that took the launch, and the capture is fenced
	// to it. The golden fails, and its builder is stopped like any compute nothing
	// waits for.
	if target.Incarnation != b.HolderIncarnation {
		c.log.Warn("a golden's build was started by a node process that has since been replaced; the "+
			"build fails and its builder is stopped", "golden", g.ID, "builder", b.ID, "node", b.Node)

		return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
			"the node process that started its builder was replaced before it was captured")
	}

	// A BUILD RUNNING ON A PROCESS BELOW THE WIRE ITS CAPTURE READS ITS DISK AT (#516), placed before its
	// limit was set or its controller upgraded: failed, saying so, rather than asked for ever.
	if failed, err := c.buildBelowItsDiskWire(ctx, g, b); failed || err != nil {
		return err
	}

	capture := nodeapi.WorkspaceCommand{Compute: b.ID, Provider: b.Provider, Snapshot: g.Snapshot, Scope: g.Scope}
	dispatch := nodeplane.WorkspaceDispatch{Incarnation: b.HolderIncarnation, Provider: b.Provider}

	// AN APPLICATION'S BUILD IS CAPTURED ONLY AT ITS HOLD, claiming the application it was
	// admitted for, and only clearing every token its node recorded pushed to the guest, each
	// proved revoked or past its expiry (#518); its node takes no capture that does not.
	if g.Application != "" {
		ready, cleared, err := c.heldAndCleared(ctx, g, b)
		if err != nil || !ready {
			return err
		}

		capture.Application, capture.ClearedTokens = applicationOf(g), cleared
		dispatch.MinWire = applicationWireOf(g)
	} else if polledBeforeCapture(g) && target.Wire >= nodeapi.VersionApplicationStarts {
		if building, err := c.stillBuilding(ctx, g, b); err != nil || building {
			return err
		}
	}

	// UNDER A STORAGE LIMIT, A CAPTURE THAT SAYS ITS DISK (#516), as its build was placed.
	dispatch.MinWire = max(dispatch.MinWire, c.rootBytesWire(g))

	res, incarnation, err := c.Ask(ctx, b.Node, nodeapi.CommandGoldenCapture, capture, dispatch)
	if err != nil {
		return err
	}

	// A CAPTURE THAT CAN NEVER BE MADE (#1434), only from a process whose pairing carries the word:
	// an earlier capture paused the build's guest and published nothing, so no hold is ever
	// answered and asking again changes nothing. The golden fails, and its builder is stopped on
	// proof as any failed golden's is.
	if res.Workspace != nil && res.Workspace.CaptureUnwound && target.Wire >= nodeapi.VersionCaptureUnwound {
		c.log.Warn("a golden's capture paused its builder's guest and published nothing; the build fails",
			"golden", g.ID, "builder", b.ID, "node", b.Node)

		return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
			"an earlier capture paused its builder's guest and published nothing, so it cannot be captured; "+
				"build it again")
	}

	// A CAPTURE WHOSE GUEST ANSWERED UNFIT AT ITS HOLD (#2157), only from a process whose pairing
	// carries the word and with nothing published: the golden fails with the hold's closed reason,
	// its builder stopped on proof as any failed golden's is. BUT ONLY ONCE IT IS STILL UNFIT
	// captureUnfitGrace AFTER IT FIRST WAS: a guest's barrier answers unfit where it could not tell
	// (its judgement past its bound, a read that failed, a unit starting), which a later asking can
	// answer held, and could-not-tell never fails a golden for good. Only the capture's own hold is
	// weighed: an answer between that is not its unfit (an error, no answer, an application's
	// golden_held) begins nothing again, so no pair of answers can hold a golden building for
	// ever; a guest held at its capture is captured, and its golden leaves building.
	if res.Workspace != nil && res.Workspace.CaptureUnfit != "" && res.Workspace.Evidence == nil &&
		target.Wire >= nodeapi.VersionCaptureUnfit {
		reason := res.Workspace.CaptureUnfit
		if !nodeapi.ValidUnfit(reason) || nodeapi.NodeUnfit(reason) {
			reason = nodeapi.UnfitGuest
		}

		first, seen := c.unfitCaptures[b.ID]
		if !seen {
			first = c.now()
			c.unfitCaptures[b.ID] = first
			c.log.Info("a golden's guest answered unfit at its hold; its capture is asked again until it is "+
				"still unfit past the grace", "golden", g.ID, "builder", b.ID, "node", b.Node, "reason", reason,
				"grace", captureUnfitGrace)
		}

		if c.since(first) < captureUnfitGrace {
			return nil
		}

		c.log.Warn("a golden's guest is still unfit at its hold; the build fails", "golden", g.ID,
			"builder", b.ID, "node", b.Node, "reason", reason, "error", res.Error)

		return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding,
			"its guest refused at its hold: "+reason+", and still did "+captureUnfitGrace.String()+
				" later, so it can never be captured; build it again")
	}

	// EVIDENCE TRAVELS WITH A CAPTURE THAT PUBLISHED, durable or not yet: a restore
	// can already find it, so the record is written either way.
	if res.Workspace == nil || res.Workspace.Evidence == nil {
		return fmt.Errorf("capture of %s on %s: %s", b.ID, b.Node, res.Error)
	}

	ev := *res.Workspace.Evidence

	// ITS COMPONENTS ONLY FROM A PROCESS WHOSE PAIRING CARRIES THEM (#1230): one below
	// VersionGoldenComponents never says them, so whatever its answer holds is not its word.
	var components *[]string
	if target.Wire >= nodeapi.VersionGoldenComponents {
		components = res.Workspace.GoldenComponents
	}

	// WHAT A BROWSER GOLDEN'S BUILDER SAID OF CHROME'S DIRECTORY (#1109), BEFORE ITS EVIDENCE, so a write
	// that failed is asked again with the capture, which answers the same once it published: verified
	// only where a process whose pairing carries the word says it, unverified for anything else, an
	// older node's or guest's silence among it.
	if checksChrome(g) {
		chrome := workspace.GoldenChromeUnverified
		if target.Wire >= nodeapi.VersionChromeCheck && res.Workspace.GoldenChrome == nodeapi.ChromeVerified {
			chrome = workspace.GoldenChromeVerified
		}

		if _, err := c.alloc.RecordGoldenChrome(ctx, g.ID, chrome); err != nil {
			return fmt.Errorf("capture of %s on %s: record what its builder said of Chrome's directory: %w",
				b.ID, b.Node, err)
		}
	}

	// ITS DISK'S SIZE, BEFORE ITS EVIDENCE (#516), as its builder's root was read at its capture: a golden
	// is measured before it is published, and a write that failed is asked again with the capture, which
	// answers the same once it published.
	if size := capturedRootBytes(target.Wire, res.Workspace); size > 0 {
		if err := c.alloc.RecordGoldenDiskBytes(ctx, g.ID, size); err != nil {
			return fmt.Errorf("capture of %s on %s: record the size of its disk: %w", b.ID, b.Node, err)
		}
	}

	err = c.alloc.RecordGoldenEvidenceWith(ctx, b.ID, b.Epoch, incarnation, c.deployment, workspace.GoldenEvidence{
		Deployment: ev.Deployment, Builder: ev.Builder, Scope: ev.Scope, Disk: ev.Disk,
		Fingerprint: ev.Fingerprint, Record: ev.Record, State: ev.State, Memory: ev.Memory,
	}, knownComponents(components))
	if errors.Is(err, alloc.ErrEvidenceRefused) {
		c.log.Error("refused a golden's evidence; the build fails and its builder is stopped",
			"golden", g.ID, "builder", b.ID, "node", b.Node, "error", err)

		return errors.Join(err, c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding, err.Error()))
	}

	// THE REVISION ITS FORKS PROVE, as its builder's guest said it at its hold (#1321), only from
	// a process whose pairing carries it, and only once its evidence is recorded.
	if err == nil && target.Wire >= nodeapi.VersionGoldenRevision {
		recordRevision(ctx, c.alloc, c.log, g.ID, res.Workspace.GoldenRevision)
	}

	return err
}

// polledBeforeCapture reports whether g's builder is an image its backend builds (#2435), a browser
// golden's anywhere but Firecracker: its capture refuses at once while the image builds, where a
// Firecracker builder's waits at its guest's hold.
func polledBeforeCapture(g workspace.Golden) bool {
	return g.Kind == workspace.GoldenBrowser && g.Provider != config.ProviderFirecracker
}

// buildingSayEvery is how often a golden still building is logged (#2435): one that never ends is
// not silent, and one that takes its minutes hides nothing else.
const buildingSayEvery = 10 * time.Minute

// stillBuilding asks b's node whether its image is still building (#2435), which is no failure of the
// pass: said at once and every buildingSayEvery, and asked again by the next. ONLY "NOT YET" SAYS SO:
// a build held or unfit, and an answer that says neither, go on to the capture, whose own answer
// decides and whose own error is the pass's. A poll that was never taken, or whose answer was lost, is
// the pass's error, and no capture is asked behind it.
func (c *Controller) stillBuilding(ctx context.Context, g workspace.Golden, b workspace.Compute) (bool, error) {
	askCtx, cancel := context.WithTimeout(ctx, heldAskBound)
	defer cancel()

	res, _, err := c.Ask(askCtx, b.Node, nodeapi.CommandGoldenHeld,
		nodeapi.WorkspaceCommand{Compute: b.ID, Provider: b.Provider},
		nodeplane.WorkspaceDispatch{Incarnation: b.HolderIncarnation, Provider: b.Provider,
			MinWire: nodeapi.VersionApplicationStarts})
	if err != nil {
		return false, err
	}

	// A POLL NO PROCESS TOOK SAYS NOTHING, and a capture sent after it would wait in the same queue on
	// the pass's own time, which heldAskBound is there to spare.
	if !res.OK && res.Workspace != nil && res.Workspace.NotAttempted {
		return false, fmt.Errorf("workspacectl: %s was not asked whether golden %s's builder %s still builds: %s",
			b.Node, g.ID, b.ID, res.Error)
	}

	if !res.OK || res.Workspace == nil || res.Workspace.Hold == nil ||
		res.Workspace.Hold.State != nodeapi.HoldNotYet {
		return false, nil
	}

	if last, said := c.buildingSaid[b.ID]; !said || c.since(last) >= buildingSayEvery {
		c.buildingSaid[b.ID] = c.now()
		c.log.Info("a golden's image is still building; it is captured once it is built",
			"golden", g.ID, "builder", b.ID, "node", b.Node, "launched_at", b.LaunchedAt)
	}

	return true, nil
}

// checksChrome reports whether g's build checks Chrome's directory at its hold (#1109): a browser
// golden's, on Firecracker, whose builder holds for its capture. Another backend's browser golden
// has no such hold, and records nothing of Chrome.
func checksChrome(g workspace.Golden) bool {
	return g.Kind == workspace.GoldenBrowser && g.Provider == config.ProviderFirecracker
}

// launchBuild asks a golden build's host to start it: an application's through its own
// launch, which brings its stack up in the guest.
func (c *Controller) launchBuild(ctx context.Context, g workspace.Golden, b workspace.Compute) error {
	if g.Application != "" {
		return c.launchApplicationBuild(ctx, g, b)
	}

	// A RUNNER GOLDEN ONLY TO A HOST THAT RESTORES IT (#2397), and at a root size only to one that builds at it
	// (#1895), where an older one would build the image's own: a build placed on a host whose process is now below
	// that fails saying so, rather than wait for it.
	var minWire int
	if g.Kind == workspace.GoldenRunner {
		minWire = nodeapi.RunnerGoldenWire(g.RootDisk)

		if target, ok := c.wire.WorkspaceTargetOf(b.Node); ok && target.Wire < minWire {
			what := "it is a runner's golden"
			if g.RootDisk > 0 {
				what = fmt.Sprintf("it is built at a root of %s", g.RootDisk)
			}

			return c.failUnlaunched(ctx, g, b, fmt.Sprintf("%s, and its host's node process speaks wire %d, below "+
				"the %d that builds and restores one", what, target.Wire, minWire))
		}
	}

	// A BROWSER GOLDEN'S BUILD CHECKS CHROME'S DIRECTORY AT ITS HOLD (#1109), on a backend whose hold
	// does; a node below VersionChromeCheck ignores it, and its golden records unverified.
	if failed, err := c.buildBelowItsDiskWire(ctx, g, b); failed || err != nil {
		return err
	}

	_, _, err := c.StartAt(ctx, b, nodeapi.CommandGoldenBuild,
		heldRoot(g, nodeapi.WorkspaceCommand{Image: g.Image, VCPU: g.VCPU, Memory: g.Memory, Disk: g.RootDisk,
			BrowserGolden: checksChrome(g)}), max(minWire, c.rootBytesWire(g)))

	return err
}

// heldRoot is body naming the store g's build was placed in, which its node boots it from or refuses (#2397),
// whatever the build is, and holding its root to what it reserved where its placement held it (#516 stage 4c).
func heldRoot(g workspace.Golden, body nodeapi.WorkspaceCommand) nodeapi.WorkspaceCommand {
	body.Store = g.StoreID

	if g.RootHeld {
		body.RootHeld, body.RootReserved = true, g.ReservedBytes
	}

	return body
}

// rootBytesWire is the wire g's build is launched and captured at under a storage limit (#516), as it
// was placed: one whose capture reads its disk, for a golden a workspace is created from. 0 otherwise.
func (c *Controller) rootBytesWire(g workspace.Golden) int {
	// A BUILD WHOSE PLACEMENT HELD ITS ROOT IS LAUNCHED ONLY WHERE IT IS HELD (#516 stage 4c), whatever the
	// limit says now: it was admitted for what it reserved, and a node that does not hold it could clone more.
	if g.RootHeld {
		return nodeapi.VersionGoldenRootHold
	}

	if c.alloc.StorageLimits().ReadsGoldenDisk(g.Kind) {
		return nodeapi.VersionRootBytes
	}

	return 0
}

// buildBelowItsDiskWire fails g's build, rather than wait, where its host's node process is now below
// the wire its capture reads its disk at under a storage limit (#516), and says it did, so nothing is
// sent it: it was placed on a process at that wire, and one that replaced it below would build a golden
// every create from which the limit refuses.
func (c *Controller) buildBelowItsDiskWire(ctx context.Context, g workspace.Golden, b workspace.Compute) (bool,
	error,
) {
	// ONE WHOSE HOST IS REGISTERED ON ANOTHER STORE NOW FAILS TOO (#2397): nothing of the store it was placed in is
	// made there, and the plane delivers it to no such process. A host that names none is could-not-tell.
	// READ OF THE PROCESS REGISTERED, never of the hosts placement would choose from: a cordoned host keeps its build
	// charged, and could never drain.
	if target, ok := c.wire.WorkspaceTargetOf(b.Node); ok && target.Store != "" && g.StoreID != "" &&
		target.Store != g.StoreID {
		return true, c.failUnlaunched(ctx, g, b, fmt.Sprintf("it was placed in store %s, and its host is registered "+
			"on %s now", g.StoreID, target.Store))
	}

	want := c.rootBytesWire(g)
	if want == 0 {
		return false, nil
	}

	target, ok := c.wire.WorkspaceTargetOf(b.Node)
	if !ok || target.Wire >= want {
		return false, nil
	}

	detail := fmt.Sprintf("under a storage limit it is built only where its capture reads its disk, and its host's "+
		"node process speaks wire %d, below the %d that does", target.Wire, want)
	if g.RootHeld {
		detail = fmt.Sprintf("its build reserved its root under a storage limit, and its host's node process speaks "+
			"wire %d, below the %d that holds it to that", target.Wire, want)
	}

	return true, c.failUnlaunched(ctx, g, b, detail)
}

// publish shares a golden through its store, stops its builder, and publishes it
// once the builder is proved gone: the VMM a golden came from never runs again.
func (c *Controller) publish(ctx context.Context, g workspace.Golden) error {
	b, err := c.alloc.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		return err
	}

	if b.Phase.Charged() {
		if _, ok := c.wire.WorkspaceTargetOf(g.Node); ok {
			// IN THE STORE ITS DISK WAS RECORDED IN (#2397), which a node on another refuses.
			res, _, err := c.Ask(ctx, g.Node, nodeapi.CommandGoldenShare, nodeapi.WorkspaceCommand{
				Snapshot: g.Snapshot, Golden: goldenEvidence(g), Store: g.StoreID,
			}, nodeplane.WorkspaceDispatch{})
			if err != nil || !res.OK {
				// SHARING ONLY LETS ANOTHER HOST FETCH IT: the golden is restorable where
				// it was captured either way, and only there until a later share succeeds.
				c.log.Warn("could not share a golden through its store; only its own host restores it until a "+
					"later pass shares it", "golden", g.ID, "error", resultErr(res, err))
			} else if err := c.alloc.MarkGoldenShared(ctx, g.ID); err != nil {
				return err
			}
		}

		return c.Stop(ctx, b)
	}

	return c.alloc.PublishGolden(ctx, g.ID)
}

// remove takes a retired golden off every host that holds it, and then reclaims its
// family from its store, recording it removed only on each proof.
func (c *Controller) remove(ctx context.Context, g workspace.Golden) error {
	copies, err := c.alloc.GoldenCopies(ctx, g.ID)
	if err != nil {
		return err
	}

	left := 0

	// ONE HOST'S COPY NEVER HOLDS ANOTHER'S (#2498): each is asked, and what stopped any is said together.
	var errs []error

	for node, st := range copies {
		if st == workspace.CopyRemoved {
			continue
		}

		left++

		target, inContact := c.wire.WorkspaceTargetOf(node)
		if !inContact {
			// A HOST AN OPERATOR DECOMMISSIONED TOOK ITS COPY WITH IT, on the operator's
			// word, which is what a decommission is; a host merely out of contact is
			// waited for.
			gone, err := c.alloc.NodeDecommissioned(ctx, node)
			if err != nil {
				errs = append(errs, err)

				continue
			}

			if gone {
				if err := c.alloc.MarkGoldenCopy(ctx, g.ID, node, workspace.CopyRemoved); err != nil {
					errs = append(errs, err)

					continue
				}

				left--

				continue
			}
		}

		// A HOST MOVED TO ANOTHER PROVIDER REMOVES NO COPY, whatever it is asked: only an operator can say its
		// copy is gone (ForgetGoldenCopy).
		now, moved, err := c.alloc.GoldenHostMoved(ctx, g.ID, node)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if moved {
			errs = append(errs, fmt.Errorf("its copy on %s cannot be removed by that host, which now runs %s: delete "+
				"the snapshot %s there, then run `billet workspaces goldens forget-copy %s --node %s --by NAME "+
				"--reason TEXT`", node, now, g.Snapshot, g.ID, node))

			continue
		}

		if !inContact {
			continue
		}

		res, _, err := c.Ask(ctx, node, nodeapi.CommandGoldenRemove, nodeapi.WorkspaceCommand{
			// ONLY A PROCESS ON THE GOLDEN'S OWN PROVIDER REMOVES IT, and the node is asked for it by name too: one
			// on another may answer done having removed nothing.
			Snapshot: g.Snapshot, Golden: goldenEvidence(g), Provider: g.Provider,
		}, nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, Provider: g.Provider})
		if err != nil {
			errs = append(errs, fmt.Errorf("remove the copy on %s: %w", node, err))

			continue
		}

		if !res.OK && !res.Workspace.Absent {
			errs = append(errs, fmt.Errorf("remove the copy on %s: %s", node, res.Error))

			continue
		}

		if err := c.alloc.MarkGoldenCopy(ctx, g.ID, node, workspace.CopyRemoved); err != nil {
			errs = append(errs, err)

			continue
		}

		left--
	}

	if left > 0 {
		return errors.Join(errs...)
	}

	// EACH HOST OF ITS STORE IN TURN, the first proof winning: one that cannot prove its store never holds
	// the golden's removal, and its charge, for the others.
	nodes, err := c.storeNodes(ctx, g.StoreID, nodeapi.VersionWorkspaces)
	if err != nil {
		return err
	}

	for _, node := range nodes {
		proved, err := c.reclaimFamily(ctx, g, node)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if proved {
			return c.alloc.FinishGoldenRemoval(ctx, g.ID)
		}
	}

	return errors.Join(errs...)
}

// storeNodes is every host in contact whose golden store is store, at minWire or newer, drained or not, by
// name: a cordoned host still reclaims, so the only host left on a store never holds a golden's removal,
// and its charge, while it drains.
func (c *Controller) storeNodes(ctx context.Context, store string, minWire int) ([]string, error) {
	if store == "" {
		return nil, nil
	}

	hosts, err := c.alloc.StoreHosts(ctx, store)
	if err != nil {
		return nil, err
	}

	var out []string

	for _, h := range hosts {
		if h.Wire < minWire {
			continue
		}

		if _, ok := c.wire.WorkspaceTargetOf(h.Name); ok {
			out = append(out, h.Name)
		}
	}

	return out, nil
}

// reclaimFamily asks node to reclaim g's family and says whether its answer proves the family gone from g's
// store (#516 stage 4): one process, of a registration building in that store, answers for it, so a host
// registered since on another store, which would say the family is absent from that one, never ends the
// golden's charge with its disk still held.
func (c *Controller) reclaimFamily(ctx context.Context, g workspace.Golden, node string) (bool, error) {
	target, ok := c.wire.WorkspaceTargetOf(node)
	if !ok {
		return false, nil
	}

	res, _, err := c.Ask(ctx, node, nodeapi.CommandGoldenReclaim,
		nodeapi.WorkspaceCommand{Builders: []string{g.BuilderCompute}, Store: g.StoreID},
		nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation})
	if err != nil {
		return false, err
	}

	if !res.OK || !slices.Contains(res.Workspace.Reclaimed, g.BuilderCompute) {
		return false, fmt.Errorf("reclaim its family on %s: %s", node, res.Error)
	}

	held, err := c.alloc.NodeBuildsIn(ctx, node, target.Incarnation, target.LedgerEpoch, g.StoreID, 0)
	if err != nil {
		return false, err
	}

	if !held {
		return false, fmt.Errorf("reclaim its family on %s: its node registered since, or builds in another store "+
			"than %s, so its answer proves nothing of that store; asked again on the next pass", node, g.StoreID)
	}

	return true, nil
}

// settleWithoutDiscard finishes a destroy on a proof that needs no discard, when the
// ledger holds one, and answers whether it did; a refusal leaves it to the discard.
func (c *Controller) settleWithoutDiscard(ctx context.Context, ws workspace.Workspace, store string) (bool, error) {
	var proof workspace.DestroyProof

	dispatched, err := c.alloc.WorkspaceDispatched(ctx, ws.ID)
	if err != nil {
		return false, err
	}

	switch {
	case !dispatched && ws.ForkedFrom == "":
		proof = workspace.DestroyNeverDispatched
	case store != "":
		lost, err := c.alloc.StoreAcknowledgedLost(ctx, store)
		if err != nil || !lost {
			return false, err
		}

		proof = workspace.DestroyStoreLost
	default:
		return false, nil
	}

	err = c.alloc.FinishDestroy(ctx, ws.ID, ws.Epoch, proof)

	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		// A HOST OF ITS STORE REMAINS, or a start of it was not store-checked: the
		// discard settles it.
		return false, nil
	}

	return false, err
}

// discardHost is a host in contact on store that can take a checkout's discard: at the
// discard's wire, drained or not, since a drain refuses new work and not the end of old.
func (c *Controller) discardHost(ctx context.Context, store string, wire int) (string, bool) {
	if store == "" {
		return "", false
	}

	hosts, err := c.alloc.StoreHosts(ctx, store)
	if err != nil {
		return "", false
	}

	for _, h := range hosts {
		if h.Wire < wire {
			continue
		}

		if target, ok := c.wire.WorkspaceTargetOf(h.Name); ok && target.Wire >= wire {
			return h.Name, true
		}
	}

	return "", false
}

// discardsElsewhere says whether a checkout's discard is asked of another host of its
// store than node, the last that ran it: node now registers another store, or is not in
// contact, or speaks a wire below the discard's. Once every VMM of the workspace is
// proved gone, any host of the store discards, and the discard names the store, so the
// host asked checks it.
func (c *Controller) discardsElsewhere(ctx context.Context, node, store string) bool {
	if moved, ok := c.nodeOnOtherStore(ctx, node, store); ok {
		if moved {
			return true
		}
	}

	target, ok := c.wire.WorkspaceTargetOf(node)

	return !ok || target.Wire < nodeapi.VersionWorkspaceStore
}

// nodeOnOtherStore says whether node, placeable now, registers a store other than
// store; false with ok false when it is not placeable, which the discard's own check
// answers for.
func (c *Controller) nodeOnOtherStore(ctx context.Context, node, store string) (bool, bool) {
	if node == "" || store == "" {
		return false, false
	}

	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return false, false
	}

	for _, n := range nodes {
		if n.Name == node {
			return n.Store != store, true
		}
	}

	return false, false
}

// workspaces carries every open workspace's explicit request one step further.
func (c *Controller) workspaces(ctx context.Context) error {
	open, err := c.alloc.OpenWorkspaces(ctx)
	if err != nil {
		return err
	}

	var errs []error

	for idx := range open {
		ws := &open[idx]
		var err error

		switch {
		case ws.GuardedRemoval() && ws.State != workspace.StateDestroying:
			// ITS OWNER'S REMOVAL WITHOUT DISCARD, begun only on a saved checkout (#1039).
			err = c.removeSaved(ctx, *ws)
		case ws.Request == workspace.RequestDestroy && ws.State != workspace.StateDestroying:
			err = c.alloc.BeginDestroy(ctx, ws.ID, ws.Epoch)
		case ws.State == workspace.StateDestroying:
			err = c.destroy(ctx, *ws)
		case ws.State == workspace.StateRunning && ws.Request == workspace.RequestSuspend,
			ws.State == workspace.StateSuspending:
			err = c.suspend(ctx, *ws)
		case ws.State == workspace.StateNeedsRecovery && ws.Request == workspace.RequestRecover:
			// ITS OWNER'S RECOVERY (#1688): its VMMs proved gone, its generations discarded, then
			// started again on its old checkout.
			err = c.recover(ctx, *ws)
		case ws.State == workspace.StateSuspended && ws.Request == workspace.RequestResume:
			// BEFORE THE GENERATION IS CLAIMED, which spends it: a resume the configuration
			// would refuse waits, its suspension still eligible, until the configuration
			// covers it again or the request is withdrawn. Its golden's coding agents' hosts
			// are judged with it, as its start will judge them.
			_, refused, rerr := c.startNetwork(ctx, *ws)
			if rerr != nil {
				err = rerr

				break
			}

			if refused != nil {
				c.log.Warn("a workspace's resume waits: its start would be refused now", "workspace", ws.ID,
					"error", refused)

				break
			}

			_, _, err = c.alloc.BeginResume(ctx, ws.ID, ws.Epoch)
			if errors.Is(err, alloc.ErrNoCapacity) {
				c.log.Warn("a workspace's resume waits for room on the host that holds its generation",
					"workspace", ws.ID, "error", err)

				err = nil
			}
		}

		if err != nil {
			errs = append(errs, fmt.Errorf("workspace %s: %w", ws.ID, err))
		}
	}

	c.pruneRecoveries(open)
	c.pruneSuspendPaces(open)

	return errors.Join(errs...)
}

// suspend asks a running workspace's host to capture a generation and then stop its
// VMM, asking again with the same generation until an answer proves where it got.
func (c *Controller) suspend(ctx context.Context, ws workspace.Workspace) error {
	var gen workspace.Generation

	// begun is a generation this pass began, which no node was ever asked to write.
	begun := false

	if ws.State == workspace.StateRunning {
		g, err := c.alloc.BeginSuspend(ctx, ws.ID, ws.Epoch)
		if err != nil {
			return err
		}

		gen, begun = g, true
	} else {
		gens, err := c.alloc.Generations(ctx, ws.ID)
		if err != nil {
			return err
		}

		found := false

		for i := len(gens) - 1; i >= 0; i-- {
			if gens[i].State == workspace.GenerationWriting || gens[i].State == workspace.GenerationComplete {
				gen, found = gens[i], true

				break
			}
		}

		if !found {
			return nil
		}
	}

	// A SUSPEND ITS NODE DID NOT ANSWER IS ASKED AGAIN AT ITS PACE: one whose undo cannot be proved
	// answers the same way every time, and was asked every pass for hours (#2071).
	if pace, ok := c.suspendPaces[ws.ID]; ok && pace.generation == gen.ID && c.now().Before(pace.next) {
		return nil
	}

	cmp, err := c.alloc.WorkspaceCompute(ctx, gen.SourceCompute)
	if err != nil {
		return err
	}

	if !cmp.Phase.Charged() {
		return nil
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil
	}

	// ONLY TO A PROCESS THAT SEALS WHAT IT CAPTURES (#514): placement asked for one at the
	// wire, and a node registered lower since waits, since an earlier ask may have reached
	// it and only "never asked" would let the suspend be undone here.
	if target.Wire < nodeapi.VersionSealedSuspends {
		// ONE THIS PASS BEGAN WAS NEVER ASKED, and is undone, the workspace running on.
		if begun {
			current, err := c.alloc.Workspace(ctx, ws.ID)
			if err != nil {
				return err
			}

			return c.alloc.AbortSuspend(ctx, ws.ID, current.Epoch, gen.ID, true,
				fmt.Sprintf("its node speaks wire %d, below the %d a sealed suspend is sent at", target.Wire,
					nodeapi.VersionSealedSuspends))
		}

		c.log.Warn("a suspend waits: its node no longer speaks the wire a sealed suspend is sent at",
			"workspace", ws.ID, "compute", cmp.ID, "node", cmp.Node, "wire", target.Wire)

		return nil
	}

	// A SUSPEND ENDING THE HOLDERS OF ITS HOME ONLY TO A PROCESS THAT CARRIES IT (#514 (d)): one
	// below the wire would suspend without ending them and be refused for them. One this pass
	// began was never asked, and is undone, the workspace running on; one begun before waits, since
	// an earlier ask may have reached the node.
	if ws.RequestEndHolders && target.Wire < nodeapi.VersionSuspendHolders {
		if begun {
			current, err := c.alloc.Workspace(ctx, ws.ID)
			if err != nil {
				return err
			}

			return c.alloc.AbortSuspend(ctx, ws.ID, current.Epoch, gen.ID, true,
				fmt.Sprintf("its node speaks wire %d, below the %d a suspend ending the holders of its home is "+
					"sent at", target.Wire, nodeapi.VersionSuspendHolders))
		}

		c.log.Warn("a suspend ending the holders of its home waits: its node no longer speaks the wire that "+
			"carries it", "workspace", ws.ID, "compute", cmp.ID, "node", cmp.Node, "wire", target.Wire)

		return nil
	}

	// ITS KEY ON THE COMMAND ALONE (#514), made outside any transaction, before anything is
	// recorded of the suspend's home: a key that cannot be had now is a suspend asked again
	// next pass, with the same generation.
	var keyed nodeapi.WorkspaceCommand

	err = c.withGenerationKey(ctx, ws.ID, true, &keyed)

	switch {
	case errors.Is(err, ErrNoSealingKey) && begun:
		// NEVER ASKED, SO NOTHING STOPPED: a generation this pass began was never sent to a
		// node, so the suspend is undone and the workspace runs on. ONE BEGUN BEFORE may have
		// been sent by an earlier billet, which sent none with a key, and waits below for a
		// sealing key and its node's answer.
		current, cerr := c.alloc.Workspace(ctx, ws.ID)
		if cerr != nil {
			return cerr
		}

		return c.alloc.AbortSuspend(ctx, ws.ID, current.Epoch, gen.ID, true, err.Error())
	case err != nil:
		return fmt.Errorf("suspend of workspace %s waits for its generation key: %w", ws.ID, err)
	}

	// ITS OWNER'S HOME NAMED, so its node writes it back before the capture, keeping its
	// agent (#1316): sent only to a process that settles one, since an older one refuses a
	// suspend naming a home, and recorded as a destroy's is either way. A hint: one that
	// cannot be read now goes without, and what becomes of it is could-not-tell.
	home, err := c.namedHome(ctx, cmp, target.Wire)
	if err != nil {
		c.log.Warn("a suspend goes without naming its home, which could not be read", "compute", cmp.ID,
			"error", err)

		home = nil

		c.setHome(ctx, ws.ID, cmp, nodeapi.HomeUnanswered)
	}

	sent := home
	if target.Wire < nodeapi.VersionHomeSettle {
		sent = nil
	}

	c.homeUnanswered(ctx, ws.ID, cmp, sent)

	body := nodeapi.WorkspaceCommand{
		Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID, Generation: gen.ID, Home: sent,
		EndHolders: ws.RequestEndHolders,
	}

	body.GenerationKeyID, body.GenerationKey = keyed.GenerationKeyID, keyed.GenerationKey

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceSuspend, body,
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider})
	if err != nil {
		// A DELIVERY NOT ANSWERED is asked again at the same pace: its node may be carrying it out.
		next := c.paceSuspend(ws.ID, gen.ID)

		return fmt.Errorf("%w; asked again from %s", err, next.UTC().Format(time.RFC3339))
	}

	// WHAT THE NODE SAID IS RECORDED AND LOGGED BELOW, and never with the key it was sent.
	res.Error = scrubbedCommand(res.Error, body)

	// AN ANSWER THAT PROVED NO STOP IS PACED BEFORE ANYTHING OF IT IS RECORDED, so a record that
	// fails, or evidence the ledger refuses, does not send the same suspend every pass; only a
	// proved stop, or an abort, clears it below.
	var next time.Time

	unsettled := !res.Workspace.Aborted && (!res.OK || res.Workspace.Generation == nil)
	if !res.Workspace.Aborted && (unsettled || !res.Workspace.Stopped) {
		next = c.paceSuspend(ws.ID, gen.ID)
	}

	// THE HOLDERS ITS GUEST ENDED ARE GONE, whatever became of the suspend (#514 (d)): recorded on
	// its generation by the first answer naming them, before anything else is recorded of it.
	if ended := holdersFrom(res.Workspace.EndedHolders); ended != nil {
		if err := c.alloc.RecordGenerationEnded(ctx, gen.ID, *ended); err != nil {
			return err
		}
	}

	if res.Workspace.Aborted {
		delete(c.suspendPaces, ws.ID)

		// AN ABORTED SUSPEND STOPPED NOTHING: what its home held before is what it holds.
		c.keepHome(ctx, ws)

		current, err := c.alloc.Workspace(ctx, ws.ID)
		if err != nil {
			return err
		}

		// A SUSPEND REFUSED BECAUSE ITS VMM ENDED (#1798) leaves its workspace needing recovery, never
		// running on nothing: its compute is then stopped on proof by the compute's own pass.
		resumed := !res.Workspace.Ended || target.Wire < nodeapi.VersionVMMEnded

		if err := c.alloc.AbortSuspendHeld(ctx, ws.ID, current.Epoch, gen.ID, resumed, res.Error,
			holdersFrom(res.Workspace.Holders)); err != nil {
			return err
		}

		// WHY ITS GUEST REFUSED IT IS READ ONLY FROM A PROCESS AT THE WIRE THAT CARRIES IT (#1682).
		why := ""
		if target.Wire >= nodeapi.VersionSuspendAgentBusy {
			why = res.Workspace.AbortedFor
		}

		// A GUEST NOT READY ONLY FROM A PROCESS AT THE WIRE THAT NAMES IT (#2186).
		if why == nodeapi.AbortedForGuest && target.Wire < nodeapi.VersionSuspendGuestNotReady {
			why = ""
		}

		c.noteSuspendRefused(ctx, ws, why)

		return nil
	}

	if unsettled {
		// COULD-NOT-TELL: asked again with the same generation, which the node answers
		// idempotently, at the pace set above, which grows while it goes on not answering.
		return fmt.Errorf("suspend on %s did not answer, asked again from %s: %s", cmp.Node,
			next.UTC().Format(time.RFC3339), res.Error)
	}

	ev := *res.Workspace.Generation

	if gen.State == workspace.GenerationWriting {
		evidence := workspace.GenerationEvidence{
			Workspace: ev.Workspace, Generation: ev.Generation, Source: ev.Source, Fingerprint: ev.Fingerprint,
			Record: ev.Record, State: ev.State, Memory: ev.Memory, SystemSnap: ev.SystemSnap, VolumeSnap: ev.VolumeSnap,
		}

		// EVIDENCE CARRYING THE KEY IT WAS SENT IS NEVER RECORDED (#514): refused as any
		// evidence the ledger refuses, and quoted nowhere.
		var err error
		if echoesKey(evidence, body.GenerationKey) {
			err = fmt.Errorf("%w: the node's evidence carries the generation key it was sent", alloc.ErrEvidenceRefused)
		} else {
			err = c.alloc.CompleteGeneration(ctx, gen.ID, evidence)
		}

		if err != nil {
			// EVIDENCE THE LEDGER REFUSES IS NO GENERATION, and a VMM the node proved
			// stopped is still gone: it is released on that proof, which leaves the
			// generation unwritten and the workspace needing recovery, rather than held
			// charged for a VMM that is not there. Any other failure is asked again.
			if !errors.Is(err, alloc.ErrEvidenceRefused) || !res.Workspace.Stopped {
				return err
			}

			c.log.Warn("a suspend's evidence was refused and its VMM stopped; the workspace needs recovery",
				"workspace", ws.ID, "generation", gen.ID, "error", err)
		}
	}

	// A CAPTURE WHOSE STOP WAS NOT PROVED is asked again at the pace set above: its node's stop may
	// go on failing, and would be asked every pass.
	if !res.Workspace.Stopped {
		return nil
	}

	delete(c.suspendPaces, ws.ID)

	if err := c.recordHome(ctx, ws.ID, cmp, home, target.Wire, res.Workspace); err != nil {
		return err
	}

	return c.alloc.MarkComputeGone(ctx, cmp.ID, cmp.Epoch, workspace.ProofTeardownStopped, "")
}

// destroy stops every compute a workspace being destroyed holds, each released on
// its own proof, and then discards its storage on the hosts that hold it.
func (c *Controller) destroy(ctx context.Context, ws workspace.Workspace) error {
	computes, err := c.alloc.WorkspaceComputesOf(ctx, ws.ID)
	if err != nil {
		return err
	}

	charged := false

	var errs []error

	for idx := range computes {
		cmp := &computes[idx]
		if !cmp.Phase.Charged() {
			continue
		}

		charged = true

		if err := c.Stop(ctx, *cmp); err != nil {
			errs = append(errs, err)
		}
	}

	if charged {
		return errors.Join(errs...)
	}

	gens, err := c.alloc.Generations(ctx, ws.ID)
	if err != nil {
		return err
	}

	byNode := map[string][]string{}
	for idx := range gens {
		g := &gens[idx]
		byNode[g.Node] = append(byNode[g.Node], g.ID)
	}

	volumeNode, store := "", ""
	if len(computes) > 0 {
		volumeNode, store = computes[len(computes)-1].Node, computes[len(computes)-1].StoreID
	}

	// SETTLED WITHOUT A DISCARD ONLY ON A PROOF THE LEDGER HOLDS (#1085), which
	// FinishDestroy reads in its own transaction and refuses while a host of the store
	// remains, which is then asked to discard: no start of it was ever handed to a host,
	// so it has no checkout; or its store is acknowledged lost, and the discard is never
	// performed. A generation is settled by a discard alone.
	if len(gens) == 0 {
		if settled, err := c.settleWithoutDiscard(ctx, ws, store); settled || err != nil {
			return err
		}
	}

	// THE CHECKOUT IS DISCARDED BY A HOST OF ITS STORE (#1085): one whose last host now
	// registers another store is asked of a host of its own, and the discard names the
	// store either way, so a host that moved since is refused rather than believed.
	if c.discardsElsewhere(ctx, volumeNode, store) && len(byNode[volumeNode]) == 0 {
		if other, ok := c.discardHost(ctx, store, discardWire(nil)); ok {
			delete(byNode, volumeNode)
			volumeNode = other
		}
	}

	if volumeNode != "" {
		if _, ok := byNode[volumeNode]; !ok {
			byNode[volumeNode] = nil
		}
	}

	for node, ids := range byNode {
		if _, ok := c.wire.WorkspaceTargetOf(node); !ok {
			// A HOST AN OPERATOR DECOMMISSIONED TOOK ITS GENERATIONS' FILES WITH IT, on the
			// operator's word; their disks, and the volume, live in the store, so another host of
			// that store discards them (#514).
			gone, err := c.alloc.NodeDecommissioned(ctx, node)
			if err != nil || !gone {
				return err
			}

			other, ok := c.discardHost(ctx, computes[len(computes)-1].StoreID, discardWire(ids))
			if !ok {
				return nil
			}

			node = other
		}

		res, _, err := c.Ask(ctx, node, nodeapi.CommandWorkspaceDiscard, nodeapi.WorkspaceCommand{
			Workspace: ws.ID, Volume: ws.Volume, Generations: ids, Store: store,
		}, nodeplane.WorkspaceDispatch{MinWire: discardWire(ids)})
		if err != nil {
			return err
		}

		if !res.OK {
			return fmt.Errorf("discard its storage on %s: %s", node, res.Error)
		}
	}

	return c.alloc.FinishDestroy(ctx, ws.ID, ws.Epoch, workspace.DestroyDiscarded)
}

// discardWire is the oldest wire a discard naming generations is sent at (#514): one that names
// any only at the wire that removes them, since a node below it would answer the volume
// discarded and leave every generation's disks.
func discardWire(generations []string) int {
	if len(generations) > 0 {
		return max(nodeapi.VersionWorkspaceStore, nodeapi.VersionSealedSuspends)
	}

	return nodeapi.VersionWorkspaceStore
}

// computes starts every compute lease placed for a workspace, asks again of one
// whose start was not proved either way, finishes a start that ran, and stops a
// builder or a compute nothing is waiting for.
func (c *Controller) computes(ctx context.Context) error {
	open, err := c.alloc.OpenWorkspaceComputes(ctx)
	if err != nil {
		return err
	}

	var errs []error

	ids := make(map[string]bool, len(open))

	for idx := range open {
		cmp := &open[idx]
		ids[cmp.ID] = true

		if err := c.compute(ctx, *cmp); err != nil {
			errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
		}
	}

	c.Forget(ids)

	return errors.Join(errs...)
}

// microVMImageHelp is where the docs list why a Lambda MicroVM image does not build, held to the
// page's heading by a test.
const microVMImageHelp = "https://billet.readthedocs.io/en/latest/deploying/aws-lambda-microvm.html" +
	"#when-an-image-does-not-build"

// endedDetail is a golden's failure whose builder its host proved ended before its capture. A
// lambda-microvm builder is no VMM but its image, whose build says why itself (said, #2459) where its
// log was read; its detail says where the likeliest causes are listed either way.
func endedDetail(provider config.ProviderKind, said bool) string {
	switch {
	case provider == config.ProviderLambdaMicroVM && said:
		return "its image did not build, as its host proved; the end of its build's own log is kept as its build " +
			"output, and the likeliest causes are at " + microVMImageHelp
	case provider == config.ProviderLambdaMicroVM:
		return "its image did not build, or was deleted, before it was captured, as its host proved; its build's own " +
			"log could not be read, or held nothing billet may show; the likeliest causes are at " + microVMImageHelp
	}

	return "its builder's VMM ended by itself before it was captured, as its host proved"
}

// endedOutput is what an ended lambda-microvm builder's build said, as its node reads it from the
// build's own log (#2459): the build's word, made text and held to the rule every build's output is
// (keptOutput), which decides nothing. Empty where its node answers none, or cannot be asked now: the
// golden fails either way, and its node then leaves the log to expire.
func (c *Controller) endedOutput(ctx context.Context, b workspace.Compute) string {
	if b.Provider != config.ProviderLambdaMicroVM {
		return ""
	}

	askCtx, cancel := context.WithTimeout(ctx, heldAskBound)
	defer cancel()

	res, _, err := c.Ask(askCtx, b.Node, nodeapi.CommandGoldenHeld,
		nodeapi.WorkspaceCommand{Compute: b.ID, Provider: b.Provider},
		nodeplane.WorkspaceDispatch{Incarnation: b.HolderIncarnation, Provider: b.Provider,
			MinWire: nodeapi.VersionBuildOutput})
	if err != nil || !res.OK || res.Workspace == nil || res.Workspace.Hold == nil ||
		res.Workspace.Hold.State != nodeapi.HoldUnfit {
		c.log.Warn("could not ask what a golden's failed image build said", "builder", b.ID, "node", b.Node,
			"error", resultErr(res, err))

		return ""
	}

	output, withheld := keptOutput(nodeapi.OutputText([]byte(res.Workspace.Hold.Output)), nil, false)
	if withheld {
		c.log.Warn("what a golden's failed image build said is withheld, since it could carry a token",
			"builder", b.ID, "node", b.Node)
	}

	return output
}

func (c *Controller) compute(ctx context.Context, cmp workspace.Compute) error {
	// A BROWSER SESSION'S VMM IS ITS OWN CONTROLLER'S (internal/browserctl, #1022), which
	// starts, stops and proves it gone on a loop of its own: nothing a workspace's pass
	// decides is about it.
	if cmp.Kind == workspace.KindBrowserSession {
		return nil
	}

	if cmp.Kind == workspace.KindGoldenBuild {
		var ended bool

		if cmp.Phase == workspace.PhaseRunning {
			gone, proved, err := c.Observe(ctx, cmp)
			if err != nil || gone {
				return err
			}

			ended = proved
		}

		g, err := c.alloc.Golden(ctx, cmp.GoldenID)
		if err != nil {
			return err
		}

		// A BUILDER PROVED ENDED WHILE ITS GOLDEN BUILDS (#1801) can never be captured, and nothing
		// else times a build out: its golden fails, and the builder is stopped here, released only
		// on its teardown's proof. A capture leaves its guest paused, which is not ended; a
		// publishing golden stops its builder itself.
		if ended && g.State == workspace.GoldenBuilding && g.BuilderCompute == cmp.ID {
			c.log.Warn("a golden's builder ended by itself before it was captured, as its host proved; the build "+
				"fails and its builder is stopped", "golden", g.ID, "builder", cmp.ID, "node", cmp.Node,
				"provider", cmp.Provider)

			output := c.endedOutput(ctx, cmp)

			if err := c.alloc.FailGoldenWithOutput(ctx, g.ID, workspace.GoldenBuilding,
				endedDetail(cmp.Provider, output != ""), output); err != nil {
				return err
			}

			return c.Stop(ctx, cmp)
		}

		if g.State != workspace.GoldenBuilding && g.State != workspace.GoldenPublishing {
			return c.Stop(ctx, cmp)
		}

		return nil
	}

	ws, err := c.alloc.Workspace(ctx, cmp.WorkspaceID)
	if err != nil {
		return err
	}

	// A SUSPENDING WORKSPACE'S VMM IS THE SUSPEND'S TO PROVE GONE: its generation is
	// made eligible by the proof the suspend's own answer carries, and an absence
	// proved here would invalidate a generation written but not yet acknowledged.
	// AND A GUARDED REMOVAL'S VMM IS ITS REMOVAL'S TO PROVE GONE (#1039): its node answers
	// whether it stopped it on a saved checkout, which an absence proved here would record
	// as a VMM ended for no reason, the workspace then needing recovery. (Presence asks only
	// a node registered here, as the removal does; a host that never comes back is ended by
	// an operator's assertion, as any workspace's is.)
	if cmp.Phase == workspace.PhaseRunning && ws.State != workspace.StateSuspending && !ws.GuardedRemoval() {
		gone, ended, err := c.Observe(ctx, cmp)
		if err != nil || gone {
			return err
		}

		// ONLY ITS WORKSPACE'S CURRENT VMM, AND NEVER WHILE IT IS BEING DESTROYED: any other is
		// stopped below as it always was, and a destroy stops its own.
		if ended && ws.CurrentCompute == cmp.ID && ws.State != workspace.StateDestroying && !ws.State.Terminal() {
			return c.vmmEnded(ctx, ws, cmp)
		}
	} else {
		c.ForgetAbsence(cmp.ID)
	}

	switch {
	case ws.State == workspace.StateDestroying:
		return nil
	case cmp.Phase == workspace.PhaseStopping:
		return c.Stop(ctx, cmp)
	case ws.State.Terminal() || ws.CurrentCompute != cmp.ID:
		return c.Stop(ctx, cmp)
	case ws.State == workspace.StateSuspending:
		return nil
	}

	if cmp.Phase == workspace.PhaseRunning {
		if ws.State == workspace.StateCreating || ws.State == workspace.StateResuming {
			return c.alloc.FinishStart(ctx, ws.ID, ws.Epoch, cmp.ID)
		}

		return nil
	}

	if cmp.Phase != workspace.PhasePlaced && cmp.Phase != workspace.PhaseLaunching {
		return nil
	}

	// A START SENT WHOSE OWNER ASKED ITS REMOVAL WITHOUT DISCARD IS THE REMOVAL'S (#1428), as a
	// running VMM is: its node answers whether it stopped it on a saved checkout, and a start sent
	// again, a find or a stop here would race that answer.
	if ws.State == workspace.StateCreating && cmp.Phase == workspace.PhaseLaunching && ws.GuardedRemoval() {
		return nil
	}

	// A RESUME IS NEVER SENT TWICE. One sent before may have begun loading its
	// generation even though its answer was lost, and a generation runs at most once,
	// so the host is asked only whether the VMM runs: if it does, the resume
	// succeeded; if it positively does not, the VMM is stopped and released on proof
	// and the workspace needs recovery, its generation used.
	if ws.State == workspace.StateResuming && cmp.Phase == workspace.PhaseLaunching {
		return c.resumeAnswerLost(ctx, ws, cmp)
	}

	// A RESUMED START IS JUDGED FIRST, before anything else can end it: one a host took is
	// held while its process cannot be told, never stopped through that process.
	if ended, err := c.resumeOnlyWhereTold(ctx, ws, cmp); ended || err != nil {
		return err
	}

	// A RESUME ITS HOST KEEPS NOT ATTEMPTING WAITS ITS TURN BEFORE ANYTHING IS PREPARED FOR IT
	// (#1687's follow-up): its key, its token, its secrets and its home are each asked only for an
	// ask that is sent.
	if ws.State == workspace.StateResuming && c.StartHeld(cmp) {
		return nil
	}

	// A START A REFUSAL HOLDS WAITS ITS PACE WHOLE (#1428): nothing of it is minted, opened or
	// made, nor its host asked, more often than its hold asks its host.
	if held, ok := c.heldRefused[cmp.ID]; ok && cmp.Phase == workspace.PhaseLaunching &&
		c.now().Sub(held.asked) < c.findEvery {
		return nil
	}

	network, refused, err := c.startNetwork(ctx, ws)
	if err != nil {
		return err
	}

	// A RESUME NO HOST WAS HANDED WAITS (#1447), as one the gate holds before its claim does: a
	// configuration narrowed between its claim and its dispatch would otherwise end it, sending the
	// workspace to recovery with a generation no host was asked to load, which the configuration
	// widened again resumes.
	if refused != nil && ws.State == workspace.StateResuming && cmp.Phase == workspace.PhasePlaced {
		return c.resumeNarrowed(ctx, ws, cmp, refused)
	}

	if refused != nil {
		return c.refuseStart(ctx, ws, cmp, fmt.Errorf("workspace %s cannot be started: %w", ws.ID, refused))
	}

	// A WAIT ON THE CONFIGURATION THAT PASSED IS FORGOTTEN, never said on: what holds the start next says
	// its own reason, a not-attempted one's said again.
	if c.narrowedSaid[cmp.ID] {
		if err := c.alloc.ForgetStartWaiting(ctx, ws.ID); err != nil {
			return fmt.Errorf("forget workspace %s's resume waiting on its configuration: %w", ws.ID, err)
		}

		c.forgetSaid(cmp.ID)
		delete(c.narrowedSaid, cmp.ID)
	}

	// A FULL WORKSPACE'S LIST IS EVERY PUBLIC DESTINATION, AND THE HOST'S NETWORKS AND THE
	// OPERATOR'S DENY LIST ARE REFUSED TO EVERY WORKSPACE (#1320), which only a process at
	// VersionWorkspacePublic does, so none is placed below it (alloc.WorkspaceWireVersion). A
	// start whose host's process went older since waits for one that is not when it carries
	// what an older one would misread: a full level, started as a list of nothing, or a deny
	// list, dropped leniently.
	full := network.Level.Effective() == config.EgressFull
	deny := c.denied()
	needsPublicWire := full || len(deny) > 0

	body := nodeapi.WorkspaceCommand{
		Workspace: ws.ID, Volume: ws.Volume, Owner: ws.Owner, Organisation: ws.Organisation,
		Repository: ws.Repository, Store: cmp.StoreID,
		Network: &nodeapi.WorkspaceNetwork{Allow: network.Allow, PreviewPorts: network.PreviewPorts,
			Previews: c.previewURLs(ws.ID, network.PreviewPorts), Public: full, Deny: slices.Clone(deny)},
	}

	var kind nodeapi.CommandKind

	// fromBase is a create restored from the deployment's base golden (#1588).
	var fromBase bool

	switch ws.State {
	case workspace.StateResuming:
		gen, err := c.alloc.Generation(ctx, cmp.GenerationID)
		if err != nil {
			return err
		}

		g, err := c.alloc.Golden(ctx, ws.GoldenID)
		if err != nil {
			return err
		}

		kind = nodeapi.CommandWorkspaceResume
		body.Image, body.VCPU, body.Memory = g.Image, g.VCPU, g.Memory
		body.GenerationEvidence = generationEvidence(gen.Evidence)

	case workspace.StateCreating:
		g, err := c.alloc.Golden(ctx, ws.GoldenID)
		if err != nil {
			return err
		}

		// A FETCH IS ASKED ONLY FOR A START NOT YET HANDED TO ITS HOST, OF A GOLDEN ITS
		// STORE SHARES. One already handed over is answered by the host itself (already
		// started, or the golden absent, which refuses it), and an unshared golden has
		// no copy in the store to fetch: neither may wait on a fetch that cannot happen.
		if cmp.Phase == workspace.PhasePlaced && g.Shared {
			if ready, err := c.EnsureGolden(ctx, cmp.Node, g); err != nil || !ready {
				return err
			}
		}

		kind = nodeapi.CommandWorkspaceLaunch
		body.Image, body.VCPU, body.Memory = g.Image, g.VCPU, g.Memory
		body.Snapshot, body.Golden = g.Snapshot, goldenEvidence(g)
		fromBase = g.Kind == workspace.GoldenBase

		// A RECOVERED FORK STARTS AS ANY LAUNCH (#1688): its checkout is its own already, and the
		// view it was copied from is long gone.
		if ws.ForkedFrom != "" && !ws.Recovering() {
			view, ready, err := c.forkView(ctx, ws)
			if err != nil || !ready {
				return err
			}

			kind = nodeapi.CommandWorkspaceFork
			body.View, body.ViewWorkspace, body.ViewSnap, body.Branch = view.ID, view.WorkspaceID, view.Snap, ws.Branch
		}

	default:
		return nil
	}

	// ITS REPOSITORY TOKEN, MINTED ONLY NOW (#1001): once the golden and the fork's view
	// are ready, so no token is minted for a start that then waits on either, and only
	// for a host that can take it. A start GitHub has not answered about waits for it; one
	// whose owner GitHub refused goes ahead without one, and says so.
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil
	}

	// THE PROCESS READ NOW DECIDES THE START, as it decides what the start carries: one that
	// went older since the check above holds the start for the next pass to judge, before
	// anything is minted for it.
	if c.resumesConversation(ws) && ws.State == workspace.StateCreating && target.Wire < ResumeWire {
		return nil
	}

	if needsPublicWire && target.Wire < nodeapi.VersionWorkspacePublic {
		c.log.Warn("a workspace's start waits for its host's node to apply a full egress or the deny list",
			"workspace", ws.ID, "node", cmp.Node, "wire", target.Wire)

		return nil
	}

	// A CREATE FROM THE BASE GOLDEN ONLY TO A PROCESS THAT RUNS ITS SETUP (#1588), held here
	// before anything is minted for it: its placement chose a host at that wire, and one that
	// registered older since waits for the next pass.
	if fromBase && kind == nodeapi.CommandWorkspaceLaunch && target.Wire < nodeapi.VersionWorkspaceSetup {
		c.log.Warn("a create from the base golden waits for its host's node to run its repository's setup",
			"workspace", ws.ID, "node", cmp.Node, "wire", target.Wire)

		return nil
	}

	// A RESUME ONLY TO A PROCESS THAT OPENS A SEALED GENERATION (#514): one registered lower
	// since placement waits, its generation held, and nothing is unwrapped or minted for it.
	if kind == nodeapi.CommandWorkspaceResume {
		if target.Wire < nodeapi.VersionSealedSuspends {
			return nil
		}

		// A RESUME WAITS FOR ITS KEY, holding its generation, as it waits for its home: it
		// runs at most once, and a key that cannot be had now may be had next pass. ONE
		// THAT HAS NONE NEVER OPENS, and its start is ended.
		switch err := c.withGenerationKey(ctx, ws.ID, false, &body); {
		case errors.Is(err, ErrNoGenerationKey):
			return c.endStart(ctx, cmp, fmt.Errorf("workspace %s cannot be resumed: %w", ws.ID, err))
		case err != nil:
			c.log.Warn("a resume waits: its workspace's generation key cannot be had", "workspace", ws.ID,
				"compute", cmp.ID, "error", err)

			return nil
		}
	}

	// A CREATE ASKED A TASK STARTS ONLY WHERE ITS AGENT IS TOLD IT (#1321): read on every
	// send of its launch, so a send again carries what the first did, and a ledger that
	// cannot say holds the start rather than starting an agent asked nothing.
	task, err := c.taskOf(ctx, ws, kind)
	if err != nil {
		return err
	}

	// A SCHEDULED RUN'S START ON A HOST BELOW THE WIRE THAT CARRIES ONE (#1321), placed before
	// this control plane: one never sent is ended in billet's own words, so its run says to
	// upgrade the host; one an older control plane sent before may run with what it was sent, so
	// it is asked again asking nothing, and its host answers what it holds.
	if task.Prompt != "" && target.Wire < nodeapi.VersionScheduledRuns {
		c.log.Warn("a scheduled run's start is on a host older than this control plane", "compute", cmp.ID,
			"node", cmp.Node, "wire", target.Wire, "needs", nodeapi.VersionScheduledRuns, "phase", cmp.Phase)

		if cmp.Phase == workspace.PhasePlaced {
			return c.alloc.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, workspace.NodeTooOldDetail, false)
		}

		task = agentTask{}
	}

	// A TASK RECORDED IN THE DEFAULT MODE BEFORE THIS CONTROL PLANE (#1321), which no run is
	// started in: one never sent is ended in billet's own words, so its run says to save the
	// schedule's mode; one sent before goes again asking nothing.
	if task.Prompt != "" && task.Mode == string(schedule.PermissionDefault) {
		if cmp.Phase == workspace.PhasePlaced {
			return c.alloc.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, workspace.ModeUnsavedDetail, false)
		}

		task = agentTask{}
	}

	// A DISPATCHED START NO LONGER REFUSED LEAVES ITS HOLD, which is said again if it is held
	// again (#1380). Below the receiver's wire a refused one is never asked what it became: a
	// different machine registered under its node's name could answer it absent, so it is
	// held, its secrets' removal carried by the renewal, until its node is upgraded or it is
	// removed.
	if !c.tokensOf(cmp.ID).refused {
		c.forgetHold(ctx, ws, cmp, c.heldDispatched)
	}

	deliveries, ready := c.startToken(ctx, ws, cmp, target)
	if !ready {
		return nil
	}

	// ITS SECRETS RIDE ITS TOKEN (#1008): the set when GitHub proved the owner and a token
	// goes with it, the empty set when the start goes ahead without one, and the start
	// waits when the set cannot be made now.
	proved := deliveries.Has(nodeapi.DeliveryRepositoryToken)

	// A RESUMED CONVERSATION IS NEVER CONTINUED BESIDE NOTHING OF ITS REPOSITORY: a create
	// that resumes one is cloned only beside a token, so one GitHub refused its owner is
	// ended, saying why.
	if ws.ConversationResumed && ws.State == workspace.StateCreating && !ws.Recovering() && !proved {
		return c.resumeWithoutClone(ctx, ws, cmp)
	}

	// NOR IS A SCHEDULED RUN'S AGENT ASKED ITS PROMPT BESIDE NOTHING OF ITS REPOSITORY
	// (#1321): one whose owner GitHub refused a token now would work, unattended, on a
	// checkout that holds nothing. A launch never sent is ended, saying why; one sent before,
	// whose answer is not known, may run with what it was sent, so it is never stopped here:
	// it is sent again asking nothing, and a guest that never had it starts asked nothing,
	// which its run fails.
	task, end := taskBesideToken(task, proved, cmp.Phase)
	if end {
		return c.endStart(ctx, cmp, fmt.Errorf("workspace %s's agent is to be asked a task, and GitHub gave its "+
			"owner no token for its repository, so it would be asked its task beside no checkout", ws.ID))
	}

	secrets, ready := c.secretsDelivery(ctx, ws, target, c.tokensOf(cmp.ID), proved)
	if !ready {
		return nil
	}

	if secrets != nil {
		deliveries = append(deliveries, *secrets)
	}

	// ITS OWNER'S HOME, MADE ONLY NOW (#513): a workspace never starts without it, so a
	// home that cannot be made now holds the start, and one that can never be made ends it.
	home, homeMade, ready, err := c.startHome(ctx, ws, cmp, target)

	switch {
	case err != nil && kind == nodeapi.CommandWorkspaceResume:
		// A RESUME HOLDS ITS GENERATION, which ending it would leave claimed by a start
		// that never ran: it waits, and goes on once its home can be made.
		c.log.Warn("a resume waits: its owner's home cannot be given", "workspace", ws.ID, "compute", cmp.ID,
			"reason", err)

		return nil
	case err != nil:
		return c.refuseStart(ctx, ws, cmp, err)
	}

	if !ready {
		return nil
	}

	// NEITHER REFUSAL HOLDS IT NOW: a hold left is forgotten, on the workspace too, and said again if
	// it holds again.
	c.forgetHold(ctx, ws, cmp, c.heldRefused)

	// WITH THE DIRECTORIES ITS HOME PERSISTS (#1339), on a launch or a fork to a process that
	// names them to its guest; below that wire the start goes as it did.
	var persisted bool
	if home, persisted = c.withHomePersist(home, kind, target.Wire); home != nil {
		deliveries = append(deliveries, *home)
	}

	body.Deliveries = deliveries

	// ITS NAME, FOR ITS AGENT'S REMOTE CONTROL TITLE, only to a process that reads it: one
	// a version behind takes the start as it did.
	if target.Wire >= nodeapi.VersionHomes {
		body.Name = ws.Name
	}

	// ITS OWNER'S GITHUB ID, which its host records and stamps on every view of its
	// checkout, so a fork is given only a view of its own owner's (#1150): only to a
	// process that reads it.
	if target.Wire >= nodeapi.VersionForkRefusals {
		body.OwnerID = ws.OwnerID
	}

	// ITS CONVERSATION (#1037), beside its name, which the node requires with it: begun
	// under billet's id, or resumed, by a launch or a fork, whose guest starts its agent. A
	// suspended workspace's resume restores the agent it ran, and is told nothing of it.
	if target.Wire >= nodeapi.VersionHomes && ws.Conversation != "" && ws.Name != "" &&
		kind != nodeapi.CommandWorkspaceResume {
		body.AgentConversation, body.AgentResume = ws.Conversation, launchResumes(ws)
	}

	// A CREATE'S CLONE (#1150), asked only of a process that carries one and only beside a
	// token, which proves the repository is the one the workspace was created for; the
	// fork's copy is its view's. Why none is asked is recorded once the start is proved,
	// and only for a compute no host was asked to start before this, since an earlier
	// attempt may have carried a clone its guest is running.
	var noClone workspace.CloneRefusal

	firstSend := cmp.Phase == workspace.PhasePlaced

	if ws.State == workspace.StateCreating {
		body.Clone, noClone = cloneFor(ws, target, proved)
	}

	// A CREATE FROM THE DEPLOYMENT'S BASE GOLDEN RUNS ITS REPOSITORY'S SETUP (#1588), asked
	// with its clone and only of a process at the wire that carries it, read again at its
	// dispatch: one older would drop the ask unread, and the create's placement never chose
	// one.
	setup := fromBase && body.Clone != nil
	if setup {
		body.Clone.Setup = true
	}

	// A START GOING ON WITH A KEPT CONVERSATION (a resumed create, or a recovery of one its home
	// kept, which its launch asks begun under its id) GOES ONLY TO A PROCESS AT ResumeWire, which
	// mounts the home it is kept in; and a full or denied start only to
	// one at VersionWorkspacePublic, read again at its dispatch: one that registered older since
	// the checks above takes nothing.
	minWire := 0
	if c.resumesConversation(ws) && ws.State == workspace.StateCreating {
		minWire = ResumeWire
	}

	// ITS TASK BESIDE THE CONVERSATION ITS LAUNCH BEGINS (#1321), and only to a process at the
	// wire that carries it, read again at its dispatch.
	switch {
	case task.Prompt != "" && body.AgentConversation != "" && !body.AgentResume:
		body.AgentPrompt, body.AgentPermissionMode = task.Prompt, task.Mode
		minWire = max(minWire, nodeapi.VersionScheduledRuns)
	case task.Prompt != "" && cmp.Phase == workspace.PhasePlaced:
		// A TASK NO CONVERSATION BEGINS BESIDE is never dropped silently: a launch never sent
		// is ended, and one sent before goes again as it is, asking nothing.
		return c.endStart(ctx, cmp, fmt.Errorf("workspace %s's task has no conversation its launch begins to "+
			"ask it in", ws.ID))
	}

	// A LIST TO PERSIST ONLY TO A PROCESS THAT NAMES IT TO ITS GUEST, read again at its dispatch:
	// one that registered older since is sent nothing, and the next pass sends it without one.
	if persisted {
		minWire = max(minWire, nodeapi.VersionHomePersist)
	}

	if needsPublicWire {
		minWire = max(minWire, nodeapi.VersionWorkspacePublic)
	}

	if setup {
		minWire = max(minWire, nodeapi.VersionWorkspaceSetup)
	}

	res, started, err := c.StartAt(ctx, cmp, kind, body, minWire)

	// A FORK WHOSE COPY ITS HOST REFUSED FOR GOOD is destroyed on a request recorded in its
	// name, saying why, never asked again (#1150): its compute is stopped on the destroy's
	// own proof, as any workspace's is.
	if refused, ok := errors.AsType[*ForkRefused](err); ok && kind == nodeapi.CommandWorkspaceFork {
		c.log.Warn("a fork's copy was refused for good; the fork is destroyed", "workspace", ws.ID, "compute", cmp.ID,
			"reason", string(refused.Reason))

		return errors.Join(err, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy,
			"billet: its checkout could not be copied from its source's: "+string(refused.Reason)))
	}

	if err != nil || !started {
		return err
	}

	c.startedWithToken(ctx, ws, cmp, deliveries, res)
	c.startedWithHome(cmp, deliveries, homeMade, target.Incarnation)
	c.homePersistStarted(ctx, ws, kind, home != nil, persisted, target.Wire, firstSend, res)

	// ITS CONVERSATION IS IN ITS OWNER'S HOME (#1037): a launch or fork the node accepted
	// carried the home beside the conversation, and the node attaches the home before it
	// starts anything or refuses the start. A suspended workspace's resume proves nothing
	// of where its agent began. Recorded though the pass ends; one not recorded leaves the
	// conversation unresumable, the safe side, and said as never proved.
	//
	// ONLY FROM A START NO HOST WAS HANDED BEFORE: one asked again after a lost answer may
	// find a VMM its first send started, whose guest read that send's metadata, which may
	// have named no home.
	if backend := c.homeBackend(deliveries); backend != "" && ws.ConversationHome == "" && firstSend &&
		body.AgentConversation != "" && kind != nodeapi.CommandWorkspaceResume {
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		err := c.alloc.SetConversationHome(recordCtx, ws.ID, backend)

		cancel()

		if err != nil {
			c.log.Warn("could not record that a workspace's conversation is in its owner's home; it cannot be "+
				"resumed elsewhere", "workspace", ws.ID, "error", err)
		}
	}

	if noClone != "" && firstSend {
		// RECORDED THOUGH THE PASS ENDS, as a start nothing acted on is: the start is proved.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		err := c.alloc.SetWorkspaceClone(recordCtx, ws.ID, workspace.CloneRefused, noClone)

		cancel()

		if err != nil {
			c.log.Warn("could not record why a workspace's start asked no clone; its host is asked once it can say",
				"workspace", ws.ID, "reason", string(noClone), "error", err)
		}
	}

	current, err := c.alloc.Workspace(ctx, ws.ID)
	if err != nil {
		return err
	}

	return c.alloc.FinishStart(ctx, ws.ID, current.Epoch, cmp.ID)
}

// homeBackend is the home deliveries carry, as a conversation's proof names it, empty for
// none. A CephFS home's key names its volume and not its group, so it is named by the
// homes this controller made it from, on the volume the key names, and by its backend
// alone, which never resumes, on any other.
func (c *Controller) homeBackend(deliveries nodeapi.WorkspaceDeliveries) string {
	for _, d := range deliveries {
		if d.Kind != nodeapi.DeliveryHome || d.Home == nil {
			continue
		}

		switch h := homesOf(c.cfg); {
		case d.Home.EFS != nil:
			return HomeIdentity(d.Home.Backend, d.Home.EFS.Region, d.Home.EFS.FileSystem)
		case d.Home.Ceph != nil && h != nil && h.Backend == config.HomesCephFS && h.CephFS != nil &&
			d.Home.Ceph.FS == h.CephFS.FS:
			return configuredHome(h)
		default:
			return HomeIdentity(d.Home.Backend, "", "")
		}
	}

	return ""
}

// resumeOnlyWhereTold holds back a create that resumes a conversation from a start that
// cannot resume it (#1037): one in a home other than the one the conversation is kept in,
// since the deployment's homes changed since the create, or through a process older than
// ResumeWire, which starts its agent on a conversation of its own or clones it no
// checkout. A start no host was handed is ended, saying why, before anything is fetched
// or minted for it. One a host already took is held, never stopped: its process may be
// one that replaced the one it went to and cannot revoke a home key the start was given,
// or its home may be one this controller no longer knows how to let go of. It is held
// until a process that can be told registers and the deployment gives that home again. A
// suspended workspace's resume restores an agent already running, and is asked nothing
// here.
func (c *Controller) resumeOnlyWhereTold(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) (
	bool, error,
) {
	if !ws.ConversationResumed || ws.State != workspace.StateCreating {
		return false, nil
	}

	// THE HOME ITS CONVERSATION IS KEPT IN, which the deployment may give no more since the
	// create: a start that would mount another, or none, never resumes it.
	var why error

	// NONE NEEDED MATCHES NONE GIVEN NEVER: a resume names its home.
	if have := configuredHome(homesOf(c.cfg)); ws.ResumeHome == "" || have != ws.ResumeHome {
		why = fmt.Errorf("workspace %s resumes a conversation kept in a %s home, and this deployment now gives its "+
			"workspaces %s", ws.ID, homeKind(ws.ResumeHome), homesGiven(homesOf(c.cfg)))

		c.log.Warn("a resumed start's home is not the deployment's", "workspace", ws.ID, "needs", ws.ResumeHome,
			"gives", configuredHome(homesOf(c.cfg)))
	}

	// olderWire says the refusal is the host's process being older than ResumeWire, never its home.
	olderWire := false

	if why == nil {
		target, ok := c.wire.WorkspaceTargetOf(cmp.Node)

		// A HOST WITH NO PROCESS REGISTERED holds the start, taken or not, since nothing else
		// may end it meanwhile (a narrowed network would end it for good while it cannot be
		// sent), and the next process to register is judged when it does.
		if !ok {
			return true, nil
		}

		if target.Wire >= ResumeWire {
			// A WAIT FOR ITS NODE THAT PASSED IS FORGOTTEN, never said on.
			if c.waitedResumes[cmp.ID] {
				if err := c.alloc.ForgetStartWaiting(ctx, ws.ID); err != nil {
					return true, fmt.Errorf("forget workspace %s's create waiting for its node: %w", ws.ID, err)
				}

				delete(c.waitedResumes, cmp.ID)
			}

			return false, nil
		}

		// THE OWNER IS TOLD WHY, never which host: the host is the log's.
		why = fmt.Errorf("workspace %s resumes a conversation, and its host speaks wire %d, older than %d, so its "+
			"agent could not be told to resume it beside a clone of its branch", ws.ID, target.Wire, ResumeWire)
		olderWire = true
	}

	// A START THAT WOULD WAIT FOR A NEWER PROCESS ANYWAY WAITS HERE TOO (#1471): one carrying a full level or
	// a deny list waits for a process at VersionWorkspacePublic (#1320) rather than ending, so a process
	// older than both floors, the replacement of the one it was placed on, never ends what the newer floor
	// would hold. No host was handed it, and nothing of it reaches the network.
	if olderWire && cmp.Phase == workspace.PhasePlaced {
		carries, err := c.carriesPublic(ctx, ws)

		switch {
		case err != nil:
			// COULD NOT TELL, which holds it for the next pass, never ends it.
			return true, err
		case carries:
			if !c.waitedResumes[cmp.ID] {
				if err := c.alloc.NoteStartWaiting(ctx, ws.ID, cmp.ID, "its host's node is older than a start that "+
					"resumes a conversation needs; it starts once its node is upgraded again", c.now()); err != nil {
					return true, fmt.Errorf("record workspace %s's create waiting for its node: %w", ws.ID, err)
				}

				c.waitedResumes[cmp.ID] = true

				c.log.Warn("a start that resumes a conversation waits for its host's node to be upgraded again",
					"compute", cmp.ID, "node", cmp.Node, "reason", why)
			}

			return true, nil
		}
	}

	if cmp.Phase == workspace.PhasePlaced {
		return true, c.endStart(ctx, cmp, why)
	}

	// SAID ONCE A COMPUTE, not at every pass it stays held.
	if !c.heldResumes[cmp.ID] {
		c.heldResumes[cmp.ID] = true

		c.log.Warn("a start that resumes a conversation, already handed to its host, is held, never stopped "+
			"through a process or a home that cannot settle it", "compute", cmp.ID, "node", cmp.Node, "reason", why)
	}

	return true, nil
}

// carriesPublic says whether ws's start carries what only a process at VersionWorkspacePublic applies (the
// operator's deny list, or a full level), so that one older waits for it (#1320), or an error for a network
// that could not be told, which its caller holds on. A start its network refuses says no: it is ended.
func (c *Controller) carriesPublic(ctx context.Context, ws workspace.Workspace) (bool, error) {
	if len(c.denied()) > 0 {
		return true, nil
	}

	network, refused, err := c.startNetwork(ctx, ws)
	if err != nil {
		return false, err
	}

	return refused == nil && network.Level.Effective() == config.EgressFull, nil
}

// resumeWithoutClone ends a resumed create's start that would carry no clone, since GitHub
// gave its owner no repository token (#1037): refused while no host was handed it; once one
// was, settled by what its host says (dispatchedStartAnswerLost, #1380), never stopped on
// the refusal alone.
func (c *Controller) resumeWithoutClone(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) error {
	why := fmt.Errorf("workspace %s resumes a conversation, and GitHub gave its owner no token for its "+
		"repository, so its checkout could not be cloned for the conversation to go on in", ws.ID)

	// A START ALREADY SENT IS NEVER ENDED ON A REFUSAL (#1380): its guest may have cloned its
	// checkout and started its agent before the answer was lost, and the refusal says
	// nothing of that. Its owner's access is taken by the removal of its secrets and the
	// revocation of its token (renewTokens); what the start became is its host's to say.
	if cmp.Phase == workspace.PhaseLaunching {
		return c.dispatchedStartAnswerLost(ctx, ws, cmp, why)
	}

	return c.endStart(ctx, cmp, why)
}

// dispatchedStartAnswerLost settles a create whose start was sent, its answer lost, that
// must not be sent again now (a resumed conversation its owner GitHub refused), by what its
// host says: a VMM executing is held, launching, and one found stopped, or none, is ended as
// endStart ends it. A VMM executing is NOT a start that finished: a create's fork runs, and
// is found running, once it is released, before its secrets, its home, its checkout and its
// clone are given it, so it is never recorded running here; its secrets are removed and its
// tokens revoked by the renewal (renewTokens), and its start is sent again, finishing it,
// once GitHub proves its owner, or a destroy ends it.
func (c *Controller) dispatchedStartAnswerLost(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	why error,
) error {
	if _, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok {
		return nil
	}

	// AN OWNER NOTHING CAN EVER PROVE (one never recorded by GitHub's ids) is never sent its
	// start again, so its start is ended as before #1380, whatever its host says.
	if st := c.tokensOf(cmp.ID); !hasIDs(ws) || (st.refused && st.refusal == workspace.TokenIDsUnrecorded) {
		return c.endStart(ctx, cmp, why)
	}

	// ONLY A PROCESS AT THE RECEIVER'S WIRE IS ASKED what a start refused its owner's token became,
	// since another machine under its node's name could answer it absent (#1380).
	return c.settleSentStart(ctx, ws, cmp, why, c.heldDispatched, nodeapi.VersionTokenReceiver,
		"its start was sent and its answer lost, and its VMM runs; it is held, never stopped, and sent again once "+
			"GitHub proves its owner, whom it refused since",
		"a resumed conversation's start is running though its owner was refused since; it is held, its "+
			"secrets' removal owed and no token given, and sent again once GitHub proves its owner; remove the "+
			"workspace to end it")
}

// forgetHold forgets cmp's hold in holds, and what its workspace was recorded waiting for when the
// hold was said, so a start sent again and lost again never says a hold that has passed. A clear
// that fails is said, and tried again at the next hold's end.
func (c *Controller) forgetHold(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	holds map[string]heldStart,
) {
	held, ok := holds[cmp.ID]
	if !ok {
		return
	}

	delete(holds, cmp.ID)

	if !held.said || ws.State != workspace.StateCreating {
		return
	}

	if err := c.alloc.ForgetStartWaiting(ctx, ws.ID); err != nil {
		c.log.Warn("could not clear a held start's note from its workspace", "workspace", ws.ID, "compute", cmp.ID,
			"error", err)
	}
}

// resumeNarrowed holds a claimed resume no host was handed while the configuration refuses its start
// (#1447), said on its workspace once a compute, in billet's words with the configuration's reason, and
// in the log; its generation stays claimed and unspent, and the resume is sent once the configuration
// covers it again.
func (c *Controller) resumeNarrowed(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	refused error,
) error {
	if c.narrowedSaid[cmp.ID] {
		return nil
	}

	words := "its start would be refused by server.workspaces now (" + refused.Error() + "); it resumes, its " +
		"generation kept and its host's room held for it, once the configuration covers it again, or ends with " +
		"its removal"

	if err := c.alloc.NoteStartWaiting(ctx, ws.ID, cmp.ID, words, c.now()); err != nil {
		return fmt.Errorf("record workspace %s's resume waiting on its configuration: %w", ws.ID, err)
	}

	c.narrowedSaid[cmp.ID] = true

	c.log.Warn("a claimed resume waits: the configuration refuses its start now, and its generation is kept",
		"workspace", ws.ID, "compute", cmp.ID, "error", refused)

	return nil
}

// refuseStart ends a start a refusal says must not go ahead, as endStart does, unless its launch
// was sent and its answer lost (#1428): its guest may have run since and may hold its owner's
// work, which the refusal says nothing of, so it is settled by what its host says
// (settleSentStart), a VMM executing held, never stopped on the refusal alone, until the refusal
// passes and the start is sent again, its owner removes the workspace without discard (taken only
// once its guest reports its checkout saved, as a running one's is) or with it, or an operator
// removes it.
func (c *Controller) refuseStart(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute, why error) error {
	if cmp.Phase == workspace.PhaseLaunching {
		if _, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok {
			return nil
		}

		// ASKED OF ANY PROCESS, as a stop on its refusal alone was before, and as a resume's lost
		// answer is (resumeAnswerLost): the node's absence is the proof a stop releases on anyway.
		return c.settleSentStart(ctx, ws, cmp, why, c.heldRefused, 0,
			"its start was sent and its answer lost, and its VMM runs; it is held, never stopped, until what "+
				"refuses it passes, or its owner removes it: "+why.Error(),
			"a start already sent, its answer lost, is running though it may not go ahead now; it is held, "+
				"never stopped on the refusal alone, and sent again once the refusal passes; its owner may "+
				"remove it without discard once its checkout is saved")
	}

	return c.endStart(ctx, cmp, why)
}

// settleSentStart settles a start whose launch was sent and its answer lost, that must not be
// sent again now, by what its host says: a VMM executing is held, launching, and one found
// stopped, or none, is ended as endStart ends it. Its host is asked at most once each findEvery
// a compute, as holds records, and only at minWire, and a hold is said once: owner on the
// workspace, where its owner and an operator read it (#1428), and saying in the log.
func (c *Controller) settleSentStart(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute, why error,
	holds map[string]heldStart, minWire int, owner, saying string,
) error {
	// ASKED AT MOST ONCE EACH findEvery while it is held: a VMM that dies while held is
	// noticed at that pace, and a held one costs its node no question at every pass.
	now := c.now()

	held := holds[cmp.ID]
	if !held.asked.IsZero() && now.Sub(held.asked) < c.findEvery {
		return nil
	}

	held.asked = now
	holds[cmp.ID] = held

	// ONLY A PROCESS AT minWire IS ASKED, read again when it takes the question: one older is
	// never asked what the start became; it is held (compute), and so is one that went older
	// between the pass's read and this question.
	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceFind,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider},
		nodeplane.WorkspaceDispatch{MinWire: minWire})
	if err != nil || !res.OK {
		return resultErr(res, err)
	}

	// AN ANSWER THAT SAYS A VMM NOT FOUND IS RUNNING SAYS NOTHING: could-not-tell, held.
	if !res.Workspace.Found && res.Workspace.Running {
		return fmt.Errorf("the host of %s answered a VMM not found as running; it is asked again", cmp.ID)
	}

	if !res.Workspace.Found || !res.Workspace.Running {
		return c.endStart(ctx, cmp, why)
	}

	// WHAT ITS VMM HOLDS, as any find of a running VMM is recorded (#516): a start held here may
	// never be sent again, and its disks are charged meanwhile.
	c.recordFound(ctx, cmp, c.wireOf(cmp.Node), res.Workspace)

	// HELD, SAID ONCE: nothing ends it on a timer; what refused it passing sends its start
	// again, and a removal its owner or an operator asks ends it.
	if !held.said {
		held.said = true
		holds[cmp.ID] = held

		c.log.Warn(saying, "workspace", ws.ID, "compute", cmp.ID, "reason", why)

		// ON THE WORKSPACE TOO, said again at the next ask if it could not be written.
		if err := c.alloc.NoteStartWaiting(ctx, ws.ID, cmp.ID, owner, now); err != nil {
			c.log.Warn("could not record a held start on its workspace; it is said again at the next ask",
				"workspace", ws.ID, "compute", cmp.ID, "error", err)

			held.said = false
			holds[cmp.ID] = held
		}
	}

	return nil
}

// endStart ends a start that must not go ahead (a workspace whose recorded network the
// configuration no longer covers, or one recorded with none), and answers why. A
// compute no host was ever asked to start is refused at once; one a launch was sent
// for may already run, with the network it was sent, so it is stopped and released
// only on the host's proof, never left waiting.
func (c *Controller) endStart(ctx context.Context, cmp workspace.Compute, why error) error {
	c.log.Warn("a start was ended rather than sent", "compute", cmp.ID, "node", cmp.Node, "reason", why)

	if cmp.Phase == workspace.PhasePlaced {
		return errors.Join(why, c.alloc.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, why.Error(), false))
	}

	return errors.Join(why, c.Stop(ctx, cmp))
}

// resumeAnswerLost settles a resume whose answer never came back, without sending it
// again.
func (c *Controller) resumeAnswerLost(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) error {
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil
	}

	// THE PROCESS REGISTERED NOW IS ASKED, AND ITS ANSWER IS PROOF, even when the
	// resume was handed to one it replaced: a node holds its host's deployment lock
	// until its loop has returned, and its loop runs a workspace command to the end
	// before it returns, so a process registered under a new incarnation proves the
	// one before it ended, its command finished or killed with it.

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceFind,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider}, nodeplane.WorkspaceDispatch{})
	if err != nil || !res.OK {
		return resultErr(res, err)
	}

	// ONLY A VMM THAT IS EXECUTING IS A RESUME THAT RAN: one found stopped, or none,
	// is stopped and released on proof, and the workspace needs recovery.
	if !res.Workspace.Found || !res.Workspace.Running {
		c.log.Warn("a resume's answer was lost and its VMM is not running; it is not sent again, and the "+
			"workspace needs recovery", "workspace", ws.ID, "compute", cmp.ID, "found", res.Workspace.Found)

		return c.Stop(ctx, cmp)
	}

	if _, err := c.alloc.MarkComputeRunning(ctx, cmp.ID, cmp.Epoch); err != nil {
		return err
	}

	if err := c.alloc.FinishStart(ctx, ws.ID, ws.Epoch, cmp.ID); err != nil {
		return err
	}

	// WHAT ITS VMM HOLDS, as any find of a running VMM is recorded (#516), once it is the workspace's
	// current VMM: a suspension asked next may leave no other find to read it.
	c.recordFound(ctx, cmp, target.Wire, res.Workspace)

	return nil
}

// forkView takes a fork's view of its source's checkout on the source's host, once.
func (c *Controller) forkView(ctx context.Context, ws workspace.Workspace) (workspace.View, bool, error) {
	view, err := c.alloc.View(ctx, ws.ForkView)
	if err != nil {
		return workspace.View{}, false, err
	}

	switch view.State {
	case workspace.ViewReady:
		return view, true, nil
	case workspace.ViewTaking:
	default:
		// THE VIEW IS GONE, so the fork can never be finished: it is destroyed like any
		// workspace, on a request recorded in its name.
		return view, false, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "billet: its fork view is "+
			string(view.State))
	}

	source, err := c.alloc.WorkspaceCompute(ctx, view.ComputeID)
	if err != nil {
		return view, false, err
	}

	// A SOURCE THAT STOPPED BEFORE ITS VIEW WAS TAKEN LEAVES A FORK THAT CANNOT BE
	// FINISHED, which is destroyed on a request recorded in its name. The view stays
	// pending until its host releases it by id, since an earlier ask may have taken
	// it with its answer lost.
	if source.Phase != workspace.PhaseRunning {
		return view, false, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy,
			"billet: its fork's source stopped before its view was taken")
	}

	if _, ok := c.wire.WorkspaceTargetOf(source.Node); !ok {
		return view, false, nil
	}

	res, _, err := c.Ask(ctx, source.Node, nodeapi.CommandWorkspaceView, nodeapi.WorkspaceCommand{
		Compute: source.ID, Provider: source.Provider, Workspace: view.WorkspaceID, View: view.ID,
		Store: view.StoreID,
	}, nodeplane.WorkspaceDispatch{Provider: source.Provider})
	if err != nil {
		return view, false, err
	}

	// A VIEW ITS SOURCE'S HOST REFUSED FOR GOOD leaves a fork that can never be finished,
	// which is destroyed on a request recorded in its name, saying why (#1150).
	if refused, ok := errors.AsType[*ForkRefused](forkRefusal(nodeapi.CommandWorkspaceView, res.Workspace)); ok &&
		!res.OK {
		return view, false, c.alloc.RequestWorkspace(ctx, ws.ID, workspace.RequestDestroy,
			"billet: its source's checkout could not be viewed: "+string(refused.Reason))
	}

	if !res.OK || res.Workspace.ViewSnap == "" {
		return view, false, fmt.Errorf("take view %s on %s: %s", view.ID, source.Node, res.Error)
	}

	if err := c.alloc.MarkViewReady(ctx, view.ID, res.Workspace.ViewSnap); err != nil {
		return view, false, err
	}

	view.State, view.Snap = workspace.ViewReady, res.Workspace.ViewSnap

	return view, true, nil
}

// views releases every view whose fork no longer needs it.
func (c *Controller) views(ctx context.Context) error {
	open, err := c.alloc.OpenViews(ctx)
	if err != nil {
		return err
	}

	var errs []error

	for idx := range open {
		v := &open[idx]
		fork, err := c.alloc.Workspace(ctx, v.ForWorkspace)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if fork.State == workspace.StateCreating {
			continue
		}

		if _, ok := c.wire.WorkspaceTargetOf(v.Node); !ok {
			continue
		}

		// A VIEW STILL BEING TAKEN MAY EXIST ON ITS HOST although its answer was lost,
		// so it is released by its id, with no snapshot named, and recorded released
		// only on the host's answer.

		res, _, err := c.Ask(ctx, v.Node, nodeapi.CommandWorkspaceReleaseView, nodeapi.WorkspaceCommand{
			Workspace: v.WorkspaceID, View: v.ID, ViewWorkspace: v.WorkspaceID, ViewSnap: v.Snap, Store: v.StoreID,
		}, nodeplane.WorkspaceDispatch{})
		if err != nil || !res.OK {
			errs = append(errs, fmt.Errorf("release view %s on %s: %w", v.ID, v.Node, resultErr(res, err)))

			continue
		}

		errs = append(errs, c.alloc.ReleaseView(ctx, v.ID, v.State))
	}

	return errors.Join(errs...)
}

// idle warns each workspace's owner once per idle spell. It stops nothing.
func (c *Controller) idle(ctx context.Context) error {
	if c.cfg == nil {
		return nil
	}

	now := c.now()

	due, err := c.alloc.DueIdleWarnings(ctx, now.Add(-c.cfg.IdleWarningDuration()))
	if err != nil {
		return err
	}

	for _, w := range due {
		marked, err := c.alloc.MarkIdleWarned(ctx, w.ID)
		if err != nil {
			return err
		}

		if !marked {
			continue
		}

		c.log.Info("a workspace has been idle; its owner is warned and a suspension recommended, and "+
			"nothing is stopped", "workspace", w.ID, "owner", w.Owner, "since", w.Since)

		if c.notify != nil {
			if err := c.notify.NotifyIdle(ctx, w, w.Since, now); err != nil {
				c.log.Warn("could not deliver a workspace's idle warning; it stays recorded",
					"workspace", w.ID, "error", err)
			}
		}
	}

	return nil
}

// reclaimSweep removes golden families from each store that this deployment's
// ledger names no builder of, and reports, never touches, a family another
// deployment owns or whose owner cannot be read.
//
// THE FAMILIES ARE LISTED BEFORE THE LEDGER IS READ, so a family a build publishes
// meanwhile cannot be judged against a ledger that predates its builder: every
// builder is charged in the ledger from before its capture can run, and passes are
// serial, so a listed family's builder is in the read that follows it.
func (c *Controller) reclaimSweep(ctx context.Context) error {
	nodes, err := c.alloc.WorkspaceNodes(ctx)
	if err != nil {
		return err
	}

	// A HOST THAT SAYS WHAT ITS STORE HOLDS FIRST (#516 stage 4): a store is asked of one host a pass, and an
	// older one answering first would leave its families' sizes unread on every pass.
	slices.SortStableFunc(nodes, func(x, y alloc.WorkspaceNode) int { return y.Wire - x.Wire })

	// A STORE'S RECLAIM IS DONE BY ONE HOST THAT ANSWERS, its measurement by one at the wire whose listing is
	// recorded: every host of it is tried until both are done, or until only hosts that cannot measure are left
	// once its reclaim is.
	reclaimed, measured := map[string]bool{}, map[string]bool{}

	var errs []error

	for _, n := range nodes {
		if n.Store == "" || n.Wire < nodeapi.VersionWorkspaces || (!n.Builds && !n.Runs) {
			continue
		}

		target, ok := c.wire.WorkspaceTargetOf(n.Name)
		if !ok {
			continue
		}

		canMeasure := min(n.Wire, target.Wire) >= nodeapi.VersionGoldenStorage
		if reclaimed[n.Store] && (measured[n.Store] || !canMeasure) {
			continue
		}

		// WHAT ITS LISTING SHOULD READ, read before it is asked (#516 stage 4): a golden published or retired
		// while it is answered is never one it is held to have missed.
		measures := canMeasure && !measured[n.Store]

		var (
			unread []string
			owed   []alloc.FailedFamily
		)

		// A LISTING SETTLES ONLY AT THE WIRE THAT HOLDS IT TO ITS STORE AND SAYS IT WAS WHOLE (#516 stage 4b).
		settles := measures && min(n.Wire, target.Wire) >= nodeapi.VersionGoldenListingProof

		if settles {
			// AND THE FAILED GOLDENS WHOSE BUILDER IS PROVED GONE NOW (#516 stage 4b): nothing can make their family
			// once this is read, so the listing's not holding it proves it gone.
			if owed, err = c.alloc.FailedFamiliesOwingProof(ctx, n.Store); err != nil {
				c.log.Warn("could not read a store's failed goldens; its listing records nothing this pass",
					"store", n.Store, "error", err)

				measures = false
			}
		}

		if measures {
			if unread, err = c.alloc.UnreadGoldensOf(ctx, n.Store); err != nil {
				c.log.Warn("could not read a store's unread goldens; its listing records nothing this pass",
					"store", n.Store, "error", err)

				measures = false
			}
		}

		listedAt := c.now()

		// A MEASURING LISTING IS THE WORD OF THE PROCESS ITS REGISTRATION NAMES, at the wire (#516 stage 4), and a
		// settling one is held to the store it names (#516 stage 4b).
		fence := nodeplane.WorkspaceDispatch{}
		ask := nodeapi.WorkspaceCommand{}

		switch {
		case settles:
			fence = nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, MinWire: nodeapi.VersionGoldenListingProof}
			ask.Store = n.Store
		case measures:
			fence = nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, MinWire: nodeapi.VersionGoldenStorage}
		}

		res, _, err := c.wire.WorkspaceCommand(ctx, n.Name, nodeapi.CommandGoldenDisks, ask, fence)
		if err != nil || !res.OK {
			errs = append(errs, fmt.Errorf("list golden families on %s: %w", n.Name, resultErr(res, err)))

			continue
		}

		// AN ANSWER WITH NO LISTING IS NONE, never an empty store (#516 stage 4): another host of it is asked,
		// as after one that failed; and one naming a family that is no builder's is no listing at all.
		if res.Workspace == nil {
			errs = append(errs, fmt.Errorf("list golden families on %s: its answer carried no listing", n.Name))

			continue
		}

		if err := wholeListing(res.Workspace.Disks); err != nil {
			errs = append(errs, fmt.Errorf("list golden families on %s: %w", n.Name, err))

			continue
		}

		// A SETTLING LISTING THAT DID NOT SAY IT WAS WHOLE IS NO ANSWER (#516 stage 4b): it records nothing, and
		// another host of the store is asked.
		if settles && !res.Workspace.Listed {
			errs = append(errs, fmt.Errorf("list golden families on %s: it did not say its listing of %s was whole",
				n.Name, n.Store))

			continue
		}

		named, err := c.alloc.GoldenBuilders(ctx)
		if err != nil {
			return err
		}

		// WHAT EACH GOLDEN OF THIS DEPLOYMENT'S HOLDS IN THE STORE (#516 stage 4): read with no VMM running, so
		// a golden from before its disk was read, a retired one and a runner's are measured too. A listing
		// that measured nothing it could record leaves the store to another host at the wire.
		recorded := measures &&
			c.recordListing(ctx, n.Name, target.Incarnation, target.LedgerEpoch, n.Store, listedAt, unread, owed,
				res.Workspace.Disks)

		if recorded {
			measured[n.Store] = true
		}

		// A STORE'S RECLAIM IS DONE BY ONE HOST THAT DOES IT WHOLE: another is tried after one that failed.
		if reclaimed[n.Store] {
			continue
		}

		var reclaim []string

		for _, d := range res.Workspace.Disks {
			switch {
			case d.Deployment != c.deployment:
				// SAID ONCE A FAMILY IN THIS PROCESS: it is left alone on every pass, and a store
				// another deployment shares holds its families for as long as that deployment runs.
				if c.firstLeftAlone(n.Store, d.Builder) {
					c.log.Warn("left a golden family alone: this deployment does not own it, or its owner "+
						"cannot be read; said once for this family", "store", n.Store, "builder", d.Builder,
						"deployment", d.Deployment)
				}
			case named[d.Builder]:
			default:
				reclaim = append(reclaim, d.Builder)
			}
		}

		if len(reclaim) == 0 {
			reclaimed[n.Store] = true

			continue
		}

		res, _, err = c.Ask(ctx, n.Name, nodeapi.CommandGoldenReclaim,
			nodeapi.WorkspaceCommand{Builders: reclaim, Store: n.Store}, nodeplane.WorkspaceDispatch{})
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if len(res.Workspace.Reclaimed) > 0 {
			c.log.Info("reclaimed golden families no golden in this deployment names",
				"store", n.Store, "families", res.Workspace.Reclaimed)
		}

		if !res.OK {
			errs = append(errs, fmt.Errorf("reclaim on %s: %s", n.Name, res.Error))

			continue
		}

		reclaimed[n.Store] = !slices.ContainsFunc(reclaim, func(b string) bool {
			return !slices.Contains(res.Workspace.Reclaimed, b)
		})
	}

	return errors.Join(errs...)
}

// previewURLs is each of ports' preview URL for workspace id, as a browser opens it; none
// when the edge serves no previews.
func (c *Controller) previewURLs(id string, ports []uint16) []nodeapi.PreviewURL {
	if c.previewOrigin == nil {
		return nil
	}

	var out []nodeapi.PreviewURL

	for _, port := range ports {
		if u := c.previewOrigin(port, id); u != "" {
			out = append(out, nodeapi.PreviewURL{Port: port, URL: u})
		}
	}

	return out
}

// agentTask is what a create's launch asks its agent (#1321): its prompt, and its permission
// mode as the wire names it, empty for the agent's default.
type agentTask struct {
	Prompt, Mode string
}

// taskBesideToken is the task a start sends, and whether the start is ended instead: a task
// goes only beside a repository token GitHub proved; without one, a launch never sent is
// ended, and one sent before goes again asking nothing, never stopped, since it may already
// run with what it was sent.
func taskBesideToken(task agentTask, proved bool, phase workspace.Phase) (agentTask, bool) {
	switch {
	case task.Prompt == "" || proved:
		return task, false
	case phase == workspace.PhasePlaced:
		return agentTask{}, true
	}

	return agentTask{}, false
}

// taskOf is the task a launch of ws carries: a creating workspace's launch alone, never a
// fork's or a resume's, and never one that resumes a conversation, which was asked before.
func (c *Controller) taskOf(ctx context.Context, ws workspace.Workspace, kind nodeapi.CommandKind) (agentTask,
	error,
) {
	if kind != nodeapi.CommandWorkspaceLaunch || ws.State != workspace.StateCreating || ws.ConversationResumed ||
		ws.Recovering() {
		return agentTask{}, nil
	}

	prompt, mode, found, err := c.alloc.WorkspaceTask(ctx, ws.ID)
	if err != nil {
		return agentTask{}, fmt.Errorf("workspacectl: read workspace %s's task: %w", ws.ID, err)
	}

	if !found {
		return agentTask{}, nil
	}

	// ALWAYS THE MODE THE SCHEDULE WAS SAVED IN (#1321), never the default, whose run is refused
	// before its workspace is made.
	task := agentTask{Prompt: prompt, Mode: string(mode)}

	return task, nil
}

// holdersFrom is the holders a node said its guest named, nil for none or for any past the bounds
// the guest answers within (workspace.Holders.Check): the guest's words, which a strict decoder
// bounds no length of, held to them again before anything records them.
func holdersFrom(wire *nodeapi.WorkspaceHolders) *workspace.Holders {
	if wire == nil {
		return nil
	}

	h := workspace.Holders{More: wire.More}
	for _, one := range wire.Named {
		h.Named = append(h.Named, workspace.Holder{PID: one.PID, User: one.User, Command: one.Command, Path: one.Path})
	}

	if h.Empty() || h.Check() != nil {
		return nil
	}

	return &h
}

// firstLeftAlone reports whether the golden family builder in store is left alone for the first
// time in this process, recording that it was.
func (c *Controller) firstLeftAlone(store, builder string) bool {
	c.aloneMu.Lock()
	defer c.aloneMu.Unlock()

	key := store + "\x00" + builder
	if c.leftAlone[key] {
		return false
	}

	if c.leftAlone == nil {
		c.leftAlone = map[string]bool{}
	}

	c.leftAlone[key] = true

	return true
}

// agentRetryAfter is how long after a suspension its guest refused because the coding agent did
// not end in time it is asked again (#1682): an agent whose start had just finished, the one
// measured case, has ended by then.
const agentRetryAfter = 30 * time.Second

// guestRetryBound is how long from its first refusal a suspension its node refused because nothing
// in the guest listened at its barrier yet is asked again (#2186): a guest just started or just
// recovered has its checkout service up within seconds, and no retry is asked past this; the
// suspension is then refused for good, said.
const guestRetryBound = 10 * time.Minute

// guestRetryAfter is how long after its attempt'th refusal a not-ready guest's suspension is asked
// again: 5 s, doubling, to a minute at most.
func guestRetryAfter(attempt int) time.Duration {
	return min(5*time.Second<<min(max(attempt, 1)-1, 4), time.Minute)
}

// agentRetry is a suspension asked again: the request it repeats (who asked it and whether it ends
// the holders of its home), when it is due, the workspace's epoch and last use once its refusal was
// recorded, which anything asked of it or done with it since moves (a request, an agent's start, a
// task, a preview's use), and whether it was asked. One refused for its coding agent is asked once;
// one refused because its guest was not ready (guest) is asked, backing off by its attempt, while
// within guestRetryBound of its first refusal (first).
type agentRetry struct {
	due        time.Time
	by         string
	endHolders bool
	epoch      int64
	used       string
	asked      bool
	guest      bool
	first      time.Time
	attempt    int
}

// refusedFor is a refusal's reason as a log line says it, from AbortedFor's closed set.
func refusedFor(why string) string {
	switch why {
	case nodeapi.AbortedForAgent:
		return "agent"
	case nodeapi.AbortedForGuest:
		return "guest"
	default:
		return "other"
	}
}

// reason is what a retry's log lines say it was refused for.
func (r agentRetry) reason() string {
	if r.guest {
		return "its guest was not ready to be suspended"
	}

	return "its workspace's coding agent did not end in time"
}

// noteSuspendRefused records what ws's refused suspension leaves to ask: the retry it was is spent,
// whatever its refusal, since while a retry's request is outstanding no other suspension can be
// recorded; any other refusal replaces a retry held for an earlier one, since the request it
// answered is the newer word, and is asked again once, a little later, only when its guest refused
// it for the coding agent. One its node refused because the guest was not ready (#2186) is asked
// again, backing off, while within guestRetryBound of its first such refusal, and then refused for
// good; a retry of it its guest refused for the coding agent has the agent's one retry still.
func (c *Controller) noteSuspendRefused(ctx context.Context, ws workspace.Workspace, why string) {
	c.retryMu.Lock()
	prior, held := c.agentRetries[ws.ID]
	delete(c.agentRetries, ws.ID)
	c.retryMu.Unlock()

	guest := why == nodeapi.AbortedForGuest

	// A GUEST NOT READY GOES ON BEING ASKED (#2186), its retry's own refusal for the same reason the
	// next attempt, within its bound. A REFUSAL OF A NEWER REQUEST, while a retry is held unasked,
	// begins a chain of its own.
	continued := guest && held && prior.guest && prior.asked

	// A GUEST THAT CAME UP TO REFUSE FOR ITS AGENT has the agent's one retry still, the case #1682
	// measured being a guest whose agent had only just started.
	handoff := why == nodeapi.AbortedForAgent && held && prior.guest && prior.asked

	// ANY OTHER RETRY'S REFUSAL IS THE LAST WORD, said.
	if held && prior.asked && !continued && !handoff {
		c.log.Warn("a suspension asked again was refused again; it is not asked again", "workspace", ws.ID,
			"first_refused_for", prior.reason(), "refused_for", refusedFor(why))

		return
	}

	if why != nodeapi.AbortedForAgent && !guest {
		return
	}

	r := agentRetry{by: ws.RequestedBy, endHolders: ws.RequestEndHolders, guest: guest, first: c.now(), attempt: 1}
	if continued {
		r.first, r.attempt = prior.first, prior.attempt+1
	}

	wait := agentRetryAfter
	if guest {
		wait = guestRetryAfter(r.attempt)
	}

	// PAST ITS BOUND, REFUSED FOR GOOD AND SAID: the request its owner made is not kept for ever, and
	// no retry is asked once its bound has passed.
	if guest && c.now().Add(wait).After(r.first.Add(guestRetryBound)) {
		c.log.Warn("a suspension was refused: its guest was not ready to be suspended within the bound; it is not "+
			"asked again", "workspace", ws.ID, "bound", guestRetryBound, "attempts", r.attempt)

		return
	}

	// THE EPOCH ITS REFUSAL LEFT: a workspace that cannot be read now is asked nothing again.
	after, err := c.alloc.Workspace(ctx, ws.ID)
	if err != nil {
		c.log.Warn("a suspension refused because "+r.reason()+" is not asked again: the workspace could not be read",
			"workspace", ws.ID, "error", err)

		return
	}

	// A USE MADE WHILE A RETRY'S REQUEST WAS OUTSTANDING (a task, an agent's start, a preview's use,
	// none of which waits on a request) overtook it as one made between retries does: the chain goes on
	// only from the use the retry's own request left, read once it was recorded (askRetry).
	if (continued || handoff) && after.LastActivityAt != prior.used {
		c.log.Info("a suspension asked again was refused again and its workspace was used meanwhile; it is not "+
			"asked again", "workspace", ws.ID, "refused_for", refusedFor(why))

		return
	}

	r.epoch, r.used = after.Epoch, after.LastActivityAt
	r.due = c.now().Add(wait)

	c.retryMu.Lock()
	if c.agentRetries == nil {
		c.agentRetries = map[string]agentRetry{}
	}

	c.agentRetries[ws.ID] = r
	c.retryMu.Unlock()

	c.log.Info("a suspension was refused because "+r.reason()+"; it is asked again", "workspace", ws.ID,
		"after", wait, "attempt", r.attempt)
}

// retrySuspends asks again each suspension due a retry, while its workspace still runs and nothing
// has been asked of it since its refusal, and forgets each retry once its request was answered or
// the workspace was overtaken.
func (c *Controller) retrySuspends(ctx context.Context) error {
	c.retryMu.Lock()
	ids := make([]string, 0, len(c.agentRetries))
	for id := range c.agentRetries {
		ids = append(ids, id)
	}
	c.retryMu.Unlock()

	var errs []error

	for _, id := range ids {
		c.retryMu.Lock()
		r, ok := c.agentRetries[id]
		c.retryMu.Unlock()

		if !ok {
			continue
		}

		ws, err := c.alloc.Workspace(ctx, id)
		if err != nil {
			if errors.Is(err, alloc.ErrWorkspaceNotFound) {
				c.forgetRetry(id)
			} else {
				errs = append(errs, err)
			}

			continue
		}

		switch {
		case r.asked:
			// ITS RETRY WAS ANSWERED once the request it made is gone: a refusal said so already,
			// and a suspension carried out needs nothing more. ONE STILL OUTSTANDING IS KEPT, so its
			// refusal, whenever its host answers, is known as the retry's own.
			if ws.Request != workspace.RequestSuspend {
				c.forgetRetry(id)

				// ONE WHOSE REQUEST IS GONE WITH NOTHING ASKED SINCE is said as it is forgotten.
				if ws.State == workspace.StateRunning && ws.Request == workspace.RequestNone {
					c.log.Info("a suspension asked again has no request any more; it is not asked again",
						"workspace", id)
				}
			}
		case ws.State != workspace.StateRunning || ws.Request != workspace.RequestNone || ws.Epoch != r.epoch ||
			ws.LastActivityAt != r.used:
			// OVERTAKEN: something was asked of it or done with it since its refusal, its owner's
			// word, which a retry of an older request never overrides; or it no longer runs.
			c.forgetRetry(id)
		case c.now().Before(r.due):
		default:
			c.askRetry(ctx, id, r)
		}
	}

	return errors.Join(errs...)
}

// askRetry records r's request again on workspace id. A request the ledger refuses (its host out of
// contact or below the wire, no sealing key, or the workspace overtaken in between) forgoes the
// retry. A COMMIT THAT COULD NOT BE TOLD LEAVES IT ASKED: one that landed is a request whose refusal
// is the retry's own, never retried again, and one that did not leaves no request, which forgets it.
func (c *Controller) askRetry(ctx context.Context, id string, r agentRetry) {
	if err := c.alloc.RequestSuspend(ctx, id, r.by, r.endHolders); err != nil {
		c.log.Warn("a suspension refused because "+r.reason()+" was not asked again", "workspace", id, "error", err)

		if errors.Is(err, alloc.ErrWorkspaceRefused) {
			c.forgetRetry(id)

			return
		}
	}

	// THE USE ITS OWN REQUEST LEFT, a request being recorded as its workspace's use: what its
	// refusal is held to. One that cannot be read leaves the use before it, which its refusal then
	// finds moved, and goes on no further.
	if after, err := c.alloc.Workspace(ctx, id); err == nil {
		r.used = after.LastActivityAt
	}

	c.retryMu.Lock()
	r.asked = true
	c.agentRetries[id] = r
	c.retryMu.Unlock()

	c.log.Info("a suspension refused because "+r.reason()+" was asked again", "workspace", id)
}

// forgetRetry forgets id's retry.
func (c *Controller) forgetRetry(id string) {
	c.retryMu.Lock()
	delete(c.agentRetries, id)
	c.retryMu.Unlock()
}

// resumesConversation says whether ws's start goes on with a conversation kept before it, and
// so goes only to a process at ResumeWire: one its create resumed, and a recovery's (#1688) of the
// one its owner's home kept, which its recovery recorded as its to resume (recoveryResumes). Its
// launch asks a resume only of the first (launchResumes).
func (c *Controller) resumesConversation(ws workspace.Workspace) bool {
	return ws.ConversationResumed || ws.Recovering() && ws.ConversationHome != "" &&
		ws.ConversationHome == configuredHome(homesOf(c.cfg))
}

// launchResumes says whether ws's launch asks its guest to resume its conversation rather than
// begin it: only one its owner named at its create (#1037). A recovery's of a conversation billet
// began is asked as a begin under its id (#2055), since Claude Code keeps a conversation only once
// it was sent a prompt: a guest's begin of one it keeps ends at once with status 1 and leaves it as
// it was, and the guest resumes it then (startAndWatch, every guest since #1253; Claude Code
// 2.1.331, measured 2026-12-04), so neither a kept conversation nor one never kept fails its start.
// One its owner named stays a resume, which never begins an empty conversation under their id.
func launchResumes(ws workspace.Workspace) bool {
	return ws.ConversationResumed
}

// recoveryResumes says whether a recovery of ws resumes the conversation its home kept: only one
// kept in the home the deployment gives its workspaces now, and settled, since a recovery asks no
// consent to resume one an unsettled stop may have left torn, as a create resuming it does. Any
// other recovery's agent starts on a new conversation of billet's choosing (alloc.BeginRecover).
func (c *Controller) recoveryResumes(ws workspace.Workspace) bool {
	return ws.ConversationHome != "" && ws.ConversationHome == configuredHome(homesOf(c.cfg)) && ws.HomeUnsettled == ""
}

// vmmEnded carries a workspace whose VMM its host proved ended by itself (#1798): a running,
// starting or resuming workspace is recorded as needing recovery, its compute still charged; its
// home is recorded unsettled, since nothing settled it; and its VMM is stopped, which releases it
// only on its teardown's own proof. A pass that finds it so again only stops it again.
func (c *Controller) vmmEnded(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) error {
	c.log.Warn("a workspace's VMM ended by itself, as its host proved; the workspace needs recovery, and the VMM "+
		"is stopped", "workspace", ws.ID, "compute", cmp.ID, "node", cmp.Node)

	if err := c.alloc.MarkWorkspaceVMMEnded(ctx, ws.ID, ws.Epoch, cmp.ID); err != nil {
		return err
	}

	if err := c.endedUnsettled(ctx, cmp); err != nil {
		return err
	}

	return c.Stop(ctx, cmp)
}

// suspendPace is when a suspend its node did not answer is asked again, for its generation, and the
// wait that pace was set with.
type suspendPace struct {
	generation string
	next       time.Time
	wait       time.Duration
}

// The pace of a suspend its node did not answer: from suspendRetryFirst, doubled each time it goes on
// not answering, to suspendRetryMost.
const (
	suspendRetryFirst = 5 * time.Second
	suspendRetryMost  = 5 * time.Minute
)

// paceSuspend sets when the suspend of workspace id's generation, which its node did not answer, is
// asked again, and answers it: a wait doubled from the last one of the same generation's, within
// suspendRetryMost.
func (c *Controller) paceSuspend(id, generation string) time.Time {
	if c.suspendPaces == nil {
		c.suspendPaces = map[string]suspendPace{}
	}

	wait := suspendRetryFirst
	if prior, ok := c.suspendPaces[id]; ok && prior.generation == generation {
		wait = min(2*prior.wait, suspendRetryMost)
	}

	next := c.now().Add(wait)
	c.suspendPaces[id] = suspendPace{generation: generation, next: next, wait: wait}

	return next
}

// pruneSuspendPaces forgets the pace of every workspace no longer suspending among open, so one
// removed, or suspended or resumed some other way, leaves nothing behind.
func (c *Controller) pruneSuspendPaces(open []workspace.Workspace) {
	suspending := map[string]bool{}

	for idx := range open {
		if open[idx].State == workspace.StateSuspending || open[idx].Request == workspace.RequestSuspend {
			suspending[open[idx].ID] = true
		}
	}

	for id := range c.suspendPaces {
		if !suspending[id] {
			delete(c.suspendPaces, id)
		}
	}
}

// recordListing records what node's process incarnation of registration epoch said listing store at a wire
// that says each golden family's size, at listedAt (#516 stage 4): the size of each family of this
// deployment's it found, that each of unread, read before it was asked, is still unread, that each of owed,
// read before it was asked, whose family it does not hold is gone (#516 stage 4b), and
// that the store was listed, which holds its goldens to the limit from then on. A size past what a disk can
// be is left out, as one not read. It says whether it recorded it; nothing it could not write decides
// anything: it is said, and asked again.
func (c *Controller) recordListing(ctx context.Context, node, incarnation string, epoch int64, store string,
	listedAt time.Time, unread []string, owed []alloc.FailedFamily, disks []nodeapi.GoldenDisk,
) bool {
	sizes := map[string]int64{}

	// EVERY FAMILY THE LISTING NAMED, WHATEVER DEPLOYMENT IT SAID (#516 stage 4b): one the store could not open says
	// none, and is still there; a failed build's still there owes its proof, even one whose builder runs.
	listed := make([]string, 0, len(disks))

	for i := range disks {
		d := &disks[i]
		listed = append(listed, d.Builder)

		if d.Deployment == c.deployment && alloc.BelievableRootBytes(d.Bytes) {
			sizes[d.Builder] = max(sizes[d.Builder], d.Bytes)
		}
	}

	recorded, err := c.alloc.RecordStoreListing(ctx, node, incarnation, epoch, store, listedAt, unread, owed, listed,
		sizes)
	if err != nil {
		c.log.Warn("could not record what a store's listing said its goldens hold", "store", store, "node", node,
			"error", err)

		return false
	}

	if !recorded {
		c.log.Info("left a store's listing unrecorded: its node has registered since, or serves another store",
			"store", store, "node", node)
	}

	return recorded
}

// wholeListing refuses a listing of golden families any of which names no builder's family (#516 stage 4b): a
// builder is a compute's id, 32 lower-case hex digits, and an answer naming anything else is not one whose
// absences prove anything.
func wholeListing(disks []nodeapi.GoldenDisk) error {
	for i := range disks {
		if !isComputeID(disks[i].Builder) {
			return fmt.Errorf("it named a golden family %q that is no builder's", disks[i].Builder)
		}
	}

	return nil
}

// isComputeID says whether s has the shape a compute's id has: 32 lower-case hex digits.
func isComputeID(s string) bool {
	if len(s) != 32 {
		return false
	}

	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// failUnlaunched fails g's build, refused before its launch was sent to b's node, with detail. A builder never
// handed to a node started nothing (#516 stage 4c): it is refused and its golden failed owing nothing, so a
// reservation it took ends with it rather than wait on a listing a host below the wire may never make. One
// already launching may have started, and is failed the conservative way.
func (c *Controller) failUnlaunched(ctx context.Context, g workspace.Golden, b workspace.Compute, detail string) error {
	if b.Phase == workspace.PhasePlaced {
		err := c.alloc.FailPlacedGoldenBuild(ctx, b.ID, b.Epoch, detail)
		if !errors.Is(err, alloc.ErrBadTransition) {
			return err
		}
	}

	return c.alloc.FailGolden(ctx, g.ID, workspace.GoldenBuilding, detail)
}
