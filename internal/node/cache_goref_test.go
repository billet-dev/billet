package node

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/provider"
	storecontract "github.com/junioryono/billet/internal/store"
)

// goDefaultKey is a ref-scoped session's default branch's Go build cache key.
const goDefaultKey = "test-deployment.scoped/untrusted/acme/api/any/go"

// goRefScopedCache is a ref-scoped tier's cache with the Go and Bazel caches on.
func goRefScopedCache() *config.CacheSpec {
	enabled := true
	spec := config.Tier{Cache: &config.TierCache{Publish: config.CachePublishRefScoped,
		Go: &config.GoCache{Enabled: &enabled}, Bazel: &config.CacheToggle{Enabled: &enabled}},
		CacheScope: &config.CacheScope{Owner: "acme", Repository: "api"}}.EffectiveCache()

	return &spec
}

// goRefService is a ref-scoped session over storage with the Go build cache, its job's
// authority answered with authority.
func goRefService(
	t *testing.T, storage storecontract.Store, authority dispatch.CacheAuthority,
) (*CacheService, *deviceVolumes, string, string, *fakeAuthority) {
	t.Helper()

	spec := goRefScopedCache()
	if !spec.Go.Enabled {
		t.Fatal("the session's effective cache has no Go cache, so this case tests nothing")
	}

	service, volumes, token, instance := casService(t, provider.TrustUntrusted, spec, storage)
	reader := &fakeAuthority{authority: authority}
	service.SetAuthorityReader(reader)

	return service, volumes, token, instance, reader
}

// goRefKeyOf is the Go build cache key of ref, as the session spells it.
func goRefKeyOf(t *testing.T, service *CacheService, instance, ref string) string {
	t.Helper()

	return service.goRefKey(service.sessionOf(instance), ref)
}

