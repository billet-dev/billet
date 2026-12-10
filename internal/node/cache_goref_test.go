package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

// goRefKeyOf is the Go build cache key of ref, spelled out rather than asked of the code
// under test: the scoped root, its kind and the ref's digest.
func goRefKeyOf(t *testing.T, _ *CacheService, _, ref string) string {
	t.Helper()

	digest := sha256.Sum256([]byte(ref))

	return "test-deployment.scoped/untrusted/acme/api/any/go-ref/" + hex.EncodeToString(digest[:])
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

	// WHAT THIS JOB WROTE reached the generation the other job published.
	got, err := os.ReadFile(filepath.Join(volumes.dir("/dev/rbd9"), "cas", digestOf(ours)[:2], digestOf(ours)))
	if err != nil || !bytes.Equal(got, []byte(ours)) {
		t.Errorf("the merged generation lacks this job's %q: %v", ours, err)
	}
}

// A PULL REQUEST'S FIRST JOB MERGES INTO WHAT ITS OWN REF GAINED MEANWHILE (#1720): a volume
// cloned across keys from the default branch's, whose own key another job of the same pull
// request published to before it, is merged into that generation, never published over it.
func TestAFirstJobMergesIntoItsRefsGenerationPublishedMeanwhile(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	storage.devices = []string{"/dev/rbd9"}
	service, volumes, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	own := goRefKeyOf(t, service, instance, pr7Ref)

	ours := "the first job's object"
	if code := putObject(t, service, token, ours); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if want := []string{goDefaultKey + ">" + own}; !slices.Equal(storage.clonedAs, want) {
		t.Fatalf("cloned across keys %v; want %v", storage.clonedAs, want)
	}

	storage.generations[own] = "g-pr7x"

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if !slices.Equal(storage.won, []string{own}) || !slices.Equal(storage.publishExpected, []string{"g-pr7x"}) {
		t.Fatalf("moved %v expecting %q; want its own ref's, merged over g-pr7x", storage.won,
			storage.publishExpected)
	}

	got, err := os.ReadFile(filepath.Join(volumes.dir("/dev/rbd9"), "cas", digestOf(ours)[:2], digestOf(ours)))
	if err != nil || !bytes.Equal(got, []byte(ours)) {
		t.Errorf("the merged generation lacks this job's %q: %v", ours, err)
	}
}

// ANOTHER PULL REQUEST'S GO CACHE IS NEVER READ (#1720): pull request 8's job reads its own
// ref's and the default branch's, never pull request 7's, which holds a generation.
func TestAPullRequestsGoCacheIsReadByItsRefAlone(t *testing.T) {
	t.Parallel()

	pr7 := goRefKeyOf(t, nil, "", pr7Ref)
	pr8 := goRefKeyOf(t, nil, "", pr8Ref)

	storage := newRefStore(map[string]string{goDefaultKey: "g-main", pr7: "g-pr7"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr8Ref))

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if !slices.Equal(storage.read, []string{pr8, goDefaultKey}) {
		t.Fatalf("read %v; want pull request 8's own, then the default branch's", storage.read)
	}

	endSession(t, service, instance, pullAuthority(pr8Ref))

	if !slices.Equal(storage.won, []string{pr8}) || storage.generations[pr7] != "g-pr7" {
		t.Fatalf("moved %v, pull request 7's now %q", storage.won, storage.generations[pr7])
	}
}

