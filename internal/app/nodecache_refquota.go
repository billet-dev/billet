package app

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/deadline"
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// refQuotaHolder is a store that holds a repository's pull requests' ref keys to a quota
// recorded in it (#1720): the Ceph store.
type refQuotaHolder interface {
	RefQuotas(ctx context.Context) (map[string]int64, int, error)
	KeyGenerations(ctx context.Context) (ceph.GenerationReport, error)
	KeyBytes(ctx context.Context, keys []string) (ceph.KeyByteCount, error)
	SetQuotaMarks(ctx context.Context, scopes []string, take []ceph.QuotaMark) ([]string, error)
}

// refQuotaIdle is how long a ref key must have gone unused before a quota takes it, the
// grace a job that read its pointer lock-free has to clone it, as the full pass gives a
// key taken.
const refQuotaIdle = time.Hour

// refQuotaTaking is what holdRefQuotas decided for one scope: the keys it takes, least
// recently used first, and why it took none where it took none.
type refQuotaTaking struct {
	scope         string
	bytes, quota  int64
	take          []ceph.QuotaMark
	couldNotTell  string
	stillOverHeld bool
	// going is what keys with no pointer hold, removed already or soon.
	going int64
}

// refQuotaPlan is a pass's decision for every scope with a recorded quota, and for every
// repository whose closed pull requests its plane listed.
type refQuotaPlan struct {
	scopes     []string
	takings    []refQuotaTaking
	retirings  []refRetiring
	unreadable int
	// leave are the keys the pass could not judge, whose marks stand: an Actions cache whose
	// pull request GitHub's list, unread or cut short, does not say is open or closed, and, where
	// the count failed, every key a quota governs.
	leave []ceph.QuotaMark
	// uncounted is why the pull requests' caches could not be counted, so none is held to a
	// quota this pass; what is retired needs no count.
	uncounted error
}

// closedPullsAsker asks the plane which of a repository's pull requests GitHub lists
// as closed (#1733): the node's client.
type closedPullsAsker interface {
	ClosedPullRequests(ctx context.Context, owner, repository string) (nodeapi.ClosedPullRequestsResponse, error)
	// WireVersion is the version the node registered at, 0 before it has.
	WireVersion() int
}

const (
	// closedPullsAskTimeout bounds one repository's question to the plane, which may read GitHub,
	// up to twelve pages one after another, within two minutes.
	closedPullsAskTimeout = 150 * time.Second
	// closedPullsPassTimeout bounds every such question of a pass together: the pool's sweeps, the
	// one a full pool needs among them, wait for the pass to end.
	closedPullsPassTimeout = 5 * time.Minute
	// closedPullsRegisterWait is how long a pass waits for its node to register before it asks:
	// a node's first pass begins as it starts, and the next is hours away.
	closedPullsRegisterWait = 2 * time.Minute
	// closedPullsRegisterPoll is how often it looks.
	closedPullsRegisterPoll = 2 * time.Second
)

// planeAnswersClosed says the node is registered with a plane that answers which pull requests
// closed, waiting within closedPullsRegisterWait for the registration; a plane too old, or a node
// not registered by then, is asked nothing this pass.
func planeAnswersClosed(ctx context.Context, closed closedPullsAsker) bool {
	until := time.Now().Add(closedPullsRegisterWait)

	for closed.WireVersion() == 0 && time.Now().Before(until) {
		pause := time.NewTimer(closedPullsRegisterPoll)

		select {
		case <-ctx.Done():
			pause.Stop()

			return false
		case <-pause.C:
		}
	}

	return closed.WireVersion() >= nodeapi.VersionClosedPullRequests
}

// refRetiring is what a pass did with one repository's closed pull requests: the keys their
// merge refs published that it retires, or why it could not tell.
type refRetiring struct {
	scope, repository string
	retire            []ceph.QuotaMark
	// judged are the keys whose pull request the list answers for: listed as closed, or absent
	// from a list read whole.
	judged []string
	// whole says the list named every pull request closed in its window.
	whole bool
	// bytes is what the retired keys' records say was written to them.
	bytes        int64
	couldNotTell error
}

