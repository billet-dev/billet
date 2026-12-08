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

// A STICKY ATTACH NAMING ANOTHER RUN IS ANSWERED FROM THE BINDING (#1720): the plane answers
// nothing for a run that is not this lease's runner's (nodeplane's
// TestAnUnboundLeaseIsAnsweredForReadsFromTheRunItNames: nothing of it is read), so the
// attach waits for the job's binding and reads the ref that proves, never the named run's.
func TestAStickyAttachNamingAnotherRunIsAnsweredFromTheBinding(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		plane := &hintedPlane{run: 31, boundAfter: 4}
		storage := newRefStore(map[string]string{defaultKey: "g-main", refKey(pr7Ref): "g-pr7",
			refKey(pr8Ref): "g-pr8"})
		service, token, _ := scopedService(t, provider.TrustUntrusted, refScopedCache(), &fakeAuthority{}, storage)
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
}

// A REFUSED ATTACH NEVER WAITS FOR THE BINDING: sticky disks off for the job are refused
// before the plane is asked anything.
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

		if got := stickyRunHint(req); got != want {
			t.Errorf("stickyRunHint(%q) = %d; want %d", value, got, want)
		}
	}
}