// A GO VOLUME'S REF IS DECIDED ONCE, AND STANDS THROUGH AN ATTACH'S BACKOFF (#1720): a request
// refused by the backoff decides it, later ones do not ask again, and the volume attached
// once the backoff passes is keyed as the answer said.
func TestAGoVolumesRefStandsThroughItsAttachsBackoff(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, reader := goRefService(t, storage, pullAuthority(pr7Ref))
	session := service.sessionOf(instance)
	own := goRefKeyOf(t, service, instance, pr7Ref)

	session.mu.Lock()
	session.casRetryAt = map[config.CacheKind]time.Time{config.CacheGo: service.now().Add(time.Hour)}
	session.mu.Unlock()

	for i := range 3 {
		if code := putObject(t, service, token, "refused "+string(rune('a'+i))); code == http.StatusOK {
			t.Fatalf("PUT %d during the backoff = %d", i, code)
		}
	}

	if reader.asked != 1 || len(storage.read) != 0 {
		t.Fatalf("during the backoff asked %d times, read %v; want one ask and nothing read", reader.asked,
			storage.read)
	}

	session.mu.Lock()
	delete(session.casRetryAt, config.CacheGo)
	session.mu.Unlock()

	if code := putObject(t, service, token, "after the backoff"); code != http.StatusOK {
		t.Fatalf("PUT after the backoff = %d", code)
	}

	if !slices.Equal(storage.read, []string{own, goDefaultKey}) || reader.asked != 1 {
		t.Fatalf("read %v after %d asks; want its own ref's, then the default branch's, asked once",
			storage.read, reader.asked)
	}
}

// gatedAuthority answers only once released, saying when it was asked.
type gatedAuthority struct {
	asked   chan struct{}
	release chan struct{}
}

func (g *gatedAuthority) CacheAuthority(ctx context.Context, _ string) (dispatch.CacheAuthority, error) {
	g.asked <- struct{}{}

	select {
	case <-g.release:
		return pullAuthority(pr7Ref), nil
	case <-ctx.Done():
		return dispatch.CacheAuthority{}, ctx.Err()
	}
}

// THE JOB IS ASKED ABOUT OUTSIDE THE SESSION'S LOCK (#1720): the answer may wait for the job's
// binding, a minute at most, and nothing else of the session waits with it.
func TestAGoCacheAsksAboutItsJobOutsideTheSessionsLock(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	gate := &gatedAuthority{asked: make(chan struct{}, 1), release: make(chan struct{})}
	service.SetAuthorityReader(gate)

	done := make(chan int, 1)
	go func() { done <- putObject(t, service, token, "an object") }()

	select {
	case <-gate.asked:
	case <-time.After(time.Minute):
		t.Fatal("the plane was never asked")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	session := service.sessionOf(instance)
	if err := lockCacheSession(ctx, session); err != nil {
		close(gate.release)
		<-done
		t.Fatalf("the session's lock was held while the plane was asked: %v", err)
	}
	session.mu.Unlock()

	// ANOTHER REQUEST MEANWHILE IS A MISS AT ONCE, and asks nothing.
	if code := putObject(t, service, token, "another object"); code != http.StatusServiceUnavailable {
		close(gate.release)
		<-done
		t.Fatalf("a request while the key was being decided = %d; want a miss", code)
	}

	select {
	case <-gate.asked:
		t.Fatal("a request while the key was being decided asked the plane again")
	default:
	}

	close(gate.release)

	if code := <-done; code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}
}

