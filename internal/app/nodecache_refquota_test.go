package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeclient"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// quotaHolder is a store holding ref keys to recorded quotas, saying what it is asked.
type quotaHolder struct {
	quotas map[string]int64
	report ceph.GenerationReport
	count  ceph.KeyByteCount
	// countErr fails the count of the pool's bytes.
	countErr error
	expired  [][]string
	marks    []ceph.QuotaMark
	scopes   [][]string
	// left are the keys a pass said it could not judge.
	left    []string
	unread  int
	markErr error
}

func (q *quotaHolder) RefQuotas(context.Context) (map[string]int64, int, error) {
	return q.quotas, q.unread, nil
}

func (q *quotaHolder) KeyGenerations(context.Context) (ceph.GenerationReport, error) {
	return q.report, nil
}

// KeyBytes answers for the keys asked alone, as the store does.
func (q *quotaHolder) KeyBytes(_ context.Context, keys []string) (ceph.KeyByteCount, error) {
	if q.countErr != nil {
		return ceph.KeyByteCount{}, q.countErr
	}

	out := ceph.KeyByteCount{Bytes: map[string]int64{}, Short: map[string]bool{}, Unreadable: q.count.Unreadable}
	for _, k := range keys {
		if b, ok := q.count.Bytes[k]; ok {
			out.Bytes[k] = b
		}

		if q.count.Short[k] {
			out.Short[k] = true
		}
	}

	return out, nil
}

// SetQuotaMarks records the keys a pass took, and the scopes it set, once a pass.
func (q *quotaHolder) SetQuotaMarks(_ context.Context, scopes []string, take []ceph.QuotaMark,
) ([]string, error) {
	q.scopes = append(q.scopes, slices.Clone(scopes))

	keys := []string{}
	for _, m := range take {
		if m.Leave {
			q.left = append(q.left, m.Key)

			continue
		}

		q.marks = append(q.marks, m)
		keys = append(keys, m.Key)
	}

	if len(keys) > 0 {
		q.expired = append(q.expired, keys)
	}

	return keys, q.markErr
}

const quotaNamespace = "dep/site"

// refKeyOf is a ref-scoped sticky disk key of repository under quotaNamespace.
func refKeyOf(repository, ref string) string {
	return quotaNamespace + ".scoped/untrusted/" + repository + "/any/sticky-ref/" + strings.Repeat(ref, 64) + "/npm"
}

// A REPOSITORY PAST ITS QUOTA LOSES ITS PULL REQUESTS' CACHES USED LEAST RECENTLY, UNTIL WHAT
// IS LEFT IS WITHIN IT (#1720): never one used within the hour, never another repository's
// or its default branch's, and nothing of a repository within its quota.
func TestARepositoryPastItsQuotaLosesItsLeastRecentlyUsedCaches(t *testing.T) {
	t.Parallel()

	now := time.Now()
	oldest, older, recent := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b"), refKeyOf("acme/api", "c")
	newest := refKeyOf("acme/api", "d")
	defaultBranch := quotaNamespace + ".scoped/untrusted/acme/api/any/sticky/npm"
	other := refKeyOf("acme/web", "e")

	holder := &quotaHolder{
		quotas: map[string]int64{
			quotaNamespace + ".scoped/untrusted/acme/api/": 10 << 30,
			quotaNamespace + ".scoped/untrusted/acme/web/": 10 << 30,
		},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: newest, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-3 * time.Hour)},
			{Key: recent, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-10 * time.Minute)},
			{Key: older, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-5 * time.Hour)},
			{Key: oldest, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-9 * time.Hour)},
			{Key: defaultBranch, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-48 * time.Hour)},
			{Key: other, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-48 * time.Hour)},
		}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{
			oldest: 4 << 30, older: 4 << 30, recent: 4 << 30, newest: 4 << 30, other: 9 << 30,
		}},
	}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.DiscardHandler))

	// 16 GiB OVER 10: the oldest two go, and what is left (8 GiB) is within it, so the one
	// used within the hour is never reached.
	if want := [][]string{{oldest, older}}; !slices.EqualFunc(holder.expired, want, slices.Equal) {
		t.Fatalf("took %v; want %v", holder.expired, want)
	}

	// EACH AS THE PLAN READ IT, which the store marks it only if still so.
	if want := []ceph.QuotaMark{{Key: oldest, LastUsed: now.Add(-9 * time.Hour)},
		{Key: older, LastUsed: now.Add(-5 * time.Hour)}}; !slices.Equal(holder.marks, want) {
		t.Fatalf("marked %+v; want %+v", holder.marks, want)
	}
}

