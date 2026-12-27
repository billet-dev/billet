package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	storecontract "github.com/billet-dev/billet/internal/store"
)

// publishWindow bounds how long a closed session keeps retrying a publication
// its completion authorised. Past it the writes are discarded: a cache that
// could not be published in half an hour is a miss, never a reason to hold a
// clone for ever.
const publishWindow = 30 * time.Minute

// CacheAuthorityReader asks the control plane what a lease's job may do with a
// cache now. The node client implements it.
type CacheAuthorityReader interface {
	CacheAuthority(ctx context.Context, leaseID string) (dispatch.CacheAuthority, error)
}

// SetAuthorityReader installs where a default-branch session asks what its job
// may do with the Actions cache while the job runs. Without one, every such
// call goes to GitHub.
func (s *CacheService) SetAuthorityReader(reader CacheAuthorityReader) { s.authority = reader }

// publishIntent is a completion's authority for one attachment, recorded
// durably by SettleCompleted and acted on by the cache loop after the compute
// is gone.
type publishIntent struct {
	LeaseID string    `json:"lease_id"`
	JobID   string    `json:"job_id"`
	RunID   int64     `json:"run_id"`
	At      time.Time `json:"at"`
}

// publishPhase is how far a deferred publication got, recorded BEFORE the
// remote call each phase guards, so a crash leaves a phase that names what may
// already have happened.
type publishPhase string

const (
	// phaseSnapshotting: Snapshot may have run. It consumes the clone, so a
	// crash here can neither snapshot again nor tell which candidate exists:
	// the publication is abandoned and the store's eviction takes the orphan.
	phaseSnapshotting publishPhase = "snapshotting"
	// phaseSnapshotted: the candidate exists and is recorded.
	phaseSnapshotted publishPhase = "snapshotted"
	// phasePublishing: PublishCAS may have run with the recorded writer.
	phasePublishing publishPhase = "publishing"
	phasePublished  publishPhase = "published"
	phaseAbandoned  publishPhase = "abandoned"
)

