package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

// refStore is fakeCacheStore with a generation for each key and a cross-key clone: what a
// ref-scoped session reads, clones and publishes, by key.
type refStore struct {
	*fakeCacheStore
	generations map[string]string
	// read is every key a Clone was asked of; clonedAs every CloneAs, source>target;
	// publishedKeys every key a publication was asked of.
	read, clonedAs, publishedKeys []string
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

	return storecontract.Volume{Key: key, Generation: g, Handle: "clone", Device: "/dev/rbd8",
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
// publishes its own key alone, and another pull request reads its own ref's, its base's and
// the default branch's, never the first one's.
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

		if !slices.Equal(storage.publishedKeys, []string{refKey(pr8Ref)}) || storage.generations[pr7] != "g-pr7" {
			t.Fatalf("published %v, pull request 7's now %q", storage.publishedKeys, storage.generations[pr7])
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

	for name, completion := range map[string]dispatch.CacheAuthority{
		"a provisional answer": provisional, "a provisional answer claiming a write": claiming,
		"another pull request": other, "a ref it may not write": readOnly,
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

	if err := service.SettleCompleted(t.Context(), instance, true, pullAuthority(pr7Ref)); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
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