// A COUNT THAT IS ONLY "AT LEAST" AND WITHIN THE QUOTA TAKES NOTHING, AND SAYS SO (#1720); one
// past it, at least, is past it.
func TestAnAtLeastCountTakesOnlyPastItsQuota(t *testing.T) {
	t.Parallel()

	now := time.Now()
	a, b := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b")
	scope := quotaNamespace + ".scoped/untrusted/acme/api/"

	for name, tc := range map[string]struct {
		bytes      int64
		unreadable int
		take       bool
	}{
		"at least, within": {bytes: 4 << 30, take: false},
		"at least, past":   {bytes: 8 << 30, take: true},
		// A RECORD THAT DID NOT READ makes every count at least, whoever's it was.
		"records unread, within": {bytes: 4 << 30, unreadable: 1, take: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			holder := &quotaHolder{
				quotas: map[string]int64{scope: 10 << 30},
				report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
					{Key: a, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-5 * time.Hour)}, {Key: b, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-4 * time.Hour)},
				}},
				count: ceph.KeyByteCount{Bytes: map[string]int64{a: tc.bytes, b: tc.bytes},
					Short: map[string]bool{a: tc.unreadable == 0}, Unreadable: tc.unreadable},
			}

			var logs bytes.Buffer

			holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.NewTextHandler(&logs, nil)))

			if took := len(holder.expired) > 0; took != tc.take {
				t.Fatalf("took %v; want a take %v", holder.expired, tc.take)
			}

			if !tc.take && !strings.Contains(logs.String(), "could not tell") {
				t.Fatalf("a count within its quota at least said:\n%s\nwithout saying it could not tell", logs.String())
			}
		})
	}
}

// A REPOSITORY WITH NO RECORDED QUOTA LOSES NOTHING TO ONE (#1720), and a store that holds
// none is not asked.
func TestNoRecordedQuotaTakesNothing(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := refKeyOf("acme/api", "a")

	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/web/": 1},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{{Key: key, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-48 * time.Hour)}}},
		count:  ceph.KeyByteCount{Bytes: map[string]int64{key: 100 << 30}},
	}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.DiscardHandler))

	if len(holder.expired) != 0 {
		t.Fatalf("took %v from a repository with no quota", holder.expired)
	}

	holdRefQuotas(t.Context(), struct{}{}, quotaNamespace, now, nil, slog.New(slog.DiscardHandler))
}

// A CACHE USED WITHIN THE HOUR IS NEVER TAKEN (#1720), even where what the others hold
// leaves the repository past its quota: a job that read its pointer may be about to clone it.
func TestACacheUsedWithinTheHourIsNeverTaken(t *testing.T) {
	t.Parallel()

	now := time.Now()
	idle, recent := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b")

	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 2 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: idle, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-9 * time.Hour)}, {Key: recent, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-10 * time.Minute)},
		}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{idle: 4 << 30, recent: 8 << 30}},
	}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.DiscardHandler))

	if want := [][]string{{idle}}; !slices.EqualFunc(holder.expired, want, slices.Equal) {
		t.Fatalf("took %v; want %v, the cache used within the hour kept", holder.expired, want)
	}
}

// evictingHolder is a quotaHolder whose store also runs the full pass, saying in what order.
type evictingHolder struct {
	*quotaHolder
	calls []string
}

func (e *evictingHolder) SetQuotaMarks(ctx context.Context, scopes []string, take []ceph.QuotaMark,
) ([]string, error) {
	e.calls = append(e.calls, "expire")

	return e.quotaHolder.SetQuotaMarks(ctx, scopes, take)
}

func (e *evictingHolder) Evict(context.Context, time.Duration) error {
	e.calls = append(e.calls, "evict")

	return nil
}

// THE EVICTION PASS HOLDS REPOSITORIES TO THEIR QUOTAS BEFORE ITS FULL PASS (#1720), so the
// keys it takes are removed by that pass's proofs in the same pass.
func TestTheEvictionPassHoldsQuotasBeforeItsFullPass(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := refKeyOf("acme/api", "a")

	store := &evictingHolder{quotaHolder: &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{{Key: key, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-9 * time.Hour)}}},
		count:  ceph.KeyByteCount{Bytes: map[string]int64{key: 4 << 30}},
	}}

	evictPass(t.Context(), store, func(context.Context) error { return nil }, make(chan struct{}), quotaNamespace,
		nil, slog.New(slog.DiscardHandler))

	if want := []string{"expire", "evict"}; !slices.Equal(store.calls, want) {
		t.Fatalf("the pass ran %v; want %v", store.calls, want)
	}
}

