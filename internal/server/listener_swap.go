package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// A RUNS_ON SWAP WITH RUNNERS IN FLIGHT (#2376). After two tiers swap runs_on, the runners one tier
// launched are registered to the scale set the other now serves, and GitHub routes that set's work
// to them and says so on that set's session. Such a runner is not a response billet cannot act on
// when its lease records, as the node plane wrote before its mint, this listener's own set under
// its owner: a JIT registration belongs to one set for life, and the plane proved which. Its tier
// keeps its lease, renews it alone and settles it; this listener records GitHub's word about it in
// the ledger and hands its completion over durably, never touching the lease.

// handoffs carries a completion one tier's listener heard about a runner another tier holds to
// the listener that holds it. A notice only: the completion is durable before it is sent, and the
// holding listener's restore finds it if the notice is lost.
type handoffs struct {
	mu     sync.Mutex
	byTier map[string]*Listener
}

func newHandoffs() *handoffs { return &handoffs{byTier: map[string]*Listener{}} }

// join makes l the listener a tier's handed completions are noticed to, while it runs.
func (h *handoffs) join(l *Listener) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.byTier[l.tier] = l
}

// leave forgets l, and only l: a successor that joined since keeps its place.
func (h *handoffs) leave(l *Listener) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.byTier[l.tier] == l {
		delete(h.byTier, l.tier)
	}
}

// notice tells a tier's running listener that a completion of its launch request was handed to it.
// It never waits on that listener, so two tiers handing to each other cannot block each other.
func (h *handoffs) notice(tier string, launchRequest int64) {
	h.mu.Lock()
	l := h.byTier[tier]
	h.mu.Unlock()

	if l != nil {
		l.handedOver(launchRequest)
	}
}

// WithHandoffs shares the control plane's handoffs between its listeners.
func WithHandoffs(h *handoffs) Option {
	return func(l *Listener) { l.handoffs = h }
}

// handedCompletion is a completion this listener handed to another tier, acknowledged under that
// tier once GitHub has the message's acknowledgement.
type handedCompletion struct {
	tier    string
	request int64
}

// runsOnThisSet reports whether the lease of another tier's pool member records this listener's
// own scale set under its owner: proved, not guessed. A set or an owner not recorded, or recorded
// as another's, proves nothing, and its caller refuses as before. The owner is compared strictly,
// both unrecorded being one owner, since this grants an acceptance where #1198's cover only bought
// less.
func (l *Listener) runsOnThisSet(ctx context.Context, leaseID string) (bool, error) {
	if l.alloc == nil || l.scaleSetID == 0 {
		return false, nil
	}

	reg, err := l.alloc.LeaseRegistration(ctx, leaseID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("server: read where lease %s's runner was registered: %w", leaseID, err)
	}

	return reg.ScaleSetID == l.scaleSetID && strings.EqualFold(reg.Owner, l.githubTarget), nil
}

// overOnThisSet reports whether another tier's lease is over and records this listener's own scale set
// under its owner, for a runner whose pool row has gone. A row goes only once its tier has settled the
// runner and GitHub has its completion's acknowledgement, so a message naming it since is one told
// again (#2753). A lease still open with no row is not that, and its caller refuses as before.
func (l *Listener) overOnThisSet(ctx context.Context, leaseID string) (bool, error) {
	ours, err := l.runsOnThisSet(ctx, leaseID)
	if err != nil || !ours {
		return false, err
	}

	_, err = l.alloc.Lease(ctx, leaseID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("server: read whether lease %s is over: %w", leaseID, err)
	}

	return false, nil
}

