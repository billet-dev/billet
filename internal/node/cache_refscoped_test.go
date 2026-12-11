package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	storecontract "github.com/billet-dev/billet/internal/store"
)

// refStore is fakeCacheStore with a generation for each key and a cross-key clone: what a
// ref-scoped session reads, clones and publishes, by key.
type refStore struct {
	*fakeCacheStore
	generations map[string]string
	// read is every key a Clone was asked of; clonedAs every CloneAs, source>target;
	// publishedKeys every key a publication was asked of, and won every key one moved.
	read, clonedAs, publishedKeys, won []string
	// devices are the devices successive Clones are mapped on, /dev/rbd8 once they run out.
	devices []string
	// quotas are the quotas recorded, by scope.
	quotas map[string]int64
}

func (r *refStore) RecordRefQuota(_ context.Context, scope string, bytes int64) error {
	if r.quotas == nil {
		r.quotas = map[string]int64{}
	}

	r.quotas[scope] = bytes

	return nil
}

func newRefStore(generations map[string]string) *refStore {
	return &refStore{fakeCacheStore: &fakeCacheStore{}, generations: generations}
}

func (r *refStore) Current(_ context.Context, key string) (string, error) {
	if g, ok := r.generations[key]; ok {
		return g, nil
	}

	return "", storecontract.ErrMiss
}

func (r *refStore) Clone(_ context.Context, key, _ string) (storecontract.Volume, error) {
	r.read = append(r.read, key)
	r.keys = append(r.keys, key)

	g, ok := r.generations[key]
	if !ok {
		return storecontract.Volume{}, storecontract.ErrMiss
	}

	r.cloned++

	device := "/dev/rbd8"
	if len(r.devices) > 0 {
		device, r.devices = r.devices[0], r.devices[1:]
	}

	return storecontract.Volume{Key: key, Generation: g, Handle: "clone", Device: device,
		Lease: storecontract.ActiveLease{ID: "active", Expires: time.Now().Add(time.Hour)}}, nil
}

func (r *refStore) CloneAs(_ context.Context, source, _, target string) (storecontract.Volume, error) {
	r.read = append(r.read, source)
	r.keys = append(r.keys, source)

	g, ok := r.generations[source]
	if !ok {
		return storecontract.Volume{}, storecontract.ErrMiss
	}

	r.clonedAs = append(r.clonedAs, source+">"+target)

	return storecontract.Volume{Key: target, Source: source, Generation: g, Handle: "clone", Device: "/dev/rbd8",
		Lease: storecontract.ActiveLease{ID: "active", Expires: time.Now().Add(time.Hour)}}, nil
}

func (r *refStore) PublishCAS(
	ctx context.Context, key, expected string, candidate storecontract.Candidate,
	lease storecontract.WriterLease, fence storecontract.FencingToken,
) error {
	r.publishedKeys = append(r.publishedKeys, key)
	r.current = r.generations[key]

	if err := r.fakeCacheStore.PublishCAS(ctx, key, expected, candidate, lease, fence); err != nil {
		return err
	}

	r.generations[key] = candidate.Generation
	r.won = append(r.won, key)

	return nil
}

// noCrossStore is a refStore whose store cannot clone across keys.
type noCrossStore struct{ storecontract.Store }

const (
	defaultKey = "test-deployment.scoped/untrusted/acme/api/amd64/sticky/npm"
	pr7Ref     = "refs/pull/7/merge"
	pr8Ref     = "refs/pull/8/merge"
)

// refKey is the ref-scoped sticky key of the attach's npm disk for ref.
func refKey(ref string) string {
	digest := sha256.Sum256([]byte(ref))

	return "test-deployment.scoped/untrusted/acme/api/amd64/sticky-ref/" + hex.EncodeToString(digest[:]) + "/npm"
}