// EVERY PASS SETS THE MARKS OF EVERY SCOPE OF ITS DEPLOYMENT'S WITH A QUOTA (#1720), those
// within theirs too, so a mark an earlier pass made is withdrawn once its repository is back
// within its quota, and never another deployment's sharing the pool; a key with nothing
// counted is never taken, freeing nothing, nor one with no pointer, which is going already.
func TestEveryPassSetsTheMarksOfEveryScope(t *testing.T) {
	t.Parallel()

	now := time.Now()
	counted, uncounted := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b")
	going := refKeyOf("acme/api", "c")
	within := quotaNamespace + ".scoped/untrusted/acme/web/"
	api := quotaNamespace + ".scoped/untrusted/acme/api/"

	holder := &quotaHolder{
		quotas: map[string]int64{api: 1 << 30, within: 100 << 30, "another/site.scoped/untrusted/acme/api/": 1 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: going, LastUsed: now.Add(-20 * time.Hour)},
			{Key: uncounted, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-9 * time.Hour)}, {Key: counted, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-5 * time.Hour)},
		}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{counted: 4 << 30, going: 4 << 30}},
	}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.DiscardHandler))

	if want := [][]string{{api, within}}; !slices.EqualFunc(holder.scopes, want, slices.Equal) {
		t.Fatalf("set the marks of %v; want every scope of this deployment's with a quota, once", holder.scopes)
	}

	if want := [][]string{{counted}}; !slices.EqualFunc(holder.expired, want, slices.Equal) {
		t.Fatalf("took %v; want the counted key alone", holder.expired)
	}
}

// QUOTA RECORDS THAT COULD NOT BE READ ARE SAID (#1720): their repositories are held to none.
func TestUnreadQuotaRecordsAreSaid(t *testing.T) {
	t.Parallel()

	holder := &quotaHolder{quotas: map[string]int64{}, unread: 2}

	var logs bytes.Buffer
	holdRefQuotas(t.Context(), holder, quotaNamespace, time.Now(), nil, slog.New(slog.NewTextHandler(&logs, nil)))

	if !strings.Contains(logs.String(), "could not be read") || !strings.Contains(logs.String(), "unreadable=2") {
		t.Fatalf("the pass said:\n%s\nwithout the quota records it could not read", logs.String())
	}
}

// A PASS THAT STOPPED AT ITS BUDGET SAYS SO, AND WHAT IT MARKED (#1720), rather than that it
// could not take anything.
func TestAPassStoppedAtItsBudgetSaysSo(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := refKeyOf("acme/api", "a")
	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: key, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-5 * time.Hour)},
		}},
		count:   ceph.KeyByteCount{Bytes: map[string]int64{key: 4 << 30}},
		markErr: errors.Join(ceph.ErrQuotaMarkBudget, nil),
	}

	var logs bytes.Buffer
	holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.NewTextHandler(&logs, nil)))

	if !strings.Contains(logs.String(), "the next sweep goes on with them") || !strings.Contains(logs.String(), "level=INFO") ||
		!strings.Contains(logs.String(), key) || strings.Contains(logs.String(), "could not take") {
		t.Fatalf("the pass said:\n%s\nnot that it stopped at its budget", logs.String())
	}
}

// A BUDGET'S STOP JOINED TO ANOTHER FAILURE IS A FAILURE (#1720), the lock's release among
// them, said with what was marked.
func TestABudgetStopJoinedToAFailureIsSaid(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := refKeyOf("acme/api", "a")
	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: key, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-5 * time.Hour)},
		}},
		count:   ceph.KeyByteCount{Bytes: map[string]int64{key: 4 << 30}},
		markErr: errors.Join(ceph.ErrQuotaMarkBudget, errors.New("release the cache lock: refused")),
	}

	var logs bytes.Buffer
	holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.NewTextHandler(&logs, nil)))

	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "release the cache lock") ||
		!strings.Contains(logs.String(), key) {
		t.Fatalf("the pass said:\n%s\nnot the failure joined to its budget's stop", logs.String())
	}
}