// handOverCompletion makes a completion of another tier's runner on this set that tier's obligation:
// recorded under its tier and its runner's own launch request, which is that tier's key and none of
// this set's, with the lease it releases, then noticed to its listener. Its acknowledgement is
// recorded once GitHub has this message's.
func (l *Listener) handOverCompletion(ctx context.Context, job dispatch.Job, member alloc.PoolRunner) error {
	if l.completionStore == nil {
		return fmt.Errorf("%w: %s heard tier %s's runner %q complete, and has no store to hand it over in",
			ErrUntrustworthySession, l.tier, member.Tier, job.RunnerName)
	}

	// A LEASE ITS TIER HAS ALREADY CLOSED owes nothing but this message's acknowledgement: a
	// redelivery after the tier settled the hand-over (a refused acknowledgement, a poisoned sibling
	// completion, a restart), or a lease another proof closed first, as restorePoolLease answers a
	// closed lease of a tier's own.
	lease, err := l.alloc.Lease(ctx, member.LeaseID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		l.mu.Lock()
		l.handed[job.CompletionID] = append(l.handed[job.CompletionID],
			handedCompletion{tier: member.Tier, request: member.LaunchRequestID})
		l.mu.Unlock()

		return nil
	}

	if err != nil {
		return fmt.Errorf("server: read tier %s's lease %s to hand its completion over: %w",
			member.Tier, member.LeaseID, err)
	}

	completion := state.PendingCompletion{
		Tier: member.Tier, RequestID: member.LaunchRequestID, RunID: job.RunID, Result: job.Result,
		MessageID: job.CompletionID, LeaseID: lease.ID, LeaseEpoch: lease.Epoch, LeaseNode: lease.Node,
		Outcome: string(alloc.PhaseDone),
	}
	withCompletionIdentity(&completion, job)

	disposition, err := l.completionStore.PutPendingCompletion(ctx, completion)
	if err != nil {
		return fmt.Errorf("server: hand tier %s's completion of runner %q over: %w", member.Tier, job.RunnerName, err)
	}

	l.mu.Lock()
	l.handed[job.CompletionID] = append(l.handed[job.CompletionID],
		handedCompletion{tier: member.Tier, request: member.LaunchRequestID})
	l.mu.Unlock()

	if disposition != state.PendingCompletionActionable {
		return nil
	}

	// ITS POOL ROW IS ITS TIER'S TO RETIRE, after that tier holds the completion's cleanup entry, as a
	// completion of its own is: claimed here, before that entry exists, the tier's next reconcile
	// would retire it again by another way, and forget the row a redelivery of this message resolves.
	l.recordJobResult(ctx, job, member.LeaseID, true)

	l.log.Info("a runner another tier holds on this tier's scale set completed its job; its tier settles it",
		"tier", l.tier, "runner", job.RunnerName, "owner_tier", member.Tier, "request", member.LaunchRequestID,
		"job", job.JobID, "result", job.Result)

	if l.handoffs != nil {
		l.handoffs.notice(member.Tier, member.LaunchRequestID)
	}

	return nil
}

// acknowledgeHanded records that GitHub will not redeliver the message whose completions this
// listener handed to other tiers, under each one's tier.
func (l *Listener) acknowledgeHanded(ctx context.Context, messageID int64) {
	l.mu.Lock()
	handed := l.handed[messageID]
	delete(l.handed, messageID)
	l.mu.Unlock()

	for _, h := range handed {
		if err := l.completionStore.AcknowledgePendingCompletion(ctx, h.tier, h.request, messageID); err != nil {
			l.log.Error("a handed completion's acknowledgement could not be made durable; recovery remains "+
				"conservatively blocked", "tier", l.tier, "owner_tier", h.tier, "request", h.request,
				"message", messageID, "error", err)
		}

		if l.alloc != nil {
			if err := l.alloc.AcknowledgePoolRunner(ctx, h.tier, h.request); err != nil {
				l.log.Error("a handed pool runner's acknowledgement could not be made durable; its retired "+
					"identity remains conservatively reserved", "tier", l.tier, "owner_tier", h.tier,
					"request", h.request, "message", messageID, "error", err)
			}
		}
	}
}

// leftSet reports whether a runner of this tier was registered on a set the tier no longer serves,
// as CountActiveRunnersAt counts one: by the set's number, or by its GitHub target, since each
// target numbers its sets by itself (#2666). What was not recorded says nothing.
func (l *Listener) leftSet(reg alloc.LeaseRegistration) bool {
	return (reg.ScaleSetID != 0 && reg.ScaleSetID != l.scaleSetID) ||
		(reg.Owner != "" && l.githubTarget != "" && !strings.EqualFold(reg.Owner, l.githubTarget))
}