func refScopedCache() *config.CacheSpec {
	spec := config.Tier{Cache: &config.TierCache{Publish: config.CachePublishRefScoped},
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"}}.EffectiveCache()

	return &spec
}

// pullAuthority is GitHub's proof that the session's job ran on ref, a pull request's merge
// ref into main, and may write it and not the default branch.
func pullAuthority(ref string) dispatch.CacheAuthority {
	return dispatch.CacheAuthority{LeaseID: scopedLease, JobID: "job-1", RunID: 31, Owner: "acme",
		Repository: "api", Event: "pull_request", Ref: ref, BaseRef: "refs/heads/main",
		DefaultRef: "refs/heads/main", Proven: true, WriteOwnRef: true}
}

// attachRefScoped attaches the npm disk in a ref-scoped session over storage, its job's
// authority answered with authority, and answers the attach's status.
func attachRefScoped(
	t *testing.T, storage storecontract.Store, authority dispatch.CacheAuthority,
) (*CacheService, string, string) {
	t.Helper()

	service, token, instance := scopedService(t, provider.TrustUntrusted, refScopedCache(),
		&fakeAuthority{authority: authority}, storage)

	attachAndCommit(t, service, token)

	return service, token, instance
}

// A PULL REQUEST'S FIRST JOB READS THE DEFAULT BRANCH'S AND PUBLISHES UNDER ITS OWN REF
// (#1720): its own ref has nothing, so the default branch's generation is cloned into its
// own ref's key, and its completion publishes there, expecting nothing, and nowhere else.
func TestAPullRequestsFirstJobPublishesUnderItsOwnRef(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{defaultKey: "g-main"})
	service, _, instance := attachRefScoped(t, storage, pullAuthority(pr7Ref))

	if want := []string{defaultKey + ">" + refKey(pr7Ref)}; !slices.Equal(storage.clonedAs, want) {
		t.Fatalf("cloned across keys %v; want %v", storage.clonedAs, want)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(storage.publishedKeys, []string{refKey(pr7Ref)}) {
		t.Fatalf("published %v; want only its own ref's key", storage.publishedKeys)
	}

	if !slices.Equal(storage.publishExpected, []string{""}) {
		t.Fatalf("the publication expected %v; want nothing of its own ref's", storage.publishExpected)
	}

	if storage.generations[defaultKey] != "g-main" {
		t.Fatalf("the default branch's generation is %q; want it untouched", storage.generations[defaultKey])
	}
}

// A PULL REQUEST'S NEXT JOB READS ITS OWN REF FIRST, and publishes over what it read.
func TestAPullRequestsNextJobReadsItsOwnRef(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7"})
	service, _, instance := attachRefScoped(t, storage, pullAuthority(pr7Ref))

	if !slices.Equal(storage.read, []string{refKey(pr7Ref)}) || len(storage.clonedAs) != 0 {
		t.Fatalf("read %v, cloned across %v; want its own ref's alone", storage.read, storage.clonedAs)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(storage.publishedKeys, []string{refKey(pr7Ref)}) ||
		!slices.Equal(storage.publishExpected, []string{"g-pr7"}) {
		t.Fatalf("published %v expecting %v; want its own ref's over g-pr7", storage.publishedKeys,
			storage.publishExpected)
	}
}

// NO OTHER REF READS A PULL REQUEST'S GENERATION (#1720): the default branch reads and
// publishes its own key alone, and another pull request reads its own ref's and the
// default branch's, never the first one's.
func TestAPullRequestsGenerationIsReadByItsRefAlone(t *testing.T) {
	t.Parallel()

	pr7 := refKey(pr7Ref)

	t.Run("the default branch", func(t *testing.T) {
		t.Parallel()

		storage := newRefStore(map[string]string{defaultKey: "g-main", pr7: "g-pr7"})
		service, _, instance := attachRefScoped(t, storage, publishingAuthority())

		endSession(t, service, instance, publishingAuthority())

		if slices.Contains(storage.read, pr7) || !slices.Equal(storage.publishedKeys, []string{defaultKey}) {
			t.Fatalf("the default branch read %v and published %v", storage.read, storage.publishedKeys)
		}
	})

	t.Run("another pull request", func(t *testing.T) {
		t.Parallel()

		storage := newRefStore(map[string]string{defaultKey: "g-main", pr7: "g-pr7"})
		service, _, instance := attachRefScoped(t, storage, pullAuthority(pr8Ref))

		if slices.Contains(storage.read, pr7) {
			t.Fatalf("pull request 8 read pull request 7's generation: %v", storage.read)
		}

		if want := []string{defaultKey + ">" + refKey(pr8Ref)}; !slices.Equal(storage.clonedAs, want) {
			t.Fatalf("cloned across keys %v; want %v", storage.clonedAs, want)
		}

		endSession(t, service, instance, pullAuthority(pr8Ref))

		if !slices.Equal(storage.publishedKeys, []string{refKey(pr8Ref)}) ||
			!slices.Equal(storage.won, []string{refKey(pr8Ref)}) || storage.generations[pr7] != "g-pr7" {
			t.Fatalf("published %v, moved %v, pull request 7's now %q", storage.publishedKeys, storage.won,
				storage.generations[pr7])
		}
	})
}

// WHAT GITHUB DOES NOT PROVE READS THE DEFAULT BRANCH'S AND PUBLISHES NOTHING (#1720): a
// fork's pull request (never proven), an answer about another lease or repository, and a
// branch push that is not the default branch.
func TestAnUnprovenJobReadsTheDefaultBranchAndPublishesNothing(t *testing.T) {
	t.Parallel()

	fork := pullAuthority(pr7Ref)
	fork.Proven, fork.WriteOwnRef = false, false

	another := pullAuthority(pr7Ref)
	another.Repository = "web"

	branch := pullAuthority("refs/heads/feature")
	branch.Event = "push"

	for name, authority := range map[string]dispatch.CacheAuthority{
		"a fork's pull request": fork, "another repository's job": another, "a branch push": branch,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := newRefStore(map[string]string{defaultKey: "g-main"})
			service, _, instance := attachRefScoped(t, storage, authority)

			if !slices.Equal(storage.read, []string{defaultKey}) || len(storage.clonedAs) != 0 {
				t.Fatalf("read %v, cloned across %v; want the default branch's alone", storage.read,
					storage.clonedAs)
			}

			endSession(t, service, instance, authority)

			if len(storage.publishedKeys) != 0 {
				t.Fatalf("published %v; want nothing", storage.publishedKeys)
			}
		})
	}
}