// A REPOSITORY PAST ITS QUOTA WITH NOTHING LEFT TO TAKE SAYS WHAT IS GOING (#1720), its keys
// with no pointer, removed already or soon.
func TestNothingLeftToTakeSaysWhatIsGoing(t *testing.T) {
	t.Parallel()

	now := time.Now()
	going, fresh := refKeyOf("acme/api", "a"), refKeyOf("acme/api", "b")
	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: going, LastUsed: now.Add(-5 * time.Hour)},
			{Key: fresh, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-10 * time.Minute)},
		}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{going: 3 << 30, fresh: 1 << 30}},
	}

	var logs bytes.Buffer
	holdRefQuotas(t.Context(), holder, quotaNamespace, now, nil, slog.New(slog.NewTextHandler(&logs, nil)))

	if !strings.Contains(logs.String(), "in use or going") || !strings.Contains(logs.String(), "going=3221225472") {
		t.Fatalf("the pass said:\n%s\nwithout what is going", logs.String())
	}
}

// closedPlane is a plane answering which of each repository's pull requests closed, by
// owner/repository, recording what it was asked.
type closedPlane struct {
	answers map[string]nodeapi.ClosedPullRequestsResponse
	errs    map[string]error
	asked   []string
	// version is the wire the node registered at, VersionClosedPullRequests when zero.
	version int
}

func (p *closedPlane) WireVersion() int {
	if p.version == 0 {
		return nodeapi.VersionClosedPullRequests
	}

	return p.version
}

func (p *closedPlane) ClosedPullRequests(_ context.Context, owner, repository string,
) (nodeapi.ClosedPullRequestsResponse, error) {
	p.asked = append(p.asked, owner+"/"+repository)

	if err := p.errs[owner+"/"+repository]; err != nil {
		return nodeapi.ClosedPullRequestsResponse{}, err
	}

	return p.answers[owner+"/"+repository], nil
}

// prKeyOf is a ref-scoped sticky disk key of acme/api's pull request number.
func prKeyOf(number int64) string {
	return quotaNamespace + ".scoped/untrusted/acme/api/any/sticky-ref/" + node.PullRequestDigest(number) + "/npm"
}

// A CLOSED PULL REQUEST'S CACHES ARE RETIRED, WHATEVER ITS REPOSITORY'S QUOTA (#1733): each key its
// merge ref published that was last used before GitHub was asked and not within the hour, and
// none of an open pull request's, of one reopened and used since, of one with no pointer, or of
// the default branch; a repository with no quota is retired too, its scope set to exactly that.
func TestAClosedPullRequestsCachesAreRetired(t *testing.T) {
	t.Parallel()

	now := time.Now()
	// GITHUB ASKED TWO AND A HALF HOURS AGO, so a key used since is past the idle hour yet after it.
	asOf := now.Add(-150 * time.Minute)
	closedKey, goKey := prKeyOf(7), quotaNamespace+".scoped/untrusted/acme/api/any/go-ref/"+node.PullRequestDigest(7)
	openKey := prKeyOf(8)
	reopened := prKeyOf(9)
	justUsed := prKeyOf(10)
	going := prKeyOf(11)
	defaultBranch := quotaNamespace + ".scoped/untrusted/acme/api/any/sticky/npm"

	holder := &quotaHolder{report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
		{Key: closedKey, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-3 * time.Hour)},
		{Key: goKey, Current: "billet-cache/cache-g-2-x", LastUsed: now.Add(-4 * time.Hour)},
		{Key: openKey, Current: "billet-cache/cache-g-3-x", LastUsed: now.Add(-3 * time.Hour)},
		{Key: reopened, Current: "billet-cache/cache-g-4-x", LastUsed: now.Add(-2 * time.Hour)},
		{Key: justUsed, Current: "billet-cache/cache-g-5-x", LastUsed: now.Add(-10 * time.Minute)},
		{Key: going, LastUsed: now.Add(-3 * time.Hour)},
		{Key: defaultBranch, Current: "billet-cache/cache-g-6-x", LastUsed: now.Add(-48 * time.Hour)},
	}}}
	plane := &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{
		"acme/api": {Numbers: []int64{7, 9, 10, 11}, AsOf: asOf, Whole: true},
	}}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, plane, slog.New(slog.DiscardHandler))

	var took []string
	for _, m := range holder.marks {
		took = append(took, m.Key)
	}

	slices.Sort(took)

	want := []string{closedKey, goKey}
	slices.Sort(want)

	if !slices.Equal(took, want) {
		t.Errorf("retired %q, want pull request 7's sticky disk and Go cache alone", took)
	}

	if len(holder.scopes) != 1 || !slices.Equal(holder.scopes[0], []string{quotaNamespace + ".scoped/untrusted/acme/api/"}) {
		t.Errorf("set the marks of %v, want the repository's scope", holder.scopes)
	}

	if !slices.Equal(plane.asked, []string{"acme/api"}) {
		t.Errorf("asked the plane about %v, want the repository once", plane.asked)
	}

	// GITHUB ASKED JUST NOW: a key used before it but within the hour is left for its grace.
	recent := &quotaHolder{report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
		{Key: closedKey, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-10 * time.Minute)},
	}}}
	asked := &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{
		"acme/api": {Numbers: []int64{7}, AsOf: now, Whole: true},
	}}

	holdRefQuotas(t.Context(), recent, quotaNamespace, now, asked, slog.New(slog.DiscardHandler))

	if len(recent.marks) != 0 {
		t.Errorf("retired %v, a key used within the hour", recent.marks)
	}
}