// refQuotaOutcome is how a full pass's marking ended.
type refQuotaOutcome struct {
	// failed says it could not make its plan or set it.
	failed bool
	// retiring are the scopes whose closed pull requests' caches it was taking when it stopped at
	// its budget, for the sweeps to go on with (#2712).
	retiring []string
}

// left is what the sweeps go on with after a full pass, given what they had before it: the pass's
// own alone, so a repository GitHub refuses for good is asked about no longer than to the next one,
// and what they had where the pass failed.
func (o refQuotaOutcome) left(before []string) []string {
	if o.failed {
		return before
	}

	return o.retiring
}

// sweepPass is one of the node's passes between full ones: the superseded and pressure sweeps,
// then, for the scopes retiring, the marks of closed pull requests' caches a full pass had no
// budget left to set (#2712), so a backlog goes sweep after sweep rather than once every
// cacheEvictionEvery. It answers the scopes still to go on with.
//
// ONLY WITH ROOM IN THE POOL, as the pressure sweep last read it, since the next sweep waits for
// this one to end; and for goOnLimit at most.
func sweepPass(ctx context.Context, storage cacheEvictor, namespace string, closed closedPullsAsker,
	retiring []string, log *slog.Logger,
) []string {
	room := sweepSuperseded(ctx, storage, log)
	if len(retiring) == 0 || !room {
		return retiring
	}

	ctx, cancel := context.WithTimeout(ctx, goOnLimit)
	defer cancel()

	ctx, ok := bindStore(ctx, storage, log)
	if !ok {
		return retiring
	}

	return goOnRetiring(ctx, storage, namespace, time.Now(), closed, retiring, log)
}

const (
	// goOnLimit is how long a sweep goes on with a full pass's marks, all told but for the lock's
	// release: the marking's own budget counts its holds of the lock, not its waits for it, and a
	// sweep that began late, behind a long full pass, has the next one due already. A budget's
	// marking took under two minutes with jobs asking for the lock (2026-12-28).
	goOnLimit = 3 * time.Minute
	// goOnAsking is how much of it the questions to the plane may take together, its registration
	// included, so what was answered is marked; and goOnAskTimeout bounds one.
	goOnAsking     = goOnLimit / 2
	goOnAskTimeout = 30 * time.Second
)

// closedAnswer is what the plane said of a repository's closed pull requests.
type closedAnswer struct {
	answer nodeapi.ClosedPullRequestsResponse
	err    error
}

// askedOnce asks the plane about a repository once a sweep, whatever scopes its tiers' trust gives it.
type askedOnce struct {
	closedPullsAsker
	answers map[string]closedAnswer
}

func (o *askedOnce) ClosedPullRequests(ctx context.Context, owner, repository string,
) (nodeapi.ClosedPullRequestsResponse, error) {
	name := owner + "/" + repository

	a, asked := o.answers[name]
	if !asked {
		a.answer, a.err = o.closedPullsAsker.ClosedPullRequests(ctx, owner, repository)
		o.answers[name] = a
	}

	return a.answer, a.err
}