// A COMPLETION PUBLISHES A REF'S DISK ONLY FOR THAT REF, PROVED AND BOUND (#1720): one whose
// authority is provisional, names another pull request, or may not write its ref, publishes
// nothing.
func TestARefsDiskPublishesOnlyForThatRefProvedAndBound(t *testing.T) {
	t.Parallel()

	provisional := pullAuthority(pr7Ref)
	provisional.Provisional, provisional.WriteOwnRef = true, false

	// A PROVISIONAL ANSWER THAT CLAIMS A WRITE, which the plane never gives, still writes
	// nothing.
	claiming := pullAuthority(pr7Ref)
	claiming.Provisional = true

	other := pullAuthority(pr8Ref)

	readOnly := pullAuthority(pr7Ref)
	readOnly.WriteOwnRef = false

	// UNPROVEN, AND ANOTHER LEASE'S, OWNER'S OR REPOSITORY'S, each claiming its write.
	unproven := pullAuthority(pr7Ref)
	unproven.Proven = false

	anotherLease := pullAuthority(pr7Ref)
	anotherLease.LeaseID = "other"

	anotherOwner := pullAuthority(pr7Ref)
	anotherOwner.Owner = "other"

	anotherRepository := pullAuthority(pr7Ref)
	anotherRepository.Repository = "web"

	for name, completion := range map[string]dispatch.CacheAuthority{
		"a provisional answer": provisional, "a provisional answer claiming a write": claiming,
		"another pull request": other, "a ref it may not write": readOnly, "an unproven answer": unproven,
		"another lease's": anotherLease, "another owner's": anotherOwner, "another repository's": anotherRepository,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := newRefStore(map[string]string{defaultKey: "g-main"})
			service, _, instance := attachRefScoped(t, storage, pullAuthority(pr7Ref))

			endSession(t, service, instance, completion)

			if len(storage.publishedKeys) != 0 {
				t.Fatalf("published %v; want nothing", storage.publishedKeys)
			}
		})
	}
}

// A FAILED JOB PUBLISHES NOTHING (#1720), whatever its authority proves.
func TestAFailedPullRequestJobPublishesNothing(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{defaultKey: "g-main"})
	service, _, instance := attachRefScoped(t, storage, pullAuthority(pr7Ref))

	if err := service.SettleCompleted(t.Context(), instance, false, pullAuthority(pr7Ref)); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}

	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed: %v", err)
	}

	if len(storage.publishedKeys) != 0 {
		t.Fatalf("a failed job published %v", storage.publishedKeys)
	}
}

