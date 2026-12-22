package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
	storecontract "github.com/billet-dev/billet/internal/store"
)

// deferredSticky is a committed sticky disk whose job completed with the authority to
// publish it, of a closed session, with what the service logs.
func deferredSticky(t *testing.T, publication string) (
	*CacheService, *fakeCacheStore, *cacheSession, *cacheAttachment, *bytes.Buffer,
) {
	t.Helper()

	service, storage, session, attachment := attachedSticky(t)
	var logged bytes.Buffer
	service.log = slog.New(slog.NewTextHandler(&logged, nil))

	session.mu.Lock()
	defer session.mu.Unlock()
	attachment.Deferred, attachment.Ready, attachment.Publication = true, true, publication
	attachment.Volume.Generation = "cloned"
	attachment.Intent = &publishIntent{LeaseID: "lease", JobID: "1", RunID: 1, At: service.now()}
	storage.current = "cloned"

	return service, storage, session, attachment, &logged
}

// A CAS PUBLICATION WHOSE KEY MOVED ON IS GIVEN UP AT ONCE, IN ONE LINE. A reference
// deployment retried 25 jobs' about 2,200 times in two days, each until its half hour
// ended, and none could have been published.
func TestADeferredPublicationWhoseKeyMovedOnIsGivenUpAtOnce(t *testing.T) {
	t.Parallel()

	service, storage, session, attachment, logged := deferredSticky(t, publicationCAS)
	storage.current = "newer"

	session.mu.Lock()
	defer session.mu.Unlock()
	for pass := range 3 {
		done, err := service.publishDeferred(t.Context(), session, 0, attachment)
		if err != nil || !done {
			t.Fatalf("pass %d answered done %v, %v; want the publication given up", pass+1, done, err)
		}
	}

	if attachment.Journal.Phase != phaseAbandoned || attachment.Journal.Unsettled {
		t.Errorf("journal %+v; want it abandoned, and its refused publication settled", attachment.Journal)
	}
	if storage.published != 1 || storage.current != "newer" {
		t.Errorf("the store was asked %d time(s) and holds %q; want once, and the newer generation",
			storage.published, storage.current)
	}
	if len(storage.writers) != 0 || len(storage.released) != 1 {
		t.Errorf("the writer was left held: %v, released %v", storage.writers, storage.released)
	}
	if n := strings.Count(logged.String(), "\n"); n != 1 || !strings.Contains(logged.String(), "failed_attempts=1") ||
		!strings.Contains(logged.String(), `is at generation \"newer\", not \"cloned\"`) {
		t.Errorf("logged %d line(s), want one naming both generations and the attempts: %s", n, logged.String())
	}
}

// ONLY THAT REFUSAL IS FINAL. A pointer that is gone, a conflict that names no generation
// and a store that did not answer are each tried again, and published once they can be.
func TestADeferredPublicationIsTriedAgainAfterAnyOtherRefusal(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ refuse, recover func(*fakeCacheStore) }{
		"the pointer is gone": {func(f *fakeCacheStore) { f.current = "" }, func(f *fakeCacheStore) { f.current = "cloned" }},
		"a bare conflict":     {func(f *fakeCacheStore) { f.publishConflicts = 1 }, func(*fakeCacheStore) {}},
		"no answer": {func(f *fakeCacheStore) { f.publishErr = errors.New("rbd did not answer") },
			func(f *fakeCacheStore) { f.publishErr = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			service, storage, session, attachment, _ := deferredSticky(t, publicationCAS)
			tc.refuse(storage)

			session.mu.Lock()
			defer session.mu.Unlock()
			if done, err := service.publishDeferred(t.Context(), session, 0, attachment); done || err == nil {
				t.Fatalf("the refused pass answered done %v, %v; want it owed", done, err)
			}
			tc.recover(storage)
			done, err := service.publishDeferred(t.Context(), session, 0, attachment)
			if err != nil || !done || attachment.Journal.Phase != phasePublished || storage.current != "next" {
				t.Errorf("the next pass answered done %v, %v, journal %+v, pointer %q; want it published", done, err,
					attachment.Journal, storage.current)
			}
		})
	}
}