// A PULL REQUEST'S GO CACHE IS READ FROM ITS OWN REF, THEN THE DEFAULT BRANCH'S, AND PUBLISHED
// UNDER ITS OWN REF ALONE (#1720): its own ref has nothing, so the default branch's generation
// is cloned into its own key, and its completion publishes that volume as its key's first
// generation, expecting nothing, with no merge into the default branch's.
func TestAPullRequestsGoCacheIsPublishedUnderItsOwnRef(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	own := goRefKeyOf(t, service, instance, pr7Ref)

	if code := putObject(t, service, token, "a pull request's object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if !slices.Equal(storage.read, []string{own, goDefaultKey}) {
		t.Fatalf("read %v; want its own ref's, then the default branch's", storage.read)
	}

	if want := []string{goDefaultKey + ">" + own}; !slices.Equal(storage.clonedAs, want) {
		t.Fatalf("cloned across keys %v; want %v", storage.clonedAs, want)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(storage.won, []string{own}) || !slices.Equal(storage.publishExpected, []string{""}) {
		t.Fatalf("moved %v expecting %q; want its own ref's first generation, expecting nothing",
			storage.won, storage.publishExpected)
	}

	if storage.generations[goDefaultKey] != "g-main" {
		t.Fatalf("the default branch's generation is now %q", storage.generations[goDefaultKey])
	}
}

// A PULL REQUEST'S NEXT JOB MERGES INTO ITS OWN REF'S NEWEST (#1720): what another job of the
// same pull request published meanwhile is merged with, as a default branch's is.
func TestAPullRequestsGoCacheMergesIntoItsOwnRefsNewest(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, volumes, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	own := goRefKeyOf(t, service, instance, pr7Ref)
	storage.generations[own] = "g-pr7a"
	storage.devices = []string{"/dev/rbd8", "/dev/rbd9"}

	ours := "this job's object"
	if code := putObject(t, service, token, ours); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if !slices.Equal(storage.read, []string{own}) || len(storage.clonedAs) != 0 {
		t.Fatalf("read %v, cloned across keys %v; want its own ref's newest alone", storage.read,
			storage.clonedAs)
	}

	// ANOTHER JOB OF THE PULL REQUEST PUBLISHED, into what the merge clone maps.
	storage.generations[own] = "g-pr7b"
	theirs := "another job's object"
	dir := filepath.Join(volumes.dir("/dev/rbd9"), "cas", digestOf(theirs)[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, digestOf(theirs)), []byte(theirs), 0o600); err != nil {
		t.Fatal(err)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(storage.won, []string{own}) || !slices.Equal(storage.publishExpected, []string{"g-pr7b"}) {
		t.Fatalf("moved %v expecting %q; want its own ref's, over the newest", storage.won,
			storage.publishExpected)
	}

	for _, body := range []string{ours, theirs} {
		got, err := os.ReadFile(filepath.Join(volumes.dir("/dev/rbd9"), "cas", digestOf(body)[:2], digestOf(body)))
		if err != nil || !bytes.Equal(got, []byte(body)) {
			t.Errorf("the merged generation lacks %q: %v", body, err)
		}
	}
}

// WHAT IS NOT A PULL REQUEST'S PROVED JOB READS AND PUBLISHES AS BEFORE (#1720): a fork's
// pull request reads the default branch's and publishes nothing, a proved job whose
// completion names another pull request publishes nothing, and a default-branch push on a
// ref-scoped tier publishes the default branch's.
func TestOnlyAProvedPullRequestsGoCacheIsKeyedByItsRef(t *testing.T) {
	t.Parallel()

	fork := pullAuthority(pr7Ref)
	fork.Proven, fork.WriteOwnRef = false, false

	push := pullAuthority("refs/heads/main")
	push.Event, push.PublishDefault = "push", true

	for name, tc := range map[string]struct {
		attach, completion dispatch.CacheAuthority
		read, won          []string
	}{
		"a fork's pull request": {attach: fork, completion: fork, read: []string{goDefaultKey}},
		"another pull request at completion": {attach: pullAuthority(pr7Ref), completion: pullAuthority(pr8Ref),
			read: []string{"own", goDefaultKey}},
		"a default-branch push": {attach: push, completion: push, read: []string{goDefaultKey},
			won: []string{goDefaultKey}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
			service, _, token, instance, _ := goRefService(t, storage, tc.attach)
			own := goRefKeyOf(t, service, instance, pr7Ref)

			if code := putObject(t, service, token, "an object"); code != http.StatusOK {
				t.Fatalf("PUT = %d", code)
			}

			read := slices.Clone(tc.read)
			for i := range read {
				if read[i] == "own" {
					read[i] = own
				}
			}

			if !slices.Equal(storage.read, read) {
				t.Fatalf("read %v; want %v", storage.read, read)
			}

			endSession(t, service, instance, tc.completion)

			if !slices.Equal(storage.won, tc.won) {
				t.Fatalf("moved %v; want %v", storage.won, tc.won)
			}
		})
	}
}

// THE JOB IS ASKED ABOUT ONLY UNTIL ITS VOLUME IS ATTACHED (#1720): a build asks by the
// thousand, and its volume, once attached, holds its key. A named run the plane cannot prove
// the job from is the answer no session keeps, so it is the one a request would ask again.
func TestAGoCacheAsksAboutItsJobOnlyUntilItsVolumeIsAttached(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, _, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	plane := &hintedPlane{run: 31}
	service.SetAuthorityReader(plane)

	for i := range 5 {
		body := "object " + string(rune('a'+i))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/cas/go/cas/"+digestOf(body),
			strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Billet-Run", "99")

		response := httptest.NewRecorder()
		service.ServeHTTP(response, req)

		if response.Code != http.StatusOK {
			t.Fatalf("PUT %d = %d", i, response.Code)
		}
	}

	if !slices.Equal(plane.hints, []int64{99}) {
		t.Fatalf("asked about the job naming runs %v; want once", plane.hints)
	}

	if !slices.Equal(storage.read, []string{goDefaultKey}) {
		t.Fatalf("read %v; want the default branch's alone", storage.read)
	}
}

// A STORE OF OBJECTS READS A PULL REQUEST'S OWN REF, THEN THE DEFAULT BRANCH'S, AND UPLOADS
// UNDER ITS OWN REF ALONE (#1720): an entry only the default branch holds is served, its use
// recorded there as any job's read is, and what the job wrote goes up under its own ref.
func TestAPullRequestsGoObjectsAreReadThroughAndUploadedUnderItsOwnRef(t *testing.T) {
	t.Parallel()

	service, storage, _ := objectService(t)
	instance := provider.InstanceName(scopedLease)

	credentials, err := service.PrepareScoped(instance, CacheSessionScope{
		Trust: provider.TrustUntrusted, LeaseID: scopedLease, Epoch: 1, Cache: goRefScopedCache(),
	})
	if err != nil {
		t.Fatalf("PrepareScoped: %v", err)
	}

	service.SetAuthorityReader(&fakeAuthority{authority: pullAuthority(pr7Ref)})
	own := goRefKeyOf(t, service, instance, pr7Ref)

	inherited := "the default branch's object"
	inheritedRef := storecontract.BlobRef{Table: storecontract.BlobTableCAS, Digest: digestOf(inherited)}
	storage.mu.Lock()
	storage.blobs[goDefaultKey] = map[storecontract.BlobRef][]byte{inheritedRef: []byte(inherited)}
	storage.mu.Unlock()

	got := casRequest(t, service, credentials.Token, http.MethodGet, "/v1/cas/go/cas/"+digestOf(inherited), "")
	if got.Code != http.StatusOK || got.Body.String() != inherited {
		t.Fatalf("GET the default branch's = %d %q; want it served", got.Code, got.Body.String())
	}

	written := "this pull request's object"
	if code := putObject(t, service, credentials.Token, written); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	writtenRef := storecontract.BlobRef{Table: storecontract.BlobTableCAS, Digest: digestOf(written)}

	storage.mu.Lock()
	defer storage.mu.Unlock()

	if _, ok := storage.blobs[own][writtenRef]; !ok {
		t.Fatalf("its own ref holds %v; want the job's write", storage.blobs[own])
	}

	if _, ok := storage.blobs[goDefaultKey][writtenRef]; ok || len(storage.blobs[goDefaultKey]) != 1 {
		t.Fatalf("the default branch's now holds %v; want only what it held", storage.blobs[goDefaultKey])
	}

	if !slices.Contains(storage.uses[goDefaultKey], inheritedRef) {
		t.Fatalf("the default branch's uses %v; want the read recorded there", storage.uses[goDefaultKey])
	}

	if slices.Contains(storage.uses[own], inheritedRef) {
		t.Fatalf("its own ref's uses %v name the default branch's entry", storage.uses[own])
	}
}

// A GO REF KEY IS ONE CACHE STATUS COUNTS AS A REF'S (#1720).
func TestAGoRefKeyIsARefsKey(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{})
	service, _, _, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))

	if key := goRefKeyOf(t, service, instance, pr7Ref); !CacheKeyIsRef("test-deployment", key) {
		t.Fatalf("%s is not counted as a ref's", key)
	}

	if CacheKeyIsRef("test-deployment", goDefaultKey) {
		t.Fatalf("the default branch's %s is counted as a ref's", goDefaultKey)
	}

	if !sessionSetting(service.sessionOf(instance), config.CacheGo).Enabled {
		t.Fatal("the session has no Go cache")
	}
}

