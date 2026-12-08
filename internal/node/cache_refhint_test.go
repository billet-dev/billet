package node

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/provider"
)

// stickyAttach attaches the npm disk, its attach naming run in the header the sticky-disk
// action sends, none where run is empty.
func stickyAttach(t *testing.T, service *CacheService, token, run string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/volumes",
		strings.NewReader(`{"key":"npm","size_bytes":10737418240,"architecture":"amd64"}`))
	req.Header.Set("Authorization", "Bearer "+token)

	if run != "" {
		req.Header.Set("X-Billet-Run", run)
	}

	response := httptest.NewRecorder()
	service.ServeHTTP(response, req)

	return response
}

// A STICKY ATTACH NAMING ITS RUN READS ITS PULL REQUEST'S REF AT ONCE (#1720): the plane
// proves the job early from the run the attach names, as the Actions cache's restore is,
// so the attach does not wait for JobStarted's binding.
func TestAStickyAttachNamingItsRunReadsItsOwnRefAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31}
		storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7"})
		service, token, _ := scopedService(t, provider.TrustUntrusted, refScopedCache(), &fakeAuthority{}, storage)
		service.SetAuthorityReader(plane)

		start := time.Now()
		if got := stickyAttach(t, service, token, "31"); got.Code != http.StatusCreated {
			t.Fatalf("attach = %d: %s", got.Code, got.Body.String())
		}

		if waited := time.Since(start); waited != 0 {
			t.Fatalf("the attach waited %v; want none", waited)
		}

		if !slices.Equal(plane.hints, []int64{31}) {
			t.Fatalf("the plane was named runs %v; want [31]", plane.hints)
		}

		if !slices.Equal(storage.read, []string{refKey(pr7Ref)}) {
			t.Fatalf("read %v; want its own pull request's ref", storage.read)
		}
	})
}

// A STICKY ATTACH NAMING A RUN THE PLANE SAYS IS NO PULL REQUEST READS THE DEFAULT BRANCH'S
// AT ONCE (#1720): a fork's pull request or a branch's push is never proved a pull request's
// ref, so the attach reads as it would on a tier that does not scope by ref, without
// waiting for the binding. Nothing is kept: the session's next call asks again.
func TestAStickyAttachNamingARunThatIsNoPullRequestReadsTheDefaultAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31, boundAfter: 4, definite: map[int64]bool{99: true}}
		storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7"})
		service, token, instance := scopedService(t, provider.TrustUntrusted, refScopedCache(), &fakeAuthority{},
			storage)
		service.SetAuthorityReader(plane)

		start := time.Now()
		if got := stickyAttach(t, service, token, "99"); got.Code != http.StatusCreated {
			t.Fatalf("attach = %d: %s", got.Code, got.Body.String())
		}

		if waited := time.Since(start); waited != 0 {
			t.Fatalf("the attach waited %v; want none", waited)
		}

		if !slices.Equal(plane.hints, []int64{99}) {
			t.Fatalf("the plane was named runs %v; want the attach's 99 once", plane.hints)
		}

		if !slices.Equal(storage.read, []string{defaultKey}) {
			t.Fatalf("read %v; want the default branch's alone", storage.read)
		}

		session := service.sessionOf(instance)
		if session.actionsAuthority != nil || !session.unprovenUntil.IsZero() || session.bindingWaited {
			t.Fatalf("the session kept %+v, unproven until %v, waited %v; want nothing kept",
				session.actionsAuthority, session.unprovenUntil, session.bindingWaited)
		}
	})
}

// A STICKY ATTACH WHOSE RUN THE PLANE COULD NOT TELL ABOUT WAITS FOR THE BINDING (#1720): a
// run that is not this lease's runner's, a job GitHub has not listed in progress yet, or a
// read that failed is answered unbound without saying it is no pull request, which never
// stands for a no; and so is every unbound answer of a plane older than
// VersionNoPullRequest, which never says. The attach waits for the binding and reads the ref
// the bound job proves, never the named run's (nodeplane's
// TestAnUnboundLeaseIsAnsweredForReadsFromTheRunItNames: nothing of another run is read).
func TestAStickyAttachWhoseRunCouldNotBeToldWaitsForTheBinding(t *testing.T) {
	t.Parallel()

	for name, plane := range map[string]*hintedPlane{
		"a plane that could not tell": {run: 31, boundAfter: 4},
		"an older plane, of a run that is no pull request": {run: 31, boundAfter: 4,
			definite: map[int64]bool{99: true}, old: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7",
					refKey(pr8Ref): "g-pr8"})
				service, token, _ := scopedService(t, provider.TrustUntrusted, refScopedCache(), &fakeAuthority{},
					storage)
				service.SetAuthorityReader(plane)

				start := time.Now()
				if got := stickyAttach(t, service, token, "99"); got.Code != http.StatusCreated {
					t.Fatalf("attach = %d: %s", got.Code, got.Body.String())
				}

				if waited := time.Since(start); waited == 0 || waited >= actionsBindingWait {
					t.Fatalf("the attach waited %v; want the polls until the job was bound", waited)
				}

				if len(plane.hints) == 0 || plane.hints[0] != 99 {
					t.Fatalf("the plane was named runs %v; want the attach's 99 first", plane.hints)
				}

				if !slices.Equal(storage.read, []string{refKey(pr7Ref)}) {
					t.Fatalf("read %v; want the bound job's own ref alone", storage.read)
				}
			})
		})
	}
}