// LAST-WRITE-WINS GOES AGAIN FROM THE NEWER GENERATION, and is never superseded.
func TestALastWriteWinsPublicationIsNeverSuperseded(t *testing.T) {
	t.Parallel()

	service, storage, session, attachment, _ := deferredSticky(t, publicationLWW)
	storage.current = "newer"

	session.mu.Lock()
	defer session.mu.Unlock()
	done, err := service.publishDeferred(t.Context(), session, 0, attachment)
	if err != nil || !done || attachment.Journal.Phase != phasePublished || storage.current != "next" {
		t.Errorf("done %v, %v, journal %+v, pointer %q; want it published over the newer", done, err,
			attachment.Journal, storage.current)
	}
	if moved, ok := supersededBy(attachment, &storecontract.PointerMovedError{Current: "newer", Expected: "cloned"}); ok || moved != nil {
		t.Error("a last-write-wins publication that lost a second race was called superseded")
	}
}

// A PUBLICATION TRIED AGAIN IS SAID ONCE, not once a pass, and its end says how many
// attempts failed.
func TestARetriedPublicationIsLoggedOnce(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{publishErr: errors.New("rbd did not answer")}
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
	var logged bytes.Buffer
	service.log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	attachAndCommit(t, service, token)
	if err := service.SettleCompleted(t.Context(), instance, true, publishingAuthority()); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for range 5 {
		if err := service.RetryClosed(t.Context()); !OnlyPublicationsPending(err) {
			t.Fatalf("RetryClosed = %v, want only a publication owed", err)
		}
	}
	if storage.published < 3 {
		t.Fatalf("the publication was tried %d time(s), so nothing was retried", storage.published)
	}
	if n := retriesSaid(&logged, slog.LevelWarn); n != 1 {
		t.Errorf("%d attempts logged %d warnings, want one: %s", storage.published, n, logged.String())
	}
	if n := retriesSaid(&logged, slog.LevelDebug); n != storage.published-1 {
		t.Errorf("%d attempts logged %d repeats at debug: %s", storage.published, n, logged.String())
	}
	for name, err := range map[string]error{
		"nothing": nil, "another failure": errors.New("rbd: busy"),
		"both": errors.Join(fmt.Errorf("slot 0: %w", errPublicationPending), errors.New("rbd: busy")),
	} {
		if OnlyPublicationsPending(err) {
			t.Errorf("%s was called only a publication owed", name)
		}
	}
}

// retriesSaid is how many times logged says, at level, that a publication is tried again.
func retriesSaid(logged *bytes.Buffer, level slog.Level) int {
	return strings.Count(logged.String(), "level="+level.String()+` msg="could not yet publish`)
}

// WHAT FAILED BESIDE THE PUBLICATION IS SAID EVERY TIME, and a wait for the breaker once.
func TestASaidRetryHidesNothingElse(t *testing.T) {
	t.Parallel()

	service, _, session, attachment, logged := deferredSticky(t, publicationCAS)
	refused := errors.New("rbd did not answer")
	for _, step := range []struct {
		name     string
		err      error
		warnings int
	}{
		{"a session not recorded", errors.New("write session: no space left"), 1},
		{"the first refusal", retryPublication(refused, nil), 2},
		{"the same again", retryPublication(refused, nil), 2},
		{"a writer not released", retryPublication(refused, errors.New("release: rbd: busy")), 3},
		{"a session not recorded again", errors.New("write session: no space left"), 4},
		{"the breaker opening", nil, 5},
		{"the breaker still open", nil, 5},
		{"the refusal alone again", retryPublication(refused, nil), 5},
	} {
		service.sayRetry(t.Context(), session, 0, attachment, step.err)
		if n := retriesSaid(logged, slog.LevelWarn); n != step.warnings {
			t.Fatalf("after %s: %d warnings, want %d: %s", step.name, n, step.warnings, logged.String())
		}
	}
}

// deafStore publishes and loses the answer once, and cannot look the pointer up after.
type deafStore struct {
	*namingStore
	deaf   bool
	quotas int
}

func (d *deafStore) RecordRefQuota(context.Context, string, int64) error {
	d.quotas++

	return nil
}

func (d *deafStore) Current(ctx context.Context, key string) (string, error) {
	if d.deaf {
		return "", errors.New("rbd did not answer")
	}

	return d.namingStore.Current(ctx, key)
}

func (d *deafStore) PublishCAS(ctx context.Context, key, expected string, candidate storecontract.Candidate,
	lease storecontract.WriterLease, fence storecontract.FencingToken,
) error {
	err := d.namingStore.PublishCAS(ctx, key, expected, candidate, lease, fence)
	if err == nil {
		d.deaf = true

		return errors.New("rbd did not answer")
	}

	return err
}