// A PULL REQUEST'S GO VOLUME OUTLIVES ITS NODE'S RESTART (#1720): the ref it is keyed by is
// recorded with it, so the next process publishes it under that ref as this one would have.
func TestAPullRequestsGoVolumeIsPublishedByTheNextProcess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	first, token, instance := scopedServiceIn(t, dir, provider.TrustUntrusted, goRefScopedCache(), storage)
	first.SetAuthorityReader(&fakeAuthority{authority: pullAuthority(pr7Ref)})
	first.actionIO = newDeviceVolumes(t)

	if code := putObject(t, first, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	second, err := NewCacheService("http://172.20.0.1:7718", "test-deployment", dir,
		storage, &fakeVolumeAttacher{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("the next process: %v", err)
	}
	second.actionIO = first.actionIO

	endSession(t, second, instance, pullAuthority(pr7Ref))

	own := goRefKeyOf(t, nil, "", pr7Ref)
	if !slices.Equal(storage.won, []string{own}) || !slices.Equal(storage.publishExpected, []string{""}) {
		t.Fatalf("the next process moved %v expecting %q; want its own ref's first generation", storage.won,
			storage.publishExpected)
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
		// A VOLUME KEYED BY A REF publishes only for that ref, never as the default branch may.
		"a default-branch push at completion": {attach: pullAuthority(pr7Ref), completion: push,
			read: []string{"own", goDefaultKey}},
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
// thousand, and its volume, once attached, holds its key. A named run the plane says is no
// pull request is the answer no session keeps, so it is the one a request would ask again.
func TestAGoCacheAsksAboutItsJobOnlyUntilItsVolumeIsAttached(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, _, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	plane := &hintedPlane{run: 31, definite: map[int64]bool{99: true}}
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

	// ITS REPOSITORY'S QUOTA, recorded as a Go volume's publication records it (#1748).
	if want := map[string]int64{"test-deployment.scoped/untrusted/acme/api/": 50 << 30}; !maps.Equal(storage.quotas,
		want) {
		t.Fatalf("the publication recorded quotas %v; want %v", storage.quotas, want)
	}
}

// A STORE OF OBJECTS READS ITS OWN REF FIRST, AND CACHES AND FORGETS AN ENTRY UNDER THE KEY IT
// CAME FROM (#1720): an entry both keys hold counts as its own ref's; one only the default
// branch holds is kept in the default branch's read cache; and one the default branch's
// listing named that the store no longer holds is not fetched again.
func TestAPullRequestsGoObjectsAreReadOwnRefFirstAndKeptByTheirKey(t *testing.T) {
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

	both, inherited, gone := "held by both", "held by the default branch", "listed, then gone"
	ref := func(body string) storecontract.BlobRef {
		return storecontract.BlobRef{Table: storecontract.BlobTableCAS, Digest: digestOf(body)}
	}

	storage.mu.Lock()
	storage.blobs[own] = map[storecontract.BlobRef][]byte{ref(both): []byte(both)}
	storage.blobs[goDefaultKey] = map[storecontract.BlobRef][]byte{
		ref(both): []byte(both), ref(inherited): []byte(inherited), ref(gone): []byte(gone),
	}
	storage.mu.Unlock()

	for _, body := range []string{both, inherited} {
		got := casRequest(t, service, credentials.Token, http.MethodGet, "/v1/cas/go/cas/"+digestOf(body), "")
		if got.Code != http.StatusOK || got.Body.String() != body {
			t.Fatalf("GET %q = %d %q", body, got.Code, got.Body.String())
		}
	}

	if _, err := os.Stat(service.casCachePath(goDefaultKey, "cas", digestOf(inherited))); err != nil {
		t.Fatalf("the default branch's entry is not in its key's read cache: %v", err)
	}

	// GONE AFTER THE LISTING: the first read finds it missing, and the second asks nothing.
	storage.mu.Lock()
	delete(storage.blobs[goDefaultKey], ref(gone))
	reads := storage.reads
	storage.mu.Unlock()

	for range 2 {
		if got := casRequest(t, service, credentials.Token, http.MethodGet, "/v1/cas/go/cas/"+digestOf(gone),
			""); got.Code != http.StatusNotFound {
			t.Fatalf("GET of an entry gone = %d", got.Code)
		}
	}

	storage.mu.Lock()
	fetched := storage.reads - reads
	storage.mu.Unlock()

	if fetched != 1 {
		t.Fatalf("an entry the store no longer holds was fetched %d times; want once", fetched)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	storage.mu.Lock()
	defer storage.mu.Unlock()

	if !slices.Contains(storage.uses[own], ref(both)) || slices.Contains(storage.uses[goDefaultKey], ref(both)) {
		t.Fatalf("uses: own %v, default %v; want the entry both hold counted as its own ref's",
			storage.uses[own], storage.uses[goDefaultKey])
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
	service, volumes, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	volumes.damaged = map[string]bool{"/dev/rbd8": true}

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if !slices.Equal(storage.damageKeys, []string{goDefaultKey}) {
		t.Fatalf("asked whether g-main is damaged under %v; want the default branch's key", storage.damageKeys)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	// ITS FRESH START IS ITS OWN REF'S FIRST GENERATION, the damaged one left as it was.
	own := goRefKeyOf(t, nil, "", pr7Ref)
	if !slices.Equal(storage.won, []string{own}) || !slices.Equal(storage.publishExpected, []string{""}) ||
		storage.generations[goDefaultKey] != "g-main" {
		t.Fatalf("moved %v expecting %q, the default branch's now %q; want its own ref's first generation",
			storage.won, storage.publishExpected, storage.generations[goDefaultKey])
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

	// REFUSED AS ITS MERGE IS, for want of a generation to merge into: the merge asked the
	// store for its key's newest, and found none.
	if len(storage.keys) != 2 || storage.keys[1] != storage.keys[0] {
		t.Fatalf("cloned %v; want the attach's clone of the key, then the merge's", storage.keys)
	}

	if storage.published != 0 {
		t.Fatalf("a volume of g1, its key's pointer gone, was published %d times", storage.published)
	}
}

// A GO REQUEST WHOSE RUN THE PLANE COULD NOT TELL ABOUT WAITS FOR THE BINDING (#1720), and keys
// its volume by the ref the bound job proves: could-not-tell never decides a session's key.
func TestAGoRequestWhoseRunCouldNotBeToldWaitsForTheBinding(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
		service, _, token, _, _ := goRefService(t, storage, pullAuthority(pr7Ref))
		plane := &hintedPlane{run: 31, boundAfter: 4}
		service.SetAuthorityReader(plane)

		body := "an object"
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/cas/go/cas/"+digestOf(body),
			strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Billet-Run", "99")

		start := time.Now()
		response := httptest.NewRecorder()
		service.ServeHTTP(response, req)

		if response.Code != http.StatusOK {
			t.Fatalf("PUT = %d", response.Code)
		}

		if waited := time.Since(start); waited == 0 || waited >= actionsBindingWait {
			t.Fatalf("the request waited %v; want the polls until the job was bound", waited)
		}

		own := goRefKeyOf(t, nil, "", "refs/pull/7/merge")
		if !slices.Equal(storage.read, []string{own, goDefaultKey}) {
			t.Fatalf("read %v; want the bound pull request's own ref, then the default branch's", storage.read)
		}
	})
}

// A FORK'S JOB ON A STORE OF OBJECTS READS THE DEFAULT BRANCH'S AND UPLOADS NOTHING (#1720).
func TestAForksGoObjectsReadTheDefaultAndUploadNothing(t *testing.T) {
	t.Parallel()

	service, storage, _ := objectService(t)
	instance := provider.InstanceName(scopedLease)

	credentials, err := service.PrepareScoped(instance, CacheSessionScope{
		Trust: provider.TrustUntrusted, LeaseID: scopedLease, Epoch: 1, Cache: goRefScopedCache(),
	})
	if err != nil {
		t.Fatalf("PrepareScoped: %v", err)
	}

	fork := pullAuthority(pr7Ref)
	fork.Proven, fork.WriteOwnRef = false, false
	service.SetAuthorityReader(&fakeAuthority{authority: fork})

	inherited := "the default branch's object"
	inheritedRef := storecontract.BlobRef{Table: storecontract.BlobTableCAS, Digest: digestOf(inherited)}
	storage.mu.Lock()
	storage.blobs[goDefaultKey] = map[storecontract.BlobRef][]byte{inheritedRef: []byte(inherited)}
	storage.mu.Unlock()

	got := casRequest(t, service, credentials.Token, http.MethodGet, "/v1/cas/go/cas/"+digestOf(inherited), "")
	if got.Code != http.StatusOK {
		t.Fatalf("GET the default branch's = %d", got.Code)
	}

	if code := putObject(t, service, credentials.Token, "a fork's object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	endSession(t, service, instance, fork)

	storage.mu.Lock()
	defer storage.mu.Unlock()

	if len(storage.puts) != 0 {
		t.Fatalf("a fork's job uploaded %v", storage.puts)
	}

	if _, ok := storage.blobs[goRefKeyOf(t, nil, "", pr7Ref)]; ok || len(storage.blobs) != 1 {
		t.Fatalf("the store holds keys %v; want the default branch's alone", len(storage.blobs))
	}
}

// A GO REQUEST THAT GAVE UP DECIDES NOTHING (#1720): a guest that hung up while the plane was
// asked leaves the key to the next request, which asks again and is keyed as its answer says.
func TestAGoRequestThatGaveUpDecidesNothing(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	gate := &gatedAuthority{asked: make(chan struct{}, 1), release: make(chan struct{})}
	service.SetAuthorityReader(gate)

	ctx, hangUp := context.WithCancel(t.Context())
	done := make(chan int, 1)

	go func() {
		body := "an object"
		req := httptest.NewRequestWithContext(ctx, http.MethodPut, "/v1/cas/go/cas/"+digestOf(body),
			strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)

		response := httptest.NewRecorder()
		service.ServeHTTP(response, req)
		done <- response.Code
	}()

	select {
	case <-gate.asked:
	case <-time.After(time.Minute):
		t.Fatal("the plane was never asked")
	}

	hangUp()
	<-done

	if ref := service.sessionOf(instance).goRef.Load(); ref != nil {
		t.Fatalf("a request that gave up decided the key's ref %q", *ref)
	}

	service.SetAuthorityReader(&fakeAuthority{authority: pullAuthority(pr7Ref)})

	if code := putObject(t, service, token, "the next object"); code != http.StatusOK {
		t.Fatalf("the next PUT = %d", code)
	}

	if want := []string{goRefKeyOf(t, nil, "", pr7Ref), goDefaultKey}; !slices.Equal(storage.read, want) {
		t.Fatalf("read %v; want %v, keyed by the next request's answer", storage.read, want)
	}
}

// putNaming is a Go PUT naming run in its header, answering its status.
func putNaming(t *testing.T, service *CacheService, token, body, run string) int {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/v1/cas/go/cas/"+digestOf(body),
		strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Billet-Run", run)

	response := httptest.NewRecorder()
	service.ServeHTTP(response, req)

	return response.Code
}

// COULD-NOT-TELL DECIDES NO GO KEY EVEN AFTER THE BINDING'S WAIT IS SPENT (#1720): an answer
// that could not tell, with no wait left to take, is a miss that keys nothing, and a later
// ask that proves the pull request keys the volume by its ref.
func TestACouldNotTellDecidesNoGoKeyAfterTheWaitIsSpent(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	plane := &hintedPlane{run: 31, boundAfter: 1}
	service.SetAuthorityReader(plane)

	session := service.sessionOf(instance)
	session.authorityMu.Lock()
	session.bindingWaited = true
	session.authorityMu.Unlock()

	if code := putNaming(t, service, token, "first", "99"); code != http.StatusServiceUnavailable {
		t.Fatalf("PUT on a could-not-tell = %d; want a miss", code)
	}

	if ref := session.goRef.Load(); ref != nil || len(storage.read) != 0 {
		t.Fatalf("a could-not-tell decided %v and read %v; want nothing decided or read", ref, storage.read)
	}

	// THE RETRY'S TIME, and the unproven answer's, passed.
	session.mu.Lock()
	session.goRefRetryAt = time.Time{}
	session.mu.Unlock()
	session.authorityMu.Lock()
	session.unprovenUntil = time.Time{}
	session.authorityMu.Unlock()

	if code := putNaming(t, service, token, "second", "99"); code != http.StatusOK {
		t.Fatalf("PUT once the job is bound = %d", code)
	}

	if want := []string{goRefKeyOf(t, nil, "", pr7Ref), goDefaultKey}; !slices.Equal(storage.read, want) {
		t.Fatalf("read %v; want %v, keyed by the bound pull request", storage.read, want)
	}
}

// A WAIT FOR A GO KEY ENDS ON A DEFINITE NO (#1720): a run the plane could not tell about at
// first, and then says is never a pull request's merge ref, is answered so at that poll,
// not when the job is bound.
func TestAGoKeysWaitEndsOnADefiniteNo(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
		service, _, token, _, _ := goRefService(t, storage, pullAuthority(pr7Ref))
		plane := &hintedPlane{run: 31, boundAfter: 10, definiteAfter: 2}
		service.SetAuthorityReader(plane)

		start := time.Now()
		if code := putNaming(t, service, token, "an object", "99"); code != http.StatusOK {
			t.Fatalf("PUT = %d", code)
		}

		if waited := time.Since(start); waited != 2*actionsBindingPoll {
			t.Fatalf("waited %v; want the two polls until the plane said", waited)
		}

		if !slices.Equal(storage.read, []string{goDefaultKey}) {
			t.Fatalf("read %v; want the default branch's alone", storage.read)
		}
	})
}

// A GO REQUEST WHOSE CACHE IS OFF ASKS NOTHING (#1720): it is refused as off, at once.
func TestAGoRequestWhoseCacheIsOffAsksNothing(t *testing.T) {
	t.Parallel()

	spec := goRefScopedCache()
	spec.Go.Enabled = false

	service, _, token, _ := casService(t, provider.TrustUntrusted, spec, newRefStore(map[string]string{}))
	plane := &hintedPlane{run: 31}
	service.SetAuthorityReader(plane)

	if code := putNaming(t, service, token, "an object", "31"); code != http.StatusForbidden {
		t.Fatalf("PUT with the Go cache off = %d; want refused", code)
	}

	if len(plane.hints) != 0 {
		t.Fatalf("a request whose cache is off asked about runs %v", plane.hints)
	}
}

// A GO KEY THE PLANE COULD NOT ANSWER FOR IS NOT ASKED AGAIN BY EVERY REQUEST (#1720): a
// build asks by the thousand, and a plane that failed sets no unproven answer to stand a
// while, so the key's own retry is all that spares it.
func TestAGoKeyIsNotAskedAgainBeforeItsRetry(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	failing := &fakeAuthority{err: errors.New("the control plane did not answer")}
	service.SetAuthorityReader(failing)

	session := service.sessionOf(instance)
	session.authorityMu.Lock()
	session.bindingWaited = true
	session.authorityMu.Unlock()

	for i := range 3 {
		if code := putObject(t, service, token, "object "+string(rune('a'+i))); code != http.StatusServiceUnavailable {
			t.Fatalf("PUT %d with no answer = %d; want a miss", i, code)
		}
	}

	if failing.asked != 1 {
		t.Fatalf("asked %d times before the retry; want once", failing.asked)
	}
}

// A GO KEY'S WAIT THAT ENDED ON A DEFINITE NO LEAVES THE JOB'S ACTIONS CACHE ITS OWN WAIT
// (#1720): the job was never bound, so an Actions cache call after it still waits for the
// binding and is served from the store, never sent to GitHub for the Go key's sake.
func TestAGoKeysDefiniteNoLeavesTheActionsCacheItsWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
		service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
		plane := &hintedPlane{run: 31, boundAfter: 6, definiteAfter: 2}
		service.SetAuthorityReader(plane)

		if code := putNaming(t, service, token, "an object", "99"); code != http.StatusOK {
			t.Fatalf("PUT = %d", code)
		}

		session := service.sessionOf(instance)
		if session.bindingWaited || !session.unprovenUntil.IsZero() {
			t.Fatalf("the Go key's wait was taken for the job's: waited %v, unproven until %v",
				session.bindingWaited, session.unprovenUntil)
		}

		start := time.Now()
		keys, disposition := service.actionsKeysForCall(t.Context(), session, authorityCall{})

		if disposition != "" || keys.read == nil || time.Since(start) == 0 {
			t.Fatalf("the Actions cache call was %q after %v; want it served once the job was bound",
				disposition, time.Since(start))
		}
	})
}

// A DEFINITE NO THAT STANDS FROM AN EARLIER CALL KEYS THE GO VOLUME AT ONCE (#1720): a fork's
// bound job, answered unproven to its Actions cache call, is answered so to its first Go
// request, which reads the default branch's without asking or waiting.
func TestAStandingUnprovenAnswerKeysTheGoVolumeAtOnce(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, reader := goRefService(t, storage, forkAuthority())

	if _, disposition := service.actionsKeysForCall(t.Context(), service.sessionOf(instance),
		authorityCall{}); disposition == "" {
		t.Fatal("a fork's Actions cache call was served from the store")
	}

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT after the unproven answer = %d; want it served", code)
	}

	if !slices.Equal(storage.read, []string{goDefaultKey}) || reader.asked != 1 {
		t.Fatalf("read %v after %d asks; want the default branch's, asked once", storage.read, reader.asked)
	}
}