// A FAILED PULL REQUEST JOB'S GO CACHE PUBLISHES NOTHING (#1720), whatever its authority proves.
func TestAFailedPullRequestsGoCachePublishesNothing(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if err := service.SettleCompleted(t.Context(), instance, false, pullAuthority(pr7Ref)); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}

	closeAndRetry(t, service, instance)

	if len(storage.publishedKeys) != 0 {
		t.Fatalf("a failed job published %v", storage.publishedKeys)
	}
}

// A DAMAGED GENERATION CLONED ACROSS KEYS IS ASKED ABOUT UNDER ITS OWN KEY (#1720): the default
// branch's generation a pull request's volume was cloned from is the default branch's, and
// only its key can say whether it is damaged.
func TestADamagedGenerationClonedAcrossKeysIsCheckedUnderItsKey(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	storage.damagedGenerations = map[string]bool{"g-main": true}
	service, volumes, token, _, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	volumes.damaged = map[string]bool{"/dev/rbd8": true}

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if !slices.Equal(storage.damageKeys, []string{goDefaultKey}) {
		t.Fatalf("asked whether g-main is damaged under %v; want the default branch's key", storage.damageKeys)
	}
}

// THE BAZEL CACHE IS NOT SCOPED BY REF (#1720): a pull request's Bazel volume is the default
// branch's key, as on a default-branch tier.
func TestAPullRequestsBazelCacheIsNotScopedByRef(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{})
	service, _, _, instance, reader := goRefService(t, storage, pullAuthority(pr7Ref))
	session := service.sessionOf(instance)

	handle, err := service.openCASHandle(t.Context(), session, config.CacheBazel, true, 31)
	if err != nil {
		t.Fatalf("openCASHandle: %v", err)
	}

	handle.Close()

	if want := []string{"test-deployment.scoped/untrusted/acme/api/any/bazel"}; !slices.Equal(storage.read, want) {
		t.Fatalf("read %v; want the default branch's Bazel key alone", storage.read)
	}

	if reader.asked != 0 {
		t.Fatalf("a Bazel volume asked about its job %d times", reader.asked)
	}
}

// ONLY A VOLUME CLONED ACROSS KEYS IS ITS KEY'S FIRST GENERATION (#1720): a volume of its own
// key whose pointer went before its publication is not published in its place, as it was
// not before.
func TestAVolumeWhoseOwnKeyWentIsNotPublishedAsItsFirst(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{current: "g1"}
	service, _, token, instance := casService(t, provider.TrustTrusted, goBazelCache(), storage)

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	storage.current = ""
	finish(t, service, instance)

	if err := service.RetryClosed(t.Context()); err != nil {
		t.Logf("RetryClosed: %v", err)
	}

	if storage.published != 0 {
		t.Fatalf("a volume of g1, its key's pointer gone, was published %d times", storage.published)
	}
}