// ITS OWN PUBLICATION IS NOT ANOTHER'S. One that landed unheard is refused by the pointer
// it moved, is recorded as published as any other is, and keeps its candidate.
func TestAPublicationThatLandedUnheardIsNotSuperseded(t *testing.T) {
	t.Parallel()

	storage := &deafStore{namingStore: &namingStore{fakeCacheStore: &fakeCacheStore{}}}
	cache := defaultBranchCache()
	cache.RefQuota = 1 << 30
	service, token, instance := scopedService(t, provider.TrustUntrusted, cache, nil, storage)
	var logged bytes.Buffer
	service.log = slog.New(slog.NewTextHandler(&logged, nil))
	storage.current = "cloned"
	attachAndCommit(t, service, token)
	if err := service.SettleCompleted(t.Context(), instance, true, publishingAuthority()); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	// A REF-SCOPED ONE, once its completion was granted, so that its quota is owed too.
	service.mu.Lock()
	session := service.byToken[token]
	service.mu.Unlock()
	session.mu.Lock()
	for _, attachment := range session.slots {
		if attachment != nil {
			attachment.Ref = "refs/pull/1/merge"
		}
	}
	session.mu.Unlock()

	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.RetryClosed(t.Context()); !OnlyPublicationsPending(err) || !storage.deaf {
		t.Fatalf("the unheard pass answered %v, landed %v; want it owed", err, storage.deaf)
	}
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("the next pass answered %v, want it settled", err)
	}

	service.mu.Lock()
	held := len(service.byInstance)
	service.mu.Unlock()
	if held != 0 || storage.published != 2 || storage.current != "next" || len(storage.writers) != 0 ||
		len(storage.discards) != 0 || storage.quotas != 1 || strings.Contains(logged.String(), "abandoned") {
		t.Errorf("%d session(s) held, asked %d time(s), pointer %q, writers %v, discarded %v, %d quota(s) recorded; "+
			"want it published once and settled: %s", held, storage.published, storage.current, storage.writers,
			storage.discards, storage.quotas, logged.String())
	}
}

// THROUGH THE SESSION'S OWN CLEANUP: a superseded publication leaves no session, writer
// or candidate behind.
func TestASupersededPublicationEndsItsSession(t *testing.T) {
	t.Parallel()

	storage := &namingStore{fakeCacheStore: &fakeCacheStore{advanceOnSnapshot: true}}
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
	storage.current = "cloned"
	attachAndCommit(t, service, token)
	endSession(t, service, instance, publishingAuthority())
	if err := service.RetryClosed(t.Context()); err != nil {
		t.Fatalf("RetryClosed = %v, want nothing owed", err)
	}
	service.mu.Lock()
	held := len(service.byInstance)
	service.mu.Unlock()
	if held != 0 || storage.published != 1 || storage.current != "concurrent" || len(storage.writers) != 0 {
		t.Errorf("%d session(s) held, asked %d time(s), pointer %q, writers %v; want it over in one attempt",
			held, storage.published, storage.current, storage.writers)
	}
	// ITS CANDIDATE GOES WITH IT, once: a settled refusal published nothing.
	if len(storage.snapshotAs) != 1 || !slices.Equal(storage.discards, storage.snapshotAs) {
		t.Errorf("discarded %v of the candidates %v, want the refused one", storage.discards, storage.snapshotAs)
	}
}

// A PUBLICATION WAITING FOR THE BREAKER IS SAID, once, by the session's cleanup.
func TestAPublicationTheBreakerHoldsIsSaidOnce(t *testing.T) {
	t.Parallel()

	storage := &fakeCacheStore{}
	service, token, instance := scopedService(t, provider.TrustUntrusted, defaultBranchCache(), nil, storage)
	var logged bytes.Buffer
	service.log = slog.New(slog.NewTextHandler(&logged, nil))
	attachAndCommit(t, service, token)
	service.breaker = newStoreBreaker("test", time.Minute, service.log, func() {})
	failThree(service.breaker)
	if !service.breaker.isOpen() {
		t.Fatal("the breaker is not open, so nothing waits for it")
	}
	if err := service.SettleCompleted(t.Context(), instance, true, publishingAuthority()); err != nil {
		t.Fatalf("SettleCompleted: %v", err)
	}
	if err := service.Close(t.Context(), instance); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for range 3 {
		if err := service.RetryClosed(t.Context()); !OnlyPublicationsPending(err) {
			t.Fatalf("RetryClosed = %v, want only a publication owed", err)
		}
	}
	if n := retriesSaid(&logged, slog.LevelWarn); n != 1 || storage.published != 0 ||
		!strings.Contains(logged.String(), errStoreNotAsked.Error()) {
		t.Errorf("%d warnings, asked %d time(s); want one naming the breaker: %s", n, storage.published,
			logged.String())
	}
}