// COULD-NOT-TELL DOES NOT COST A JOB ITS GO CACHE FOR GOOD (#1720): after goRefTriesMax answers
// that could not tell, the volume is the default branch's.
func TestAGoKeyThatCannotBeToldIsTheDefaultBranchsInTheEnd(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	service.SetAuthorityReader(&fakeAuthority{err: errors.New("the control plane did not answer")})

	session := service.sessionOf(instance)
	session.authorityMu.Lock()
	session.bindingWaited = true
	session.authorityMu.Unlock()

	for i := range goRefTriesMax {
		code := putObject(t, service, token, "object "+string(rune('a'+i)))

		if last := i == goRefTriesMax-1; last != (code == http.StatusOK) {
			t.Fatalf("PUT %d = %d; want misses until the last could-not-tell, then served", i, code)
		}

		session.mu.Lock()
		session.goRefRetryAt = time.Time{}
		session.mu.Unlock()
	}

	if !slices.Equal(storage.read, []string{goDefaultKey}) {
		t.Fatalf("read %v; want the default branch's", storage.read)
	}

	// A PULL REQUEST'S JOB KEYED SO PUBLISHES NOTHING to the default branch's.
	endSession(t, service, instance, pullAuthority(pr7Ref))

	if len(storage.publishedKeys) != 0 {
		t.Fatalf("a pull request's Go volume on the default branch's key published %v", storage.publishedKeys)
	}
}

