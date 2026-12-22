package node

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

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
	if n := strings.Count(logged.String(), "\n"); n != 1 || !strings.Contains(logged.String(), "newer") ||
		!strings.Contains(logged.String(), "cloned") || !strings.Contains(logged.String(), "failed_attempts=") {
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
	if _, ok := supersededBy(attachment, &storecontract.PointerMovedError{Current: "newer", Expected: "cloned"}); ok {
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
	service.log = slog.New(slog.NewTextHandler(&logged, nil))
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
	if n := strings.Count(logged.String(), "could not yet publish"); n != 1 {
		t.Errorf("%d attempts logged %d lines, want one: %s", storage.published, n, logged.String())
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