// goOnRetiring marks the caches of the closed pull requests of the scopes retiring, and answers
// the scopes it did not finish, in the order the next sweep is to ask: every one where it stopped
// or failed or the index holds a record it could not read, one it did not reach, one whose list
// was cut short, and LAST THOSE THE PLANE COULD NOT TELL, so repositories slow to answer never keep
// the others from being asked.
//
// IT ONLY ADDS, unlike a full pass, which sets every mark: it names no scope, so the store touches
// no key but those it takes, and what it cannot judge, or another node's pass marked, is never
// undone every ten minutes. AND IT TAKES NOTHING FOR A QUOTA, whose count would not know what an
// earlier pass has already taken. The next full pass settles both. A key used since is judged again
// by the store under the lock, and not taken.
func goOnRetiring(ctx context.Context, storage any, namespace string, now time.Time, closed closedPullsAsker,
	retiring []string, log *slog.Logger,
) []string {
	holder, ok := storage.(refQuotaHolder)
	if !ok || closed == nil {
		return nil
	}

	report, err := holder.KeyGenerations(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("could not go on retiring closed pull requests' caches; will retry", "error", err)
		}

		return retiring
	}

	// THE INDEX IS READ FIRST, so a slow one takes nothing from the time to ask in.
	asking, done := context.WithTimeout(ctx, goOnAsking)
	defer done()

	// A PLANE THAT CANNOT SAY YET leaves everything to the next sweep.
	if !planeAnswersClosed(asking, closed) {
		return retiring
	}

	keys := map[string][]ceph.KeyGenerations{}
	for _, k := range report.Keys {
		if scope, _, ok := node.CacheKeyRef(namespace, k.Key); ok {
			keys[scope] = append(keys[scope], k)
		}
	}

	var (
		take                  []ceph.QuotaMark
		told, waiting, untold []string
	)

	once := &askedOnce{closedPullsAsker: closed, answers: map[string]closedAnswer{}}
	over := func() bool { return deadline.Passed(asking, time.Now()) != nil }

	for _, scope := range retiring {
		// NO READABLE KEY OF IT where a record was unreadable: that record may be its.
		if len(keys[scope]) == 0 && report.Unreadable > 0 {
			waiting = append(waiting, scope)

			continue
		}

		question, cancel := context.WithTimeout(asking, goOnAskTimeout)

		for _, r := range retireClosedPulls(question, once, namespace, keys[scope], now) {
			switch {
			// NOT REACHED, or cut short by the others' time, it had not its own, and is asked first
			// the next time.
			case r.couldNotTell != nil && over():
				waiting = append(waiting, scope)
			case r.couldNotTell != nil:
				untold = append(untold, scope)
			case !r.whole:
				waiting = append(waiting, scope)
			default:
				told = append(told, scope)
			}

			take = append(take, r.retire...)
		}

		cancel()
	}

	if ctx.Err() != nil {
		return retiring
	}

	// WHAT IS LEFT SHOULD THE MARKING STOP, and should it finish. A record nobody could read may
	// be a key of any scope.
	stopped := slices.Concat(waiting, told, untold)

	finished := slices.Concat(waiting, untold)
	if report.Unreadable > 0 {
		finished = stopped
	}

	if len(take) == 0 {
		return finished
	}

	marked, err := holder.SetQuotaMarks(ctx, nil, take)

	switch {
	case onlyBudgetStop(err):
		log.Info("went on retiring closed pull requests' caches within the sweep's budget; the next sweep goes on",
			"marked", len(marked), "of", len(take))

		return stopped
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		log.Info("stopped retiring closed pull requests' caches at the sweep's limit; the next sweep goes on",
			"error", err)

		return stopped
	case err != nil:
		if ctx.Err() == nil {
			log.Warn("could not go on retiring closed pull requests' caches; will retry", "error", err)
		}

		return stopped
	}

	log.Info("marked the caches of closed pull requests a full pass left", "marked", len(marked), "of", len(take))

	return finished
}