// A REPOSITORY WHOSE CLOSED PULL REQUESTS COULD NOT BE TOLD KEEPS WHAT EARLIER PASSES MARKED
// (#1733): its scope is left out of the marks a pass sets, unless its quota puts it there, and
// nothing of it is retired; an older plane is never said to have failed.
func TestARepositoryThatCouldNotBeToldKeepsItsMarks(t *testing.T) {
	t.Parallel()

	now := time.Now()

	for name, err := range map[string]error{
		"refused": errors.New("GitHub refused this deployment's App the repository's pull requests"),
		"too old": nodeclient.ErrPlaneTooOld,
	} {
		holder := &quotaHolder{report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: prKeyOf(7), Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-3 * time.Hour)},
		}}}
		plane := &closedPlane{errs: map[string]error{"acme/api": err}}
		if name == "too old" {
			plane.version = nodeapi.VersionClosedPullRequests - 1
		}

		var logs bytes.Buffer

		holdRefQuotas(t.Context(), holder, quotaNamespace, now, plane, slog.New(slog.NewTextHandler(&logs, nil)))

		if len(holder.marks) != 0 || len(holder.scopes) != 0 {
			t.Errorf("%s: took %v and set the marks of %v, want neither", name, holder.marks, holder.scopes)
		}

		if said := strings.Contains(logs.String(), "could not tell"); said == (name == "too old") {
			t.Errorf("%s: the pass said %q", name, logs.String())
		}
	}
}

// A RETIRED KEY IS COUNTED AGAINST NO QUOTA (#1733): a repository past its quota only because of
// a closed pull request's caches loses nothing more.
func TestARetiredKeyIsCountedAgainstNoQuota(t *testing.T) {
	t.Parallel()

	now := time.Now()
	closedKey, openKey := prKeyOf(7), prKeyOf(8)

	holder := &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 10 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
			{Key: closedKey, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-3 * time.Hour)},
			{Key: openKey, Current: "billet-cache/cache-g-2-x", LastUsed: now.Add(-4 * time.Hour)},
		}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{closedKey: 8 << 30, openKey: 8 << 30}},
	}
	plane := &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{
		"acme/api": {Numbers: []int64{7}, AsOf: now, Whole: true},
	}}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, plane, slog.New(slog.DiscardHandler))

	if len(holder.marks) != 1 || holder.marks[0].Key != closedKey {
		t.Errorf("took %v, want the closed pull request's cache alone", holder.marks)
	}
}

// actionsKeyOf is an Actions cache entry acme/api's jobs on the ref digest names saved.
func actionsKeyOf(digest string) string {
	return quotaNamespace + ".scoped/untrusted/acme/api/any/actions/" + digest + "/" + strings.Repeat("a", 64) + "/jest-1"
}