// A PULL REQUEST INTO ANOTHER BRANCH READS ITS OWN REF, THEN THE DEFAULT BRANCH'S (#1720):
// only a pull request's merge ref publishes a ref-scoped disk, so its base branch's ref has
// none to read and is not asked.
func TestAPullRequestIntoAnotherBranchReadsItsOwnRefThenTheDefault(t *testing.T) {
	t.Parallel()

	release := pullAuthority(pr7Ref)
	release.BaseRef = "refs/heads/release"

	storage := newRefStore(map[string]string{})
	attachRefScoped(t, storage, release)

	if want := []string{refKey(pr7Ref), defaultKey}; !slices.Equal(storage.read, want) {
		t.Fatalf("read %v; want %v", storage.read, want)
	}
}

// A PROVISIONAL ANSWER IS ENOUGH TO READ BY (#1720): a job whose binding has not reached the
// plane reads its own ref's generation, before its completion's bound answer may publish.
func TestAProvisionalAnswerReadsItsOwnRef(t *testing.T) {
	t.Parallel()

	provisional := pullAuthority(pr7Ref)
	provisional.Provisional, provisional.WriteOwnRef = true, false

	storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7"})
	service, _, instance := attachRefScoped(t, storage, provisional)

	if !slices.Equal(storage.read, []string{refKey(pr7Ref)}) {
		t.Fatalf("read %v; want its own ref's", storage.read)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(storage.won, []string{refKey(pr7Ref)}) {
		t.Fatalf("moved %v; want its own ref's, on the bound answer", storage.won)
	}
}

// A REF'S DISK OUTLIVES ITS NODE'S RESTART (#1720): the ref it is keyed by is recorded with
// it, so the next process publishes it under that ref as this one would have.
func TestARefsDiskIsPublishedByTheNextProcess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	storage := newRefStore(map[string]string{defaultKey: "g-main"})

	first, token, instance := scopedServiceIn(t, dir, provider.TrustUntrusted, refScopedCache(), storage)
	first.SetAuthorityReader(&fakeAuthority{authority: pullAuthority(pr7Ref)})
	attachAndCommit(t, first, token)

	second, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", dir,
		storage, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("the next process: %v", err)
	}

	endSession(t, second, instance, pullAuthority(pr7Ref))

	// MOVED, AND EXPECTING NOTHING: a volume the next process read without its source would
	// expect the default branch's generation, and lose its compare-and-swap.
	if !slices.Equal(storage.won, []string{refKey(pr7Ref)}) || !slices.Equal(storage.publishExpected, []string{""}) {
		t.Fatalf("the next process moved %v expecting %q; want its own ref's, expecting nothing", storage.won,
			storage.publishExpected)
	}
}