// holdRefQuotas holds every scope's pull requests' ref keys to the quota recorded for it
// (#1720): where what they hold is past it, it marks the keys used least long ago, none used
// within refQuotaIdle, until what is left is within it, and withdraws every other mark of
// every scope with a quota, so a repository back within its own keeps what it holds; the
// full pass that follows removes the marked keys by the proofs it takes of every generation.
// A count that falls short of whole is could-not-tell, and takes nothing unless even it is
// past the quota.
func holdRefQuotas(ctx context.Context, storage any, namespace string, now time.Time, closed closedPullsAsker,
	log *slog.Logger,
) refQuotaOutcome {
	holder, ok := storage.(refQuotaHolder)
	if !ok {
		return refQuotaOutcome{}
	}

	plan, err := planRefQuotas(ctx, holder, namespace, now, closed)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("could not hold pull requests' caches to their repositories' quotas; will retry",
				"error", err)
		}

		return refQuotaOutcome{failed: true}
	}

	if plan.unreadable > 0 {
		log.Warn("some repositories' quotas for their pull requests' caches could not be read; those "+
			"repositories are held to none this pass", "unreadable", plan.unreadable)
	}

	if plan.uncounted != nil && ctx.Err() == nil {
		log.Warn("could not count pull requests' caches, so none is held to its repository's quota this pass; "+
			"those of closed pull requests are retired all the same", "error", plan.uncounted)
	}

	var take []ceph.QuotaMark

	for _, r := range plan.retirings {
		switch {
		case errors.Is(r.couldNotTell, nodeclient.ErrPlaneTooOld):
		case r.couldNotTell != nil:
			log.Info("could not tell which of a repository's pull requests closed, so none of their caches is "+
				"retired this pass", "repository", r.repository, "reason", r.couldNotTell)
		case len(r.retire) > 0:
			// WHAT STILL STANDS OF THEM, one an earlier pass marked and no sweep has reached among it.
			log.Info("the caches of pull requests GitHub lists as closed are to go", "repository", r.repository,
				"keys", len(r.retire), "recorded_bytes", r.bytes)
		}

		take = append(take, r.retire...)
	}

	if len(plan.scopes) == 0 {
		return refQuotaOutcome{}
	}

	for _, t := range plan.takings {
		switch {
		case t.couldNotTell != "":
			log.Info("could not tell whether a repository's pull requests' caches are within its quota",
				"scope", t.scope, "quota", t.quota, "at_least", t.bytes, "reason", t.couldNotTell)
		case len(t.take) == 0 && t.stillOverHeld:
			log.Warn("a repository's pull requests' caches are past its quota, and every one is in use or going",
				"scope", t.scope, "quota", t.quota, "bytes", t.bytes, "going", t.going)
		}

		take = append(take, t.take...)
	}

	marked, err := holder.SetQuotaMarks(ctx, plan.scopes, slices.Concat(take, plan.leave))

	// STOPPED AT ITS BUDGET ALONE is no failure; anything joined to it, such as the lock's
	// release, is.
	if onlyBudgetStop(err) {
		log.Info("set some repositories' quota marks within the pass's budget; the sweeps go on with those of closed "+
			"pull requests, and the next pass sets the rest",
			"marked", len(marked), "of", len(take), "keys", firstKeys(marked))

		var outcome refQuotaOutcome
		for _, r := range plan.retirings {
			if len(r.retire) > 0 {
				outcome.retiring = append(outcome.retiring, r.scope)
			}
		}

		return outcome
	}

	if err != nil {
		if ctx.Err() == nil {
			log.Warn("could not take repositories' pull requests' caches past their quotas; will retry",
				"error", err, "marked", len(marked), "of", len(take), "keys", firstKeys(marked))
		}

		return refQuotaOutcome{failed: true}
	}

	if len(marked) > 0 {
		log.Info("took repositories' pull requests' caches: those of pull requests GitHub lists as closed, "+
			"and those past their quotas, least recently used first", "marked", len(marked), "of", len(take),
			"keys", firstKeys(marked))
	}

	return refQuotaOutcome{}
}

// loggedKeys bounds the keys one line names: a pass can mark hundreds.
const loggedKeys = 10

func firstKeys(keys []string) []string { return keys[:min(len(keys), loggedKeys)] }