// A CLOSED PULL REQUEST'S ACTIONS CACHES ARE RETIRED WITH THE REST, AND NO BRANCH'S IS (#1733):
// said by count and by the bytes recorded for them; and a pool whose bytes could not be counted
// holds nothing to a quota, says so, and retires them all the same, leaving what a quota marked.
func TestAClosedPullRequestsActionsCachesAreRetiredWhateverTheCount(t *testing.T) {
	t.Parallel()

	now := time.Now()
	mainDigest := fmt.Sprintf("%x", sha256.Sum256([]byte("refs/heads/main")))
	closedKey, openKey, mainKey := actionsKeyOf(node.PullRequestDigest(7)), actionsKeyOf(node.PullRequestDigest(8)),
		actionsKeyOf(mainDigest)
	sticky := prKeyOf(8)
	acme, other := quotaNamespace+".scoped/untrusted/acme/api/", quotaNamespace+".scoped/untrusted/acme/web/"

	for name, countErr := range map[string]error{"counted": nil, "not counted": errors.New("rbd did not answer")} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			row := func(key string) ceph.KeyGenerations {
				return ceph.KeyGenerations{Key: key, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-3 * time.Hour),
					RecordedBytes: 5 << 20}
			}
			holder := &quotaHolder{
				quotas:   map[string]int64{acme: 1 << 30, other: 1 << 30},
				report:   ceph.GenerationReport{Keys: []ceph.KeyGenerations{row(closedKey), row(openKey), row(mainKey), row(sticky)}},
				count:    ceph.KeyByteCount{Bytes: map[string]int64{sticky: 2 << 30}},
				countErr: countErr,
			}
			plane := &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{
				"acme/api": {Numbers: []int64{7}, AsOf: now, Whole: true},
			}}

			var logs bytes.Buffer
			holdRefQuotas(t.Context(), holder, quotaNamespace, now, plane, slog.New(slog.NewTextHandler(&logs, nil)))

			took, left := []string{closedKey, sticky}, []string(nil)
			if countErr != nil {
				took, left = []string{closedKey}, []string{sticky}
			}

			if !slices.Equal(holder.left, left) {
				t.Errorf("left %v unjudged, want %v", holder.left, left)
			}

			if len(holder.expired) != 1 || !slices.Equal(holder.expired[0], took) {
				t.Errorf("took %v, want %v", holder.expired, took)
			}

			if len(holder.scopes) != 1 || !slices.Equal(holder.scopes[0], []string{acme, other}) {
				t.Errorf("set the marks of %v, want both quotas' scopes", holder.scopes)
			}

			if !strings.Contains(logs.String(), "keys=1 recorded_bytes=5242880") {
				t.Errorf("the pass did not say what is to go:\n%s", logs.String())
			}

			if said := strings.Contains(logs.String(), "rbd did not answer"); said != (countErr != nil) {
				t.Errorf("said the count failed %t:\n%s", said, logs.String())
			}
		})
	}
}

// A LIST THAT DOES NOT ANSWER FOR A PULL REQUEST WITHDRAWS NO MARK OF ITS ACTIONS CACHES (#1733),
// whether it was cut short or not read at all: what it lists goes, and the rest is left as
// earlier passes marked it. A key a quota governs is the quota's to judge, and is not left.
func TestAListCutShortLeavesWhatItDoesNotName(t *testing.T) {
	t.Parallel()

	now := time.Now()
	listed, unlisted, sticky := actionsKeyOf(node.PullRequestDigest(7)), actionsKeyOf(node.PullRequestDigest(8)), prKeyOf(8)

	for name, tc := range map[string]struct {
		plane      *closedPlane
		took, left []string
	}{
		"whole": {plane: &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{
			"acme/api": {Numbers: []int64{7}, AsOf: now, Whole: true}}}, took: []string{listed}},
		"cut short": {plane: &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{
			"acme/api": {Numbers: []int64{7}, AsOf: now}}}, took: []string{listed}, left: []string{unlisted}},
		"not read": {plane: &closedPlane{errs: map[string]error{"acme/api": errors.New("GitHub throttled this App")}},
			left: []string{listed, unlisted}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			holder := &quotaHolder{quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30}}
			for _, key := range []string{listed, unlisted, sticky} {
				holder.report.Keys = append(holder.report.Keys,
					ceph.KeyGenerations{Key: key, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-3 * time.Hour)})
			}

			holdRefQuotas(t.Context(), holder, quotaNamespace, now, tc.plane, slog.New(slog.DiscardHandler))

			var took []string
			for _, m := range holder.marks {
				took = append(took, m.Key)
			}

			if !slices.Equal(took, tc.took) || !slices.Equal(holder.left, tc.left) || len(holder.scopes) != 1 {
				t.Errorf("took %v and left %v of %v, want %v and %v", took, holder.left, holder.scopes, tc.took, tc.left)
			}
		})
	}
}