// publishJournal is a deferred publication's durable progress.
type publishJournal struct {
	Phase     publishPhase             `json:"phase,omitempty"`
	Candidate *storecontract.Candidate `json:"candidate,omitempty"`
	// Consumed says Snapshot took the clone, so there is no volume left to
	// discard whatever becomes of the candidate.
	Consumed bool   `json:"consumed,omitempty"`
	Attempts int    `json:"attempts,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// CandidateName is the candidate the publication makes, or made, written before
	// its Snapshot (storecontract.NamedCandidates): a crash at any point leaves the name
	// of what may exist, and the candidate is discarded once the publication is given
	// up (#1523). Unsettled says a PublishCAS of it may have landed and not been
	// answered: set before every call and put back as it was only by an answer that
	// says that call wrote nothing, so it is sticky. Such a candidate is never discarded
	// here; the store's eviction takes it once no session names it, and one whose late
	// record landed after that leaves a pointer to a removed generation, which the next
	// eviction round removes, a miss for its key and nothing more.
	CandidateName string `json:"candidate_name,omitempty"`
	Unsettled     bool   `json:"unsettled,omitempty"`
}

// publishDeferred advances one authorised attachment of a closed session as
// far as it can. Called with session.mu held, from cleanupSession.
//
// done reports that the attachment needs nothing more from publication: it was
// published, or abandoned, and what remains of it (the clone, if Snapshot never
// consumed it) is discarded as any other. A false done keeps the attachment for
// the next pass.
func (s *CacheService) publishDeferred(
	ctx context.Context, session *cacheSession, slot int, attachment *cacheAttachment,
) (bool, error) {
	journal := attachment.Journal
	if journal == nil {
		journal = &publishJournal{}
		attachment.Journal = journal
	}

	persist := func() error { return s.persistSession(session) }
	// ITS CANDIDATE GOES WITH IT, unless a publication of it is unsettled: held on the
	// session once the abandonment is recorded, so no restart retries a candidate given
	// back, for the session's cleanup to give back after every writer is released; and
	// held by a pass that finds the abandonment recorded and the name still there.
	hold := func() { s.holdName(session, attachment.Volume.Key, &journal.CandidateName, journal.Unsettled) }
	// abandon gives the publication up. One whose record cannot be written is not done,
	// so the slot, and the name it holds, stay for the next pass.
	abandon := func(reason string) (bool, error) {
		phase, was := journal.Phase, journal.Reason
		journal.Phase, journal.Reason = phaseAbandoned, reason

		// NOT ABANDONED UNTIL IT IS RECORDED: the next pass decides again from the phase
		// it had, never from an abandonment only this process's memory holds.
		if err := s.persistSession(session); err != nil {
			journal.Phase, journal.Reason = phase, was

			return false, err
		}
		s.log.Info("a cache publication was abandoned; the writes are discarded",
			"instance", session.instance, "slot", slot, "key", attachment.Volume.Key,
			"failed_attempts", journal.Attempts, "reason", reason)

		hold()

		return true, nil
	}

	switch journal.Phase {
	case phasePublished:
		return true, nil
	case phaseAbandoned:
		hold()

		return true, nil
	case phaseSnapshotting:
		return abandon("a crash interrupted the snapshot, so which candidate exists cannot be told")
	}

	if !attachment.Ready || attachment.Intent == nil {
		return abandon("the attachment was never proved ready to publish")
	}
	if attachment.refused() {
		return abandon(refusalOf(attachment).Error())
	}
	deadline := attachment.Intent.At.Add(publishWindow)
	if !s.now().Before(deadline) {
		return abandon("the publication did not complete within its window")
	}
	// EVERY STORAGE STEP BELOW IS BOUNDED BY THE WINDOW, a writer's wait
	// included, so one contended key cannot hold the cache loop, and with it
	// every other session's cleanup, past the point this publication is owed.
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	// THE AUTHORITY IS ASKED AGAIN, NOW. The completion's grant was decided
	// before the compute was destroyed; a default branch renamed, a permission
	// withdrawn or a kill switch set since then stops the publication here.
	if allowed, reason := s.stillAuthorised(ctx, session, attachment); !allowed {
		return abandon(reason)
	}

	// A STORE THAT HAS STOPPED ANSWERING IS ASKED AGAIN NEXT PASS, inside the window,
	// and nothing here holds the cache loop for it meanwhile. On probation it may be the
	// only thing that could settle it, on a node with no job left to ask for a volume.
	if !s.breaker.admit() {
		return false, nil
	}

	if journal.Phase == "" {
		journal.Phase = phaseSnapshotting
		if err := s.persistSession(session); err != nil {
			return false, err
		}
		candidate, err := s.snapshotNamed(ctx, session, attachment.Volume, &journal.CandidateName, &journal.Unsettled)
		s.countedPublication(ctx, session.instance, "a cache snapshot", err)
		if errors.Is(err, storecontract.ErrVolumeGone) {
			// NOTHING IS LEFT TO RETRY: an earlier attempt's failure took the clone,
			// and that failure is what was logged. Asking again until the window
			// ended held the session open for it, and for nothing else.
			return abandon("the volume is gone after an earlier failed snapshot")
		}
		// NOT RETRIED: the next snapshot would be told the volume is fine.
		if writesLost(err) {
			attachment.WritesLost = true

			return abandon(fmt.Sprintf("%s: %v", errWritesLost, err))
		}
		if err != nil {
			// RETRIED ON THE NEXT PASS. A failed Snapshot leaves the pointer
			// unchanged, which is all the contract promises. If it also took the
			// clone, the retry says so with ErrVolumeGone, and the discard that
			// follows is idempotent.
			journal.Phase = ""
			journal.Attempts++

			return false, retryPublication(fmt.Errorf("snapshot: %w", err), s.persistSession(session))
		}
		journal.Phase, journal.Candidate, journal.Consumed = phaseSnapshotted, &candidate, true
		if err := s.persistSession(session); err != nil {
			return false, err
		}
	}

	if journal.Candidate == nil {
		return abandon("the journal names no candidate to publish")
	}

	key := attachment.Volume.Key
	lease, fence, err := s.acquireWriter(ctx, attachment, session.instance)
	if err != nil {
		journal.Attempts++

		return false, retryPublication(fmt.Errorf("acquire writer: %w", err), s.persistSession(session))
	}
	// ASKED AGAIN AFTER THE WAIT, which may have been long: a kill switch set
	// while this pass waited for the writer stops it before the pointer moves.
	if allowed, reason := s.stillAuthorised(ctx, session, attachment); !allowed {
		if err := s.releaseWriter(ctx, lease, fence); err != nil {
			s.log.Warn("could not release a cache writer", "key", key, "error", err)
		}

		return abandon(reason)
	}
	journal.Phase = phasePublishing
	was, err := unsettle(&journal.Unsettled, persist)
	if err != nil {
		return false, errors.Join(err, s.releaseWriter(ctx, lease, fence))
	}

	candidate := *journal.Candidate
	current, currentErr := s.store.Current(ctx, key)
	s.countedPublication(ctx, session.instance, "a cache lookup", currentErr)
	// already settles a publication an earlier attempt made and did not hear of.
	already := func() (bool, error) {
		journal.Phase = phasePublished
		err := errors.Join(s.releaseWriter(ctx, lease, fence), s.persistSession(session))
		if attachment.Ref != "" {
			s.recordRefQuota(ctx, session)
		}

		return true, err
	}
	if currentErr == nil && current == candidate.Generation {
		return already()
	}
	// ASKED IMMEDIATELY BEFORE EACH ATTEMPT, after the lookup above and before a
	// last-write-wins rebase, and a refusal there abandons the publication as
	// one at the writer does.
	refusal := ""
	err = s.publish(ctx, attachment, candidate, lease, fence, func() bool {
		allowed, reason := s.stillAuthorised(ctx, session, attachment)
		refusal = reason

		return allowed
	})
	settle(&journal.Unsettled, was, err)
	if errors.Is(err, errPublicationRefused) {
		if err := s.releaseWriter(ctx, lease, fence); err != nil {
			s.log.Warn("could not release a cache writer", "key", key, "error", err)
		}

		return abandon(refusal)
	}
	s.countedPublish(ctx, session.instance, err)
	// A POINTER THAT MOVED PAST THE CLONE'S GENERATION IS THE LAST WORD under cas, as it is
	// for a disk its own job publishes: a generation's name is never given twice, so no
	// later pass finds the key where this publication needs it. Retried, one held its
	// writer, the store's lock and a log line every few seconds until its window ended.
	//
	// THE CANDIDATE'S OWN NAME IS NOT ANOTHER'S: an attempt whose answer was lost moved the
	// pointer, and the lookup above could not say so.
	moved, superseded := supersededBy(attachment, err)
	if superseded && moved.Current == candidate.Generation {
		return already()
	}
	if superseded {
		journal.Attempts++
		if err := s.releaseWriter(ctx, lease, fence); err != nil {
			s.log.Warn("could not release a cache writer", "key", key, "error", err)
		}

		// THE STORE'S WHOLE ANSWER, which can carry a lock it could not let go of.
		return abandon(fmt.Sprintf("another job published the key since this volume was cloned: %v", err))
	}
	if err != nil {
		journal.Phase = phaseSnapshotted
		journal.Attempts++

		return false, retryPublication(fmt.Errorf("publish: %w", err),
			errors.Join(s.releaseWriter(ctx, lease, fence), s.persistSession(session)))
	}
	journal.Phase = phasePublished
	s.log.Info("published a cache a proved job wrote", "instance", session.instance,
		"slot", slot, "key", key, "generation", candidate.Generation,
		"job", attachment.Intent.JobID, "ref", attachment.Ref)

	if err := s.persistSession(session); err != nil {
		return true, err
	}

	// ONCE THE PUBLICATION IS RECORDED, so a slow store delays nothing it settles.
	if attachment.Ref != "" {
		s.recordRefQuota(ctx, session)
	}

	return true, nil
}

// publicationRetry is a publication that failed and is tried again. Beside is what else
// failed in that pass (a writer not released, a session not recorded), nil if nothing did.
type publicationRetry struct{ refused, beside error }

func (r *publicationRetry) Error() string { return errors.Join(r.refused, r.beside).Error() }
func (r *publicationRetry) Unwrap() []error {
	if r.beside == nil {
		return []error{r.refused}
	}

	return []error{r.refused, r.beside}
}

func retryPublication(refused, beside error) error {
	return &publicationRetry{refused: refused, beside: beside}
}

// errStoreNotAsked is why a publication waits while the breaker is open.
var errStoreNotAsked = errors.New("the cache store has stopped answering, so it is not asked")

// sayRetry logs a publication still owed: its failure once a publication, where a line a
// pass was hundreds, and its wait for the breaker once; repeats are at debug. ANYTHING
// THAT FAILED BESIDE THE PUBLICATION IS SAID EVERY TIME, since nothing else reports it.
func (s *CacheService) sayRetry(
	ctx context.Context, session *cacheSession, slot int, attachment *cacheAttachment, err error,
) {
	level := slog.LevelWarn
	repeat := func(said *bool) {
		if *said {
			level = slog.LevelDebug
		}
		*said = true
	}
	if err == nil {
		err = errStoreNotAsked
		repeat(&attachment.waitSaid)
	} else if retry, ok := errors.AsType[*publicationRetry](err); ok && retry.beside == nil {
		repeat(&attachment.retrySaid)
	} else if ok {
		attachment.retrySaid = true
	}
	s.log.Log(ctx, level, "could not yet publish a cache a completed job wrote; will retry",
		"instance", session.instance, "slot", slot, "error", err)
}

// errPublicationPending is a closed session kept for a publication still owed.
var errPublicationPending = errors.New("publication pending")

// OnlyPublicationsPending says every failure in what RetryClosed answered is a publication
// still owed, which is logged where it first failed and again when it ends.
func OnlyPublicationsPending(err error) bool {
	if joined, ok := errors.AsType[interface {
		error
		Unwrap() []error
	}](err); ok {
		return !slices.ContainsFunc(joined.Unwrap(), func(err error) bool { return !OnlyPublicationsPending(err) })
	}

	return errors.Is(err, errPublicationPending)
}

// supersededBy is the store's word that a cas publication lost its key to another
// generation, decided under the store's own lock. NOT A POINTER THAT IS GONE, which holds
// no generation for cas to keep, nor any other conflict, nor last-write-wins, which goes
// again from whatever the pointer names.
func supersededBy(attachment *cacheAttachment, err error) (*storecontract.PointerMovedError, bool) {
	moved, ok := errors.AsType[*storecontract.PointerMovedError](err)

	return moved, ok && moved.Current != "" && attachment.Publication != publicationLWW
}

// stillAuthorised asks the kill switch again before anything is written.
//
// THE AUTHORITY ITSELF IS NOT RE-DECIDED. The control plane decided it at the
// job's completion, from GitHub's record of the run and the repository's
// default branch read fresh, and the binding it was decided from is settled
// and gone soon after. What can change between the completion and this pass
// (seconds, at most publishWindow) and must stop a publication is an
// operator's kill switch, which is asked here. A default branch renamed inside
// that window is the accepted residual: the writes are those of a run GitHub
// proved was on the then-default branch.
func (s *CacheService) stillAuthorised(
	ctx context.Context, session *cacheSession, attachment *cacheAttachment,
) (bool, string) {
	if !s.kindAllowed(ctx, attachmentKind(attachment), session.cache.Owner, session.cache.Repository) {
		return false, "the cache is disabled for this repository"
	}

	return true, ""
}

// pendingPublication reports whether an attachment still has a clone a
// publication is waiting on.
func pendingPublication(attachment *cacheAttachment) bool {
	if attachment.Intent == nil {
		return false
	}
	journal := attachment.Journal

	return journal == nil || (!journal.Consumed && journal.Phase != phaseAbandoned &&
		journal.Phase != phasePublished)
}

// sessionKindAllowed asks the kill switch about a cache for the session's
// static scope, as the plane answers now: what a publication is decided by.
// Serving a job asks sessionServingPolicy, or oneShotServingPolicy for a decision
// made once for it.
func (s *CacheService) sessionKindAllowed(ctx context.Context, session *cacheSession,
	kind config.CacheKind,
) bool {
	return s.sessionKindPolicy(ctx, session, kind) == policyAllowed
}

// sessionKindPolicy is sessionKindAllowed's answer with could-not-tell kept
// apart.
func (s *CacheService) sessionKindPolicy(ctx context.Context, session *cacheSession,
	kind config.CacheKind,
) policyAnswer {
	// A SESSION WITH NO REPOSITORY IS NOTHING A KILL SWITCH CAN NAME: blocks are
	// by repository or by its owner, and the ledger answers only for a
	// repository. A trusted-only tier without a cache scope is one.
	owner, repository := session.cacheOwner(), session.cacheRepository()
	if owner == "" || repository == "" {
		return policyAllowed
	}

	return s.kindPolicy(ctx, kind, owner, repository)
}

// sessionServingPolicy is servingPolicy for the session's static scope: what
// serving the session's job from a cache asks, never a publication.
func (s *CacheService) sessionServingPolicy(ctx context.Context, session *cacheSession,
	kind config.CacheKind,
) policyAnswer {
	answer, _ := s.sessionServingPolicyAt(ctx, session, kind)

	return answer
}

// oneShotPolicyWait bounds how long a decision made once for a job asks the
// kill switch again while the plane cannot answer and nothing it allowed is
// remembered, and oneShotPolicyPause is the pause between two asks, each of
// which keeps its own actionsPolicyLimit (#1773). On 2026-12-08 a single ask
// that timed out decided a job's sticky disk unavailable while the same node
// waited up to 30 s for that job's binding; the node logged 147 timed-out asks
// that evening, 30 of them with nothing remembered.
//
// oneShotSpentFor is how long after a session's window ended unanswered its next
// one-shot decision asks once: a job's Docker store and its sticky disks are
// decided one after another, and a plane that did not answer the first window
// would otherwise cost the job one for each.
const (
	oneShotPolicyWait  = 15 * time.Second
	oneShotPolicyPause = 2 * time.Second
	oneShotSpentFor    = 30 * time.Second
)

// planeUnanswered is an error the control plane gave no answer to, as nodeclient
// marks it without this package importing it.
type planeUnanswered interface {
	error
	NoAnswer()
}

// planeDidNotAnswer is whether an ask failed because the plane gave no answer: a
// refusal of this node, a superseded process or an answer that could not be read
// is the plane's word, and asking it again says nothing new.
func planeDidNotAnswer(err error) bool {
	unanswered, _ := errors.AsType[planeUnanswered](err)

	return unanswered != nil
}

// oneShotPause is oneShotPolicyPause give or take a quarter, so the jobs that met
// a silent plane together do not ask it again in step.
func oneShotPause() time.Duration {
	return oneShotPolicyPause*3/4 + rand.N(oneShotPolicyPause/2+1) //nolint:gosec // a pause's spread decides nothing; no secret rests on it
}

// oneShotServingPolicy is sessionServingPolicy for a decision made once for a
// job, a sticky disk's attach or the Docker image store's: an ask the plane gave
// no answer to, with nothing it allowed remembered, is asked again after a pause
// while that ask, its own bound included, would end within oneShotPolicyWait,
// until ctx ends. A definite answer ends it at once, a remembered "allowed"
// serves as it does for any other serving ask, and what is still could-not-tell
// at the end is could-not-tell. A session whose last window ended unanswered
// within oneShotSpentFor asks once. It holds no lock of the session's, so it is
// asked before the session's lock is taken.
func (s *CacheService) oneShotServingPolicy(ctx context.Context, session *cacheSession,
	kind config.CacheKind,
) policyAnswer {
	owner, repository := session.cacheOwner(), session.cacheRepository()
	if owner == "" || repository == "" {
		return policyAllowed
	}
	started := s.now()
	deadline := started.Add(oneShotPolicyWait)
	spent := session.oneShotUnanswered.Load()
	retry := spent == 0 || started.Sub(time.Unix(0, spent)) >= oneShotSpentFor
	for asks := 1; ; asks++ {
		answer, err := s.askKindPolicy(ctx, kind, owner, repository)
		if answer != policyUnknown {
			if asks > 1 {
				s.log.Info("the cache kill switch answered once it was asked again", "kind", kind,
					"owner", owner, "repository", repository, "asks", asks,
					"waited", s.now().Sub(started).Round(time.Millisecond))
			}

			return answer
		}
		_, remembered := s.policyMemo.standing(kind, owner, repository, s.now())
		pause := oneShotPause()
		// ANOTHER ASK ONLY OF A PLANE THAT GAVE NO ANSWER, and only if it ends by the
		// deadline, its own bound included.
		if remembered || !retry || !planeDidNotAnswer(err) ||
			s.now().Add(pause+actionsPolicyLimit).After(deadline) || ctx.Err() != nil || s.wait(ctx, pause) != nil {
			answer, _ = s.rememberedPolicy(kind, owner, repository, err)
			if answer == policyUnknown && asks > 1 {
				session.oneShotUnanswered.Store(s.now().UnixNano())
				s.log.Info("the cache kill switch was asked again and gave no answer", "kind", kind,
					"owner", owner, "repository", repository, "asks", asks,
					"waited", s.now().Sub(started).Round(time.Millisecond))
			}

			return answer
		}
	}
}

// sessionServingPolicyAt is sessionServingPolicy with when its answer was
// given (servingPolicyAt).
func (s *CacheService) sessionServingPolicyAt(ctx context.Context, session *cacheSession,
	kind config.CacheKind,
) (policyAnswer, time.Time) {
	owner, repository := session.cacheOwner(), session.cacheRepository()
	if owner == "" || repository == "" {
		return policyAllowed, s.now()
	}

	return s.servingPolicyAt(ctx, kind, owner, repository)
}

// volumeCeiling is the largest volume a cache setting admits.
func volumeCeiling(setting config.CacheSetting) int64 {
	if setting.MaxSize <= 0 || int64(setting.MaxSize) > cacheVolumeLimit {
		return cacheVolumeLimit
	}

	return int64(setting.MaxSize)
}

// cloneOrCreate is the volume a job asked for: a clone of key's newest generation no
// larger than ceiling, or a fresh volume of size, which it also answers cold for.
func (s *CacheService) cloneOrCreate(
	ctx context.Context, session, key string, ceiling, size int64,
) (storecontract.Volume, bool, error) {
	volume, cold, err := s.cloneWithin(ctx, session, key, ceiling)
	if cold {
		volume, err = s.handOver(session, "a new volume", func() (storecontract.Volume, error) {
			return s.store.Create(ctx, key, size)
		})
	}

	return volume, cold, err
}

// cloneRefOrCreate is a ref-scoped job's sticky disk (#1720): own's newest generation,
// else the first of from's cloned into own, else a fresh volume of own, the only one it
// answers cold for. A store that cannot clone across keys starts own cold.
func (s *CacheService) cloneRefOrCreate(
	ctx context.Context, session, own string, from []string, ceiling, size int64,
) (storecontract.Volume, bool, error) {
	volume, cold, err := s.cloneWithin(ctx, session, own, ceiling)
	if err != nil || !cold {
		return volume, cold, err
	}

	if cross, ok := s.store.(storecontract.CrossKeyCloner); ok {
		for _, source := range from {
			volume, cold, err = s.cloneWithinBy(ctx, session, own, ceiling, func() (storecontract.Volume, error) {
				return cross.CloneAs(ctx, source, "", own)
			})
			if err != nil || !cold {
				return volume, cold, err
			}
		}
	}

	volume, err = s.handOver(session, "a new volume", func() (storecontract.Volume, error) {
		return s.store.Create(ctx, own, size)
	})

	return volume, true, err
}

// expectedGeneration is the generation of its own key a volume's publication expects to
// replace: the one it was cloned from, or, for a volume a CloneAs cloned from another key,
// which it was only because its own had none, nothing.
func expectedGeneration(volume storecontract.Volume) string {
	if volume.Source != "" {
		return ""
	}

	return volume.Generation
}

// cloneWithin clones a key's current generation, or reports a cold cache.
func (s *CacheService) cloneWithin(
	ctx context.Context, session, key string, ceiling int64,
) (storecontract.Volume, bool, error) {
	return s.cloneWithinBy(ctx, session, key, ceiling, func() (storecontract.Volume, error) {
		return s.store.Clone(ctx, key, "")
	})
}

// cloneWithinBy is cloneWithin by clone, which makes a clone for key.
//
// A GENERATION LARGER THAN THE CEILING IS NOT HANDED OUT: its clone is
// discarded and the job starts cold at its own size, so lowering a tier's
// max_size re-seeds its caches rather than leaving them at the old size. A store
// that cannot say how large a clone is keeps it.
func (s *CacheService) cloneWithinBy(
	ctx context.Context, session, key string, ceiling int64, clone func() (storecontract.Volume, error),
) (storecontract.Volume, bool, error) {
	volume, err := s.handOver(session, "a clone", clone)
	if errors.Is(err, storecontract.ErrMiss) {
		return storecontract.Volume{}, true, nil
	}
	if err != nil {
		return storecontract.Volume{}, false, err
	}
	sizer, ok := s.store.(storecontract.VolumeSizer)
	if !ok {
		return volume, false, nil
	}
	size, known := s.volumeSize(ctx, sizer, key, volume)
	if !known || size <= ceiling {
		return volume, false, nil
	}
	// A CLONE THAT CANNOT BE DISCARDED IS KEPT AND USED, oversized, rather than
	// dropped: nothing has recorded it yet, so returning without it would lose
	// the only handle anything has on it. A discard unmaps first and may fail after
	// that, though, so its device is proved again before anything is given it: the
	// number may already be another job's disk. One that cannot be is not used, and
	// the store's eviction collects it once its lease runs out unrenewed.
	if err := s.store.Discard(ctx, volume); err != nil {
		device, proveErr := s.provenDevice(ctx, volume)
		if proveErr != nil {
			return storecontract.Volume{}, false, errors.Join(
				fmt.Errorf("discard a cache generation larger than its tier allows: %w", err), proveErr)
		}
		s.log.Warn("could not discard a cache generation larger than its tier allows; using it",
			"key", key, "generation", volume.Generation, "size", size, "ceiling", ceiling,
			"error", err)
		volume.Device = device

		return volume, false, nil
	}
	s.log.Info("a cache generation is larger than its tier allows; starting cold",
		"key", key, "generation", volume.Generation, "size", size, "ceiling", ceiling)

	return storecontract.Volume{}, true, nil
}

// volumeSize is how large a clone is, when the store can say. One it cannot
// size is used as it is, as a store with no sizer's always is.
func (s *CacheService) volumeSize(
	ctx context.Context, sizer storecontract.VolumeSizer, key string, volume storecontract.Volume,
) (int64, bool) {
	size, err := sizer.SizeOf(ctx, volume)
	if err != nil {
		s.log.Warn("could not read a cache generation's size; using it",
			"key", key, "generation", volume.Generation, "error", err)

		return 0, false
	}

	return size, true
}

// policyAnswer is what the kill switch said about a cache. The zero value is
// could-not-tell.
type policyAnswer int

const (
	policyUnknown policyAnswer = iota
	policyAllowed
	policyRefused
)

// kindAllowed asks the kill switch about one cache for a repository. Could not
// tell is refused: a publication the switch might forbid does not happen.
func (s *CacheService) kindAllowed(ctx context.Context, kind config.CacheKind,
	owner, repository string,
) bool {
	return s.kindPolicy(ctx, kind, owner, repository) == policyAllowed
}

// kindPolicy is kindAllowed's answer with could-not-tell kept apart, for a
// caller that records what the cache did: an unreadable switch is not one that
// refused. It is the plane's answer now and nothing else, which is what a
// publication is decided by.
func (s *CacheService) kindPolicy(ctx context.Context, kind config.CacheKind,
	owner, repository string,
) policyAnswer {
	answer, err := s.askKindPolicy(ctx, kind, owner, repository)
	if answer == policyUnknown {
		s.log.Warn("the cache kill switch could not be read; the cache is not used",
			"kind", kind, "owner", owner, "repository", repository, "error", err)
	}

	return answer
}

// servingPolicy is the kill switch's answer for serving a job from a cache:
// the plane's answer now, or, while the plane cannot be asked, its last
// "allowed" for that cache of that repository if that is younger than
// policyRememberedFor. A publication never uses it: what it writes is read by
// later jobs, and its own pass retries inside its window.
func (s *CacheService) servingPolicy(ctx context.Context, kind config.CacheKind,
	owner, repository string,
) policyAnswer {
	answer, _ := s.servingPolicyAt(ctx, kind, owner, repository)

	return answer
}

// servingPolicyAt is servingPolicy with when its answer was given: when the
// plane was asked, or when it gave the remembered answer. A session that skips
// asking for a while after an "allowed" counts that while from here
// (allowedAt), so it never serves past the remembered answer's age.
func (s *CacheService) servingPolicyAt(ctx context.Context, kind config.CacheKind,
	owner, repository string,
) (policyAnswer, time.Time) {
	asked := s.now()
	answer, err := s.askKindPolicy(ctx, kind, owner, repository)
	if answer != policyUnknown {
		return answer, asked
	}

	return s.rememberedPolicy(kind, owner, repository, err)
}

// rememberedPolicy is what serving falls back to when the plane could not be
// asked: allowed while the last "allowed" stands, could-not-tell otherwise,
// with when the remembered answer was given.
func (s *CacheService) rememberedPolicy(kind config.CacheKind, owner, repository string,
	err error,
) (policyAnswer, time.Time) {
	now := s.now()
	if answered, ok := s.policyMemo.standing(kind, owner, repository, now); ok {
		s.log.Warn("the cache kill switch could not be read; serving by its last answer, which allowed this cache",
			"kind", kind, "owner", owner, "repository", repository,
			"answered", now.Sub(answered).Round(time.Second), "error", err)

		return policyAllowed, answered
	}
	s.log.Warn("the cache kill switch could not be read; the cache is not used",
		"kind", kind, "owner", owner, "repository", repository, "error", err)

	return policyUnknown, now
}

// askKindPolicy asks the plane and records what it answered: an "allowed" is
// remembered and a refusal forgets it.
func (s *CacheService) askKindPolicy(ctx context.Context, kind config.CacheKind,
	owner, repository string,
) (policyAnswer, error) {
	if s.policy == nil {
		return policyAllowed, nil
	}
	ask := s.policyMemo.begin(s.now())
	policyCtx, cancel := context.WithTimeout(ctx, actionsPolicyLimit)
	defer cancel()
	allowed, err := s.policy.CacheAllowed(policyCtx, kind, owner, repository)

	return s.notePolicy(kind, owner, repository, allowed, err, ask), err
}

// notePolicy turns one answer of the plane, to an ask begun as ask, into a
// policyAnswer and records it.
func (s *CacheService) notePolicy(kind config.CacheKind, owner, repository string,
	allowed bool, err error, ask policyAsk,
) policyAnswer {
	switch {
	case err != nil:
		return policyUnknown
	case allowed:
		s.policyMemo.note(kind, owner, repository, true, ask)

		return policyAllowed
	default:
		s.policyMemo.note(kind, owner, repository, false, ask)

		return policyRefused
	}
}

// errActionsPublicationDisabled is a publication of an Actions cache entry the
// kill switch refused, as the plane answered at that moment: the operator's
// choice, recorded as disabled, never as billet's failure.
var errActionsPublicationDisabled = errors.New("the cache kill switch refused publishing this Actions cache entry")

// errActionsPublicationUnknown is a publication of an Actions cache entry whose
// kill switch could not be read at that moment.
var errActionsPublicationUnknown = errors.New("the cache kill switch could not be read, so this Actions cache entry is not published")

// actionsPublicationErr asks the plane now whether a session's Actions cache
// may publish what it saved, through the same reader actionsKeysFor asks for
// that session, and never by a remembered answer: a published entry is what
// later jobs restore. A refusal on a store's probation keeps the trial its
// finalize took until trialFor ends it, as any job that took one and then asked
// the store nothing does; giving it back could hand back another job's.
func (s *CacheService) actionsPublicationErr(ctx context.Context, session *cacheSession) error {
	var answer policyAnswer
	switch {
	case sessionPolicy(session).ByProof():
		answer = s.kindPolicy(ctx, config.CacheActions, session.cache.Owner, session.cache.Repository)
	case s.actionRule == nil:
		answer = policyUnknown
	default:
		ask := s.policyMemo.begin(s.now())
		policyCtx, cancel := context.WithTimeout(ctx, actionsPolicyLimit)
		allowed, err := s.actionRule.ActionsCacheAllowed(policyCtx, session.owner, session.repository)
		cancel()
		answer = s.notePolicy(config.CacheActions, session.owner, session.repository, allowed, err, ask)
		if answer == policyUnknown {
			s.log.Warn("the cache kill switch could not be read; this Actions cache entry is not published",
				"instance", session.instance, "owner", session.owner, "repository", session.repository,
				"error", err)
		}
	}
	switch answer {
	case policyAllowed:
		return nil
	case policyRefused:
		return errActionsPublicationDisabled
	default:
		return errActionsPublicationUnknown
	}
}

func attachmentKind(attachment *cacheAttachment) config.CacheKind {
	if attachment.Docker {
		return config.CacheDocker
	}

	return config.CacheSticky
}

// SettleCompleted records what a completed job's caches may publish, while the
// runner still holds its lease.
//
// NOTHING IS PUBLISHED HERE. A default-branch session's authorised attachments
// get a durable intent, and the cache loop publishes them after the compute is
// proved gone, off the node's command path; the one thing done in line is the
// Docker store's readiness handshake, because it needs the guest alive. A
// session already closing is not waited for: its storage is busy and a
// redelivered completion must not queue behind it, and it records nothing more.
func (s *CacheService) SettleCompleted(
	ctx context.Context, instance string, succeeded bool, authority dispatch.CacheAuthority,
) error {
	session := s.sessionOf(instance)
	if session == nil {
		return nil
	}
	// A DECISION TO RECORD NOTHING SAYS SO. A completed job's writes are
	// discarded with the session, so without these a publication that never
	// happened leaves no line at all: a default-branch job on an EC2 tier published
	// nothing on 2026-10-25, and its node's log could not say which of these held.
	//
	// A CLOSING SESSION IS NOT ONE THAT WILL NOT PUBLISH: an intent an earlier
	// completion recorded still publishes in its cleanup. Only this one adds nothing.
	if session.closing.Load() {
		s.log.Info("a completion recorded no publication: its session is already closing, "+
			"and what an earlier one recorded stands", "instance", instance)

		return nil
	}

	// A PULL REQUEST'S OWN REF publishes its ref-scoped sticky disks and Go cache and
	// nothing else (#1720): every other cache, and the Docker store, publishes only as the
	// default branch may.
	defaultAllowed := publicationAllowed(session, succeeded, authority)
	refAllowed := succeeded && authorisesRefPublication(session, authority, authority.Ref)
	if !defaultAllowed && !refAllowed {
		s.log.Info("a completed job's caches will not publish", "instance", instance,
			"policy", sessionPolicy(session), "succeeded", succeeded, "proven", authority.Proven,
			"provisional", authority.Provisional, "publish_default", authority.PublishDefault,
			"write_own_ref", authority.WriteOwnRef, "event", authority.Event, "ref", authority.Ref)

		return nil
	}
	intent := &publishIntent{LeaseID: authority.LeaseID, JobID: authority.JobID,
		RunID: authority.RunID, At: s.now()}

	if err := lockCacheSession(ctx, session); err != nil {
		return err
	}
	// THE CONTENT-ADDRESSED CACHES PUBLISH UNDER EITHER POLICY, always from the
	// cache loop after the compute is gone.
	for _, hv := range session.hosts {
		if hv.Dirty && hostPublishes(session, hv, defaultAllowed, authority) {
			hv.Intent = intent
		}
	}
	if sessionPolicy(session) == config.CachePublishTrustedOnly {
		err := s.persistSession(session)
		session.mu.Unlock()
		if err != nil {
			return err
		}

		return s.SettleDocker(ctx, instance, succeeded)
	}
	for slot, attachment := range session.slots {
		if attachment == nil || attachment.Docker || !attachment.Deferred || !attachment.Ready {
			continue
		}

		if attachmentPublishes(session, attachment, authority) {
			attachment.Intent = intent
		} else {
			s.log.Info("a completed job's sticky disk will not publish: its job may not write its key",
				"instance", instance, "slot", slot, "key", attachment.Volume.Key, "ref", attachment.Ref,
				"job_ref", authority.Ref)
		}
	}
	err := s.persistSession(session)
	docker := session.slots[0] != nil && session.slots[0].Docker
	session.mu.Unlock()
	if err != nil || !docker || !defaultAllowed {
		return err
	}

	attachment, err := s.awaitDockerReady(ctx, session)
	if errors.Is(err, errNoDockerStore) {
		s.log.Info("a completed job's Docker image store will not publish: its guest "+
			"discarded or replaced it, or never mounted one", "instance", instance)

		return nil
	}
	if err != nil {
		return err
	}
	defer session.mu.Unlock()
	attachment.Intent = intent

	return s.persistSession(session)
}