// planRefQuotas decides which ref keys go: first those of every pull request its plane says
// GitHub lists as closed (#1733), then, for every scope with a recorded quota, the least
// recently used of the rest past it. A scope is in the plan, so its marks are set to exactly
// what it takes, only where it has a quota or its closed pull requests were listed. So a
// repository with no quota whose list could not be read keeps what earlier passes marked, and
// one with a quota has its earlier retirements withdrawn until its list is read again: both
// keep caches, never take one.
func planRefQuotas(ctx context.Context, holder refQuotaHolder, namespace string, now time.Time,
	closed closedPullsAsker,
) (refQuotaPlan, error) {
	quotas, unreadable, err := holder.RefQuotas(ctx)
	if err != nil {
		return refQuotaPlan{}, err
	}

	// THIS DEPLOYMENT'S SCOPES ALONE, since a pool may be shared, and another's marks are its
	// own passes' to set.
	for scope := range quotas {
		if _, ours := node.CacheKeyRepository(namespace, scope+"any/sticky-ref"); !ours {
			delete(quotas, scope)
		}
	}

	// A PLANE THAT CANNOT SAY is asked nothing, and its keys are not read for it.
	if closed != nil && !planeAnswersClosed(ctx, closed) {
		closed = nil
	}

	plan := refQuotaPlan{unreadable: unreadable}
	if len(quotas) == 0 && closed == nil {
		return plan, nil
	}

	report, err := holder.KeyGenerations(ctx)
	if err != nil {
		return refQuotaPlan{}, err
	}

	scopes := map[string]bool{}
	for scope := range quotas {
		scopes[scope] = true
	}

	retired, judged := map[string]bool{}, map[string]bool{}

	if closed != nil {
		for _, r := range retireClosedPulls(ctx, closed, namespace, report.Keys, now) {
			if r.couldNotTell == nil {
				scopes[r.scope] = true
			}

			for _, key := range r.judged {
				judged[key] = true
			}

			for _, m := range r.retire {
				retired[m.Key] = true
			}

			plan.retirings = append(plan.retirings, r)
		}
	}

	plan.scopes = slices.Sorted(maps.Keys(scopes))

	for _, k := range report.Keys {
		// NO QUOTA GOVERNS AN ACTIONS CACHE, so only the list says its mark goes or stands.
		if _, _, ok := node.CacheKeyRef(namespace, k.Key); ok && !judged[k.Key] && !node.CacheKeyIsRef(namespace, k.Key) {
			plan.leave = append(plan.leave, ceph.QuotaMark{Key: k.Key, Leave: true})
		}
	}

	byScope := map[string][]ceph.KeyGenerations{}
	var all []string

	for _, k := range report.Keys {
		// A RETIRED KEY IS GOING, and counted against no quota again.
		if !node.CacheKeyIsRef(namespace, k.Key) || retired[k.Key] {
			continue
		}

		for scope := range quotas {
			if strings.HasPrefix(k.Key, scope) {
				byScope[scope] = append(byScope[scope], k)
				all = append(all, k.Key)

				break
			}
		}
	}

	if len(all) == 0 {
		return plan, nil
	}

	count, err := holder.KeyBytes(ctx, all)
	if err != nil {
		// WHAT IS RETIRED STANDS WITHOUT A COUNT (#1733), which reads every image of the pool and
		// can run past its bound; what a quota marked before is not judged, and stands.
		plan.uncounted = err
		for _, key := range all {
			plan.leave = append(plan.leave, ceph.QuotaMark{Key: key, Leave: true})
		}

		return plan, nil
	}

	for _, scope := range slices.Sorted(maps.Keys(byScope)) {
		keys := byScope[scope]
		t := refQuotaTaking{scope: scope, quota: quotas[scope]}

		short := count.Unreadable > 0
		for _, k := range keys {
			t.bytes += count.Bytes[k.Key]
			short = short || count.Short[k.Key]
		}

		// AN "AT LEAST" WITHIN THE QUOTA COULD NOT TELL; one past it is past it.
		if t.bytes <= t.quota {
			if short {
				t.couldNotTell = "some of its caches' bytes could not be counted"
				plan.takings = append(plan.takings, t)
			}

			continue
		}

		// LEAST RECENTLY USED FIRST, a key used within refQuotaIdle never.
		slices.SortStableFunc(keys, func(a, b ceph.KeyGenerations) int {
			if n := a.LastUsed.Compare(b.LastUsed); n != 0 {
				return n
			}

			return cmp.Compare(a.Key, b.Key)
		})

		left := t.bytes
		for _, k := range keys {
			if left <= t.quota {
				break
			}

			// NOTHING COUNTED IS NOTHING FREED, a key used within the hour may be cloned yet, and
			// one with no pointer is going already, its bytes counted as left until they are.
			if k.Current == "" {
				t.going += count.Bytes[k.Key]

				continue
			}

			if now.Sub(k.LastUsed) < refQuotaIdle || count.Bytes[k.Key] == 0 {
				continue
			}

			t.take = append(t.take, ceph.QuotaMark{Key: k.Key, LastUsed: k.LastUsed})
			left -= count.Bytes[k.Key]
		}

		t.stillOverHeld = left > t.quota
		plan.takings = append(plan.takings, t)
	}

	return plan, nil
}