// A STICKY ATTACH NAMING NO RUN WAITS FOR THE BINDING (#1720): an action pinned before it
// named its run gets the binding's answer, its own pull request's ref.
func TestAStickyAttachNamingNoRunWaitsForTheBinding(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31, boundAfter: 4}
		storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7"})
		service, token, _ := scopedService(t, provider.TrustUntrusted, refScopedCache(), &fakeAuthority{}, storage)
		service.SetAuthorityReader(plane)

		start := time.Now()
		if got := stickyAttach(t, service, token, ""); got.Code != http.StatusCreated {
			t.Fatalf("attach = %d: %s", got.Code, got.Body.String())
		}

		if waited := time.Since(start); waited == 0 || waited >= actionsBindingWait {
			t.Fatalf("the attach waited %v; want the polls until the job was bound", waited)
		}

		if !slices.Equal(storage.read, []string{refKey(pr7Ref)}) {
			t.Fatalf("read %v; want the bound job's own ref", storage.read)
		}
	})
}

// A REFUSED ATTACH NEVER WAITS FOR THE BINDING: sticky disks off for the job, or a set of
// slots already full, are refused before the plane is asked anything.
func TestARefusedStickyAttachAsksThePlaneNothing(t *testing.T) {
	t.Parallel()

	spec := refScopedCache()
	spec.StickyDisks.Enabled = false

	plane := &hintedPlane{run: 31}
	service, token, _ := scopedService(t, provider.TrustUntrusted, spec, &fakeAuthority{},
		newRefStore(map[string]string{defaultKey: "g-main"}))
	service.SetAuthorityReader(plane)

	if got := stickyAttach(t, service, token, "31"); got.Code != http.StatusForbidden {
		t.Fatalf("attach = %d: %s; want refused", got.Code, got.Body.String())
	}

	if len(plane.hints) != 0 {
		t.Fatalf("a refused attach asked the plane about runs %v", plane.hints)
	}

	// FULL: every slot holds a volume already.
	full, fullToken, instance := scopedService(t, provider.TrustUntrusted, refScopedCache(), &fakeAuthority{},
		newRefStore(map[string]string{defaultKey: "g-main"}))
	full.SetAuthorityReader(plane)

	session := full.sessionOf(instance)
	session.mu.Lock()
	for i := range session.slots {
		session.slots[i] = &cacheAttachment{}
	}
	session.mu.Unlock()

	if got := stickyAttach(t, full, fullToken, "31"); got.Code != http.StatusConflict {
		t.Fatalf("attach to a full set = %d: %s; want refused", got.Code, got.Body.String())
	}

	if len(plane.hints) != 0 {
		t.Fatalf("an attach to a full set asked the plane about runs %v", plane.hints)
	}

	// ENDED, which says so before it says the set is full, as it always has.
	session.mu.Lock()
	session.closed = true
	session.mu.Unlock()

	if got := stickyAttach(t, full, fullToken, "31"); got.Code != http.StatusGone {
		t.Fatalf("attach to an ended session = %d: %s; want gone", got.Code, got.Body.String())
	}

	if len(plane.hints) != 0 {
		t.Fatalf("an attach to an ended session asked the plane about runs %v", plane.hints)
	}
}

// AN ACTIONS CACHE CALL STILL WAITS FOR THE BINDING when the run it names cannot prove the
// job (#1720): only a sticky read takes that answer as it stands, since a save to a branch's
// own scope needs the bound answer the wait brings.
func TestAnActionsCallNamingAnUnprovableRunStillWaits(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31, boundAfter: 4}
		service, session := defaultBranchActions(t, nil, &fakeCacheStore{})
		service.SetAuthorityReader(plane)

		start := time.Now()
		keys, disposition := service.actionsKeysForCall(t.Context(), session, authorityCall{runHint: 99})

		if waited := time.Since(start); waited == 0 || waited >= actionsBindingWait {
			t.Fatalf("the call waited %v; want the polls until the job was bound", waited)
		}

		if disposition != "" || keys.read == nil {
			t.Fatalf("the call was %q; want served from the bound answer", disposition)
		}
	})
}

// THE HINT IS A POSITIVE DECIMAL OR NOTHING.
func TestAStickyRunHintIsAPositiveDecimalOrNothing(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]int64{
		"31": 31, "9007199254740991": 9007199254740991, "": 0, "0": 0, "031": 0, "-1": 0, "+1": 0,
		"3 1": 0, "abc": 0, "12345678901234567": 0, "99999999999999999999": 0,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/volumes", nil)
		req.Header.Set("X-Billet-Run", value)

		if got := requestRunHint(req); got != want {
			t.Errorf("requestRunHint(%q) = %d; want %d", value, got, want)
		}
	}
}