// A SESSION WITH NO PLANE TO ASK KEYS ITS GO VOLUME AT ONCE (#1720): nothing can be proved
// there, so its volume is the default branch's, and no request is a miss for it.
func TestAGoVolumeWithNoPlaneToAskIsTheDefaultBranchs(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, _ := casService(t, provider.TrustUntrusted, goRefScopedCache(), storage)

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	if !slices.Equal(storage.read, []string{goDefaultKey}) {
		t.Fatalf("read %v; want the default branch's", storage.read)
	}
}

// A GO KEY'S COULD-NOT-TELL STANDS NOTHING FOR THE JOB'S ACTIONS CACHE (#1720): with the
// binding's wait spent, an unbound answer to a ref-scoped read is not the job's to keep, so
// its next Actions cache call asks, and is served once the job is bound.
func TestAGoKeysCouldNotTellStandsNothingForTheActionsCache(t *testing.T) {
	t.Parallel()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, pullAuthority(pr7Ref))
	plane := &hintedPlane{run: 31, boundAfter: 1}
	service.SetAuthorityReader(plane)

	session := service.sessionOf(instance)
	session.authorityMu.Lock()
	session.bindingWaited = true
	session.authorityMu.Unlock()

	if code := putNaming(t, service, token, "an object", "99"); code != http.StatusServiceUnavailable {
		t.Fatalf("PUT on a could-not-tell = %d; want a miss", code)
	}

	if _, disposition := service.actionsKeysForCall(t.Context(), session, authorityCall{}); disposition != "" {
		t.Fatalf("the Actions cache call after it was %q; want it asked and served", disposition)
	}
}