// retireClosedPulls asks the plane, for each repository among keys that name their ref, which of its pull
// requests GitHub lists as closed, and retires each key their merge refs published that has a
// pointer and was last used before GitHub was asked and not within refQuotaIdle: a job that read
// a pointer lock-free has its grace, and a pull request reopened and used within the hour keeps
// its caches. One reopened while the plane remembers its list (a quarter-hour), whose first job has
// not yet used its caches, may lose them, which costs that job a cold start and nothing else: a
// use clears a mark, and the removal asks again that nothing used the key since.
//
// A repository is asked about once, whatever scopes its tiers' trust gives it, and those a pass
// has no time left to ask about within closedPullsPassTimeout are could-not-tell.
func retireClosedPulls(ctx context.Context, closed closedPullsAsker, namespace string, keys []ceph.KeyGenerations,
	now time.Time,
) []refRetiring {
	type held struct {
		key    ceph.KeyGenerations
		digest string
	}

	byScope := map[string][]held{}
	repositories := map[string]string{}

	for _, k := range keys {
		scope, digest, ok := node.CacheKeyRef(namespace, k.Key)
		if !ok {
			continue
		}

		repository, _ := node.CacheKeyRepository(namespace, k.Key)
		byScope[scope] = append(byScope[scope], held{key: k, digest: digest})
		repositories[scope] = repository
	}

	type answered struct {
		answer nodeapi.ClosedPullRequestsResponse
		err    error
	}

	var out []refRetiring

	answers := map[string]answered{}

	passing, done := context.WithTimeout(ctx, closedPullsPassTimeout)
	defer done()

	for _, scope := range slices.Sorted(maps.Keys(byScope)) {
		r := refRetiring{scope: scope, repository: repositories[scope]}
		owner, name, _ := strings.Cut(r.repository, "/")

		a, asked := answers[r.repository]
		if !asked {
			// THE TIME ITSELF, since the last question can end at the pass's own bound, before the
			// pass's context is told.
			if a.err = deadline.Passed(passing, time.Now()); a.err == nil {
				asking, cancel := context.WithTimeout(passing, closedPullsAskTimeout)
				a.answer, a.err = closed.ClosedPullRequests(asking, owner, name)

				cancel()
			}

			answers[r.repository] = a
		}

		answer, err := a.answer, a.err
		if err != nil {
			r.couldNotTell = err
			out = append(out, r)

			// THE REST WAIT FOR THE NEXT PASS once this one is over.
			if ctx.Err() != nil {
				break
			}

			continue
		}

		digests := make(map[string]bool, len(answer.Numbers))
		for _, n := range answer.Numbers {
			digests[node.PullRequestDigest(n)] = true
		}

		r.whole = answer.Whole

		for _, h := range byScope[scope] {
			if answer.Whole || digests[h.digest] {
				r.judged = append(r.judged, h.key.Key)
			}

			if digests[h.digest] && h.key.Current != "" && h.key.LastUsed.Before(answer.AsOf) &&
				now.Sub(h.key.LastUsed) >= refQuotaIdle {
				r.retire = append(r.retire, ceph.QuotaMark{Key: h.key.Key, LastUsed: h.key.LastUsed})
				r.bytes += h.key.RecordedBytes
			}
		}

		out = append(out, r)
	}

	return out
}

// onlyBudgetStop says err is SetQuotaMarks' stop at its budget and nothing else, however it was
// joined: the cache lock's release joins its own error, nil or not, to its work's.
func onlyBudgetStop(err error) bool {
	if err == ceph.ErrQuotaMarkBudget { //nolint:errorlint // the sentinel itself, never one wrapping it
		return true
	}

	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) == 0 {
		return false
	}

	for _, e := range joined.Unwrap() {
		if !onlyBudgetStop(e) {
			return false
		}
	}

	return true
}