// ONE REPOSITORY'S ANSWER SERVES ITS SCOPES AND NO OTHER REPOSITORY'S (#1733): two tiers of different
// trust share it, and another repository's pull request of the same number, open there, is kept.
func TestAnAnswerServesItsOwnRepositoryAlone(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := func(trust, repository string) string {
		return quotaNamespace + ".scoped/" + trust + "/" + repository + "/amd64/actions/" + node.PullRequestDigest(7) + "/" +
			strings.Repeat("ab", 32) + "/npm"
	}
	kept, trusted, untrusted := key("untrusted", "acme/web"), key("trusted", "acme/api"), key("untrusted", "acme/api")

	holder := &quotaHolder{}
	for _, k := range []string{kept, trusted, untrusted} {
		holder.report.Keys = append(holder.report.Keys,
			ceph.KeyGenerations{Key: k, Current: "billet-cache/cache-g-1-x", LastUsed: now.Add(-3 * time.Hour)})
	}

	plane := &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{
		"acme/api": {Numbers: []int64{7}, AsOf: now, Whole: true}, "acme/web": {Numbers: []int64{8}, AsOf: now, Whole: true},
	}}

	holdRefQuotas(t.Context(), holder, quotaNamespace, now, plane, slog.New(slog.DiscardHandler))

	if want := [][]string{{trusted, untrusted}}; !slices.EqualFunc(holder.expired, want, slices.Equal) {
		t.Errorf("took %v, want %v", holder.expired, want)
	}

	if want := []string{"acme/api", "acme/web"}; !slices.Equal(slices.Sorted(slices.Values(plane.asked)), want) {
		t.Errorf("asked %v, want each repository once", plane.asked)
	}
}

// silentPlane takes a question and never answers it.
type silentPlane struct{ asked []string }

func (*silentPlane) WireVersion() int { return nodeapi.VersionClosedPullRequests }

func (p *silentPlane) ClosedPullRequests(ctx context.Context, owner, repository string,
) (nodeapi.ClosedPullRequestsResponse, error) {
	p.asked = append(p.asked, owner+"/"+repository)
	<-ctx.Done()

	return nodeapi.ClosedPullRequestsResponse{}, ctx.Err()
}

// A PLANE THAT NEVER ANSWERS HOLDS A PASS FIVE MINUTES, NOT AS LONG AS THERE ARE REPOSITORIES (#1733):
// the pool's sweeps wait for the pass. Every key is left as it was marked, and a repository two
// tiers of different trust serve is asked about once.
func TestAPlaneThatNeverAnswersHoldsAPassBriefly(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		now, plane, holder := time.Now(), &silentPlane{}, &quotaHolder{}
		digest := node.PullRequestDigest(7) + "/" + strings.Repeat("ab", 32) + "/npm"

		for _, repository := range []string{"trusted/acme/a", "untrusted/acme/a", "untrusted/acme/b",
			"untrusted/acme/c", "untrusted/acme/d", "untrusted/acme/e"} {
			holder.report.Keys = append(holder.report.Keys, ceph.KeyGenerations{Current: "billet-cache/cache-g-1-x",
				Key: quotaNamespace + ".scoped/" + repository + "/amd64/actions/" + digest, LastUsed: now.Add(-3 * time.Hour)})
		}

		plan, err := planRefQuotas(t.Context(), holder, quotaNamespace, now, plane)
		if err != nil {
			t.Fatal(err)
		}

		if took := time.Since(now); took != closedPullsPassTimeout {
			t.Errorf("the questions took %s, want %s", took, closedPullsPassTimeout)
		}

		if !slices.Equal(plane.asked, []string{"acme/a", "acme/b"}) {
			t.Errorf("asked %v, want each repository once until the time was up", plane.asked)
		}

		if len(plan.leave) != 6 || len(plan.scopes) != 0 || len(plan.retirings) != 6 {
			t.Errorf("left %d keys, set %v and answered %d scopes; want all six left and answered, none set",
				len(plan.leave), plan.scopes, len(plan.retirings))
		}
	})
}

// THE NODE'S CLIENT IS WHAT ASKS: startNodeCache finds the asker on the client it is handed.
var _ closedPullsAsker = (*nodeclient.Client)(nil)