// AN ANSWER ABOUT ANOTHER LEASE DECIDES NO GO KEY (#1720): it names a job, but not this
// session's, so it could not tell about this one.
func TestAnAnswerAboutAnotherLeaseDecidesNoGoKey(t *testing.T) {
	t.Parallel()

	another := forkAuthority()
	another.LeaseID = "another-lease"

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance, _ := goRefService(t, storage, another)

	if code := putObject(t, service, token, "an object"); code != http.StatusServiceUnavailable {
		t.Fatalf("PUT on another lease's answer = %d; want a miss", code)
	}

	if ref := service.sessionOf(instance).goRef.Load(); ref != nil {
		t.Fatalf("another lease's answer decided the key %q", *ref)
	}
}

// A REF KEY'S PUBLICATION RECORDS ITS REPOSITORY'S QUOTA (#1720), a sticky disk's as a Go
// volume's, under the repository's scope, so whichever node sweeps the store holds the
// repository to it; a default-branch publication records none.
func TestARefPublicationRecordsItsRepositorysQuota(t *testing.T) {
	t.Parallel()

	scope := "test-deployment.scoped/untrusted/acme/api/"

	sticky := newRefStore(map[string]string{defaultKey: "g-main"})
	service, _, instance := attachRefScoped(t, sticky, pullAuthority(pr7Ref))
	endSession(t, service, instance, pullAuthority(pr7Ref))

	if sticky.quotas[scope] != int64(50<<30) {
		t.Fatalf("a sticky disk's publication recorded %v; want 50GiB for %s", sticky.quotas, scope)
	}

	goStore := newRefStore(map[string]string{goDefaultKey: "g-main"})
	goService, _, token, goInstance, _ := goRefService(t, goStore, pullAuthority(pr7Ref))

	if code := putObject(t, goService, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	endSession(t, goService, goInstance, pullAuthority(pr7Ref))

	if goStore.quotas[scope] != int64(50<<30) {
		t.Fatalf("a Go volume's publication recorded %v; want 50GiB for %s", goStore.quotas, scope)
	}

	push := pullAuthority("refs/heads/main")
	push.Event, push.PublishDefault = "push", true

	defaults := newRefStore(map[string]string{defaultKey: "g-main"})
	pushService, _, pushInstance := attachRefScoped(t, defaults, push)
	endSession(t, pushService, pushInstance, push)

	if len(defaults.publishedKeys) == 0 || len(defaults.quotas) != 0 {
		t.Fatalf("a default-branch publication of %v recorded quotas %v; want none", defaults.publishedKeys,
			defaults.quotas)
	}
}

// A REF PUBLICATION RECORDS THE SESSION'S OWN QUOTA UNDER ITS LOWERCASED SCOPE (#1720), as the
// keys it holds are spelled; and a default-branch Go publication records none.
func TestARefPublicationRecordsItsTiersQuotaUnderItsKeysSpelling(t *testing.T) {
	t.Parallel()

	enabled := true
	spec := config.Tier{Cache: &config.TierCache{Publish: config.CachePublishRefScoped, RefQuota: 20 * config.GiB,
		Go: &config.GoCache{Enabled: &enabled}},
		CacheScope: &config.CacheScope{Owner: "Acme", Repository: "API"}}.EffectiveCache()

	storage := newRefStore(map[string]string{goDefaultKey: "g-main"})
	service, _, token, instance := casService(t, provider.TrustUntrusted, &spec, storage)
	service.SetAuthorityReader(&fakeAuthority{authority: pullAuthority(pr7Ref)})

	if code := putObject(t, service, token, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	endSession(t, service, instance, pullAuthority(pr7Ref))

	if want := map[string]int64{"test-deployment.scoped/untrusted/acme/api/": int64(20 * config.GiB)}; !maps.Equal(
		storage.quotas, want) {
		t.Fatalf("recorded %v; want %v", storage.quotas, want)
	}

	push := pullAuthority("refs/heads/main")
	push.Event, push.PublishDefault = "push", true

	defaults := newRefStore(map[string]string{goDefaultKey: "g-main"})
	goService, _, goToken, goInstance, _ := goRefService(t, defaults, push)

	if code := putObject(t, goService, goToken, "an object"); code != http.StatusOK {
		t.Fatalf("PUT = %d", code)
	}

	endSession(t, goService, goInstance, push)

	if len(defaults.won) == 0 || len(defaults.quotas) != 0 {
		t.Fatalf("a default-branch Go publication of %v recorded quotas %v; want none", defaults.won, defaults.quotas)
	}
}