// retireElsewhere retires this tier's idle members the node plane recorded to a set the tier no
// longer serves, through the claim a surplus member's retirement takes, so a member GitHub says is
// busy is reinstated (retirePoolMember). It answers whether it tried any.
func (l *Listener) retireElsewhere(ctx context.Context, runners []alloc.PoolRunner) bool {
	if l.scaleSetID == 0 {
		return false
	}

	attempted := false

	for i := range runners {
		if runners[i].Status != alloc.PoolRunnerIdle || l.launchInFlight(runners[i].LeaseID) ||
			l.cleanupOwns(runners[i].LaunchRequestID) {
			continue
		}

		reg, err := l.alloc.LeaseRegistration(ctx, runners[i].LeaseID)
		if err != nil {
			l.log.Warn("could not read where an idle pool member was registered; it is asked again next pass",
				"tier", l.tier, "runner", runners[i].RunnerName, "error", err)

			continue
		}

		if !l.leftSet(reg) {
			continue
		}

		attempted = true

		if err := l.alloc.RetirePoolRunner(ctx, runners[i].LeaseID); err != nil {
			l.log.Error("could not claim an idle pool member of a scale set this tier left", "tier", l.tier,
				"runner", runners[i].RunnerName, "error", err)

			continue
		}

		l.log.Info("retiring an idle pool member registered to a scale set this tier no longer serves",
			"tier", l.tier, "runner", runners[i].RunnerName, "its_set", reg.ScaleSetID, "its_target", reg.Owner,
			"this_set", l.scaleSetID, "this_target", l.githubTarget)

		runners[i].Status = alloc.PoolRunnerRetiring
		l.retirePoolMember(ctx, runners[i])
	}

	return attempted
}

// handedOver records a completion another tier's listener handed to this one, and wakes the cleanup
// loop to adopt it. Under adoptMu alone, never the listener's mutex, which a heartbeat pass holds
// across the ledger: the listener handing it over waits on nothing of this one's.
func (l *Listener) handedOver(launchRequest int64) {
	l.adoptMu.Lock()
	l.adopt[launchRequest] = true
	l.adoptMu.Unlock()

	select {
	case l.cleanupWake <- struct{}{}:
	default:
	}
}

// adoptHanded takes the completions handed to this listener into its cleanup, from their durable
// rows, as a restart's restore does for every row, done for these as they arrive. A row not read
// yet stays asked for. The entry names its runner, so its attempt retires the runner's pool row
// as a completion of this tier's own does, once the entry holds it.
func (l *Listener) adoptHanded(ctx context.Context) {
	l.adoptMu.Lock()
	asked := make([]int64, 0, len(l.adopt))
	for request := range l.adopt {
		asked = append(asked, request)
	}
	l.adoptMu.Unlock()

	if len(asked) == 0 || l.completionStore == nil {
		return
	}

	completions, err := l.completionStore.PendingCompletions(ctx, l.tier)
	if err != nil {
		l.log.Warn("could not read the completions handed to this tier; asked again on the next pass",
			"tier", l.tier, "error", err)

		return
	}

	l.adoptMu.Lock()
	for _, request := range asked {
		delete(l.adopt, request)
	}
	l.adoptMu.Unlock()

	l.mu.Lock()
	defer l.mu.Unlock()

	for _, request := range asked {
		for i := range completions {
			c := &completions[i]
			if c.RequestID != request || c.Retired || c.LeaseID == "" {
				continue
			}

			job := dispatch.Job{RequestID: c.RequestID, RunID: c.RunID, Result: c.Result,
				CompletionID: c.MessageID, JobID: c.JobID, Owner: c.JobOwner, Repository: c.JobRepository,
				WorkflowRef: c.JobWorkflowRef, Event: c.JobEvent, RunnerName: provider.InstanceName(c.LeaseID)}

			// AN OBLIGATION ALREADY HELD FOR THE REQUEST, with no result of GitHub's, takes the handed
			// one's, and its lease where it holds none, so its settle retires the handed row and
			// destroys by the lease's binding, as restore's merge has it do.
			if entry := l.cleanup[request]; entry != nil {
				if entry.job.Result == "" {
					entry.job = job
					if entry.lease == nil {
						entry.lease = &alloc.Lease{ID: c.LeaseID, Epoch: c.LeaseEpoch, Node: c.LeaseNode}
						entry.outcome = alloc.Phase(c.Outcome)
					}
				}

				continue
			}

			l.cleanup[request] = &pendingCleanup{
				job:     job,
				lease:   &alloc.Lease{ID: c.LeaseID, Epoch: c.LeaseEpoch, Node: c.LeaseNode},
				outcome: alloc.Phase(c.Outcome),
			}
		}
	}
}