// A PLANE TOO OLD TO SAY IS ASKED NOTHING (#1733): its node's pass reads no key for it, and a
// node registered at the version is asked.
func TestAPlaneTooOldToSayIsAskedNothing(t *testing.T) {
	t.Parallel()

	old := &closedPlane{version: nodeapi.VersionClosedPullRequests - 1}
	if planeAnswersClosed(t.Context(), old) {
		t.Error("a plane below the version was taken to answer")
	}

	if !planeAnswersClosed(t.Context(), &closedPlane{}) {
		t.Error("a plane at the version was not asked")
	}

	holder := &quotaHolder{report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{
		{Key: prKeyOf(7), Current: "billet-cache/cache-g-1-x", LastUsed: time.Now().Add(-3 * time.Hour)},
	}}}
	holdRefQuotas(t.Context(), holder, quotaNamespace, time.Now(), old, slog.New(slog.DiscardHandler))

	if len(old.asked) != 0 || len(holder.marks) != 0 {
		t.Errorf("asked %v and took %v of a plane too old to say", old.asked, holder.marks)
	}
}

// evictPin marks a context a bindingHolder bound, by the number of the binding.
type evictPin struct{}

// bindingHolder is an evictingHolder whose store binds an operation to one cluster, each binding a number of its
// own, and records which binding each quota read, mark and eviction ran under, 0 for none (#2369).
type bindingHolder struct {
	*evictingHolder
	pins  int
	bound []int
}

func (b *bindingHolder) PinStore(ctx context.Context, _ string) (context.Context, string, error) {
	if _, ok := ctx.Value(evictPin{}).(int); ok {
		return ctx, "ceph:fsid/billet-cache", nil
	}

	b.pins++

	return context.WithValue(ctx, evictPin{}, b.pins), "ceph:fsid/billet-cache", nil
}

func (b *bindingHolder) note(ctx context.Context) {
	n := 0
	if bound, ok := ctx.Value(evictPin{}).(int); ok {
		n = bound
	}

	b.bound = append(b.bound, n)
}

func (b *bindingHolder) RefQuotas(ctx context.Context) (map[string]int64, int, error) {
	b.note(ctx)

	return b.evictingHolder.RefQuotas(ctx)
}

func (b *bindingHolder) KeyGenerations(ctx context.Context) (ceph.GenerationReport, error) {
	b.note(ctx)

	return b.evictingHolder.KeyGenerations(ctx)
}

func (b *bindingHolder) KeyBytes(ctx context.Context, keys []string) (ceph.KeyByteCount, error) {
	b.note(ctx)

	return b.evictingHolder.KeyBytes(ctx, keys)
}

func (b *bindingHolder) SetQuotaMarks(ctx context.Context, scopes []string, take []ceph.QuotaMark,
) ([]string, error) {
	b.note(ctx)

	return b.evictingHolder.SetQuotaMarks(ctx, scopes, take)
}

func (b *bindingHolder) Evict(ctx context.Context, age time.Duration) error {
	b.note(ctx)

	return b.evictingHolder.Evict(ctx, age)
}

// THE EVICTION PASS MARKS AND EVICTS UNDER ONE BINDING (#2369): what its quotas read, what it marks and what the
// eviction that follows removes are one cluster's, whatever the configuration does meanwhile.
func TestTheEvictionPassMarksAndEvictsBoundToOneCluster(t *testing.T) {
	t.Parallel()

	now := time.Now()
	key := refKeyOf("acme/api", "a")

	store := &bindingHolder{evictingHolder: &evictingHolder{quotaHolder: &quotaHolder{
		quotas: map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30},
		report: ceph.GenerationReport{Keys: []ceph.KeyGenerations{{Key: key, Current: "billet-cache/cache-g-1-x",
			LastUsed: now.Add(-9 * time.Hour)}}},
		count: ceph.KeyByteCount{Bytes: map[string]int64{key: 4 << 30}},
	}}}

	evictPass(t.Context(), store, func(context.Context) error { return nil }, make(chan struct{}), quotaNamespace,
		nil, slog.New(slog.DiscardHandler))

	// EVERY READ, MARK AND EVICTION UNDER THE ONE BINDING.
	if len(store.bound) < 5 || slices.ContainsFunc(store.bound, func(n int) bool { return n != 1 }) ||
		store.pins != 1 {
		t.Errorf("the quotas' reads, the marks and the eviction ran under bindings %v of %d, want all under the "+
			"one", store.bound, store.pins)
	}
}