// A STORE THAT CANNOT CLONE ACROSS KEYS STARTS A PULL REQUEST'S REF COLD, and never hands it
// the default branch's volume to publish over.
func TestAStoreWithoutCrossKeyClonesStartsARefCold(t *testing.T) {
	t.Parallel()

	inner := newRefStore(map[string]string{defaultKey: "g-main"})

	service, token, instance := scopedService(t, provider.TrustUntrusted, refScopedCache(),
		&fakeAuthority{authority: pullAuthority(pr7Ref)}, noCrossStore{inner})

	attached := cacheRequest(t, service, token, "/v1/volumes", map[string]any{
		"key": "npm", "size_bytes": int64(10 << 30), "architecture": "amd64",
	})
	if attached.Code != http.StatusCreated || !strings.Contains(attached.Body.String(), `"cold":true`) {
		t.Fatalf("attach = %d %s; want a cold volume", attached.Code, attached.Body.String())
	}

	if inner.created != 1 || slices.Contains(inner.read, defaultKey) || len(inner.clonedAs) != 0 {
		t.Fatalf("created %d, read %v, cloned across %v; want its own ref made fresh", inner.created,
			inner.read, inner.clonedAs)
	}

	committed := cacheRequest(t, service, token, "/v1/volumes/0/commit", map[string]any{
		"filesystem": map[string]any{"type": "ext4", "uuid": "fs-1", "clean": true},
	})
	if committed.Code != http.StatusOK {
		t.Fatalf("commit status = %d: %s", committed.Code, committed.Body.String())
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(inner.publishedKeys, []string{refKey(pr7Ref)}) || !slices.Equal(inner.publishExpected, []string{""}) {
		t.Fatalf("published %v expecting %v; want its own ref's, expecting nothing", inner.publishedKeys,
			inner.publishExpected)
	}
}

// A PULL REQUEST'S OWN AUTHORITY PUBLISHES NOTHING ELSE (#1720): under ref-scoped, its
// completion gives no intent to the Docker store or to a content-addressed cache's volume,
// which the default branch reads, as a default-branch job's completion does.
func TestAPullRequestsAuthorityPublishesNoDockerStoreOrContentCache(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		authority dispatch.CacheAuthority
		docker    bool
		intended  bool
	}{
		"a pull request's, the Go cache":     {authority: pullAuthority(pr7Ref)},
		"a pull request's, the Docker store": {authority: pullAuthority(pr7Ref), docker: true},
		"the default branch's, the Go cache": {authority: publishingAuthority(), intended: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			service, _, instance := scopedService(t, provider.TrustUntrusted, refScopedCache(),
				&fakeAuthority{authority: tc.authority}, newRefStore(map[string]string{}))

			session := service.sessionOf(instance)
			host := &hostVolume{Kind: config.CacheGo, Dirty: true}
			session.hosts[config.CacheGo] = host

			var docker *cacheAttachment
			if tc.docker {
				docker = &cacheAttachment{Docker: true, Ready: true}
				session.slots[0] = docker
			}

			if err := service.SettleCompleted(t.Context(), instance, true, tc.authority); err != nil {
				t.Fatalf("SettleCompleted: %v", err)
			}

			if (host.Intent != nil) != tc.intended {
				t.Fatalf("the Go cache's intent = %+v; want one %t", host.Intent, tc.intended)
			}

			if docker != nil && docker.Intent != nil {
				t.Fatalf("the Docker store was given an intent: %+v", docker.Intent)
			}
		})
	}
}

// A DEFAULT-BRANCH TIER READS NO REF (#1720): its sticky disks are the default branch's,
// whatever ref GitHub proves the job ran on.
func TestADefaultBranchTierReadsNoRef(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7"})
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(),
		&fakeAuthority{authority: pullAuthority(pr7Ref)}, storage)

	attachAndCommit(t, service, token)
	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(storage.read, []string{defaultKey}) || len(storage.publishedKeys) != 0 {
		t.Fatalf("read %v, published %v; want the default branch's read and nothing published", storage.read,
			storage.publishedKeys)
	}
}

// A PULL REQUEST'S REF KEYS ARE KNOWN BY ITS NUMBER (#1733): the key a real publication of its
// sticky disk wrote, and its Go build cache's, each carry its merge ref's digest in its
// repository's scope, which is what retires them once it closes; any other key carries none.
func TestAPullRequestsRefKeysAreKnownByItsNumber(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{defaultKey: "g-main"})
	service, _, instance := attachRefScoped(t, storage, pullAuthority(pr7Ref))
	endSession(t, service, instance, pullAuthority(pr7Ref))

	if len(storage.publishedKeys) != 1 {
		t.Fatalf("published %v, want its sticky disk's key", storage.publishedKeys)
	}

	scope := RefQuotaScope("test-deployment", "untrusted", "acme", "api")

	for _, key := range []string{storage.publishedKeys[0], goRefKeyOf(t, service, "", pr7Ref)} {
		gotScope, digest, ok := CacheKeyPullRequest("test-deployment", key)
		if !ok || gotScope != scope || digest != PullRequestDigest(7) {
			t.Errorf("%s: scope %q, digest %q, %v; want %q and pull request 7's", key, gotScope, digest, ok, scope)
		}
	}

	if PullRequestDigest(7) == PullRequestDigest(8) {
		t.Error("two pull requests' digests are one")
	}

	for _, key := range []string{defaultKey, "test-deployment.scoped/untrusted/acme/api/amd64/sticky-ref/nothex/npm",
		"other.scoped/untrusted/acme/api/amd64/sticky-ref/" + PullRequestDigest(7) + "/npm"} {
		if _, _, ok := CacheKeyPullRequest("test-deployment", key); ok {
			t.Errorf("%s was read as a pull request's key", key)
		}
	}
}
