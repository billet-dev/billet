package awssts

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A ROLE'S CREDENTIAL IS ASKED FOR ONCE AND KEPT until a margin before it expires, then asked
// for again; a refusal is answered as it is, never with the credential it had.
func TestARolesCredentialIsKeptUntilItsMargin(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32

	refuse := atomic.Bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)

		if refuse.Load() {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<ErrorResponse><Error><Code>AccessDenied</Code></Error></ErrorResponse>`)) //nolint:errcheck // the refusal is the assertion

			return
		}

		_, _ = w.Write([]byte(assumeOK)) //nolint:errcheck // the credential read is the assertion
	}))
	t.Cleanup(srv.Close)

	role, err := client(srv).Role("arn:aws:iam::123456789012:role/b", "billet-image-builder", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	expires := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
	role.now = func() time.Time { return expires.Add(-time.Hour) }

	for range 3 {
		creds, err := role.Credentials(t.Context())
		if err != nil || creds.AccessKeyID != "ASIAEXAMPLEEXAMPLE12" || creds.SecretAccessKey != assumedSecret {
			t.Fatalf("the role's credential: %v", err)
		}
	}

	if n := asked.Load(); n != 1 {
		t.Errorf("the role was assumed %d times for three asks an hour from its expiry, want once", n)
	}

	// WITHIN THE MARGIN, ASKED AGAIN; refused, the refusal answered.
	role.now = func() time.Time { return expires.Add(-roleRefreshMargin) }
	refuse.Store(true)

	if _, err := role.Credentials(t.Context()); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("a refused refresh: %v, want its refusal", err)
	}

	if n := asked.Load(); n != 2 {
		t.Errorf("the role was assumed %d times, want once more within its margin", n)
	}
}

// A ROLE'S SOURCE NAMES ITS ROLE AND SESSION, AND A DURATION STS TAKES.
func TestARolesSourceIsRefusedWhatSTSWouldRefuse(t *testing.T) {
	t.Parallel()

	c := New("us-west-2", "", nil, nil)

	for _, tc := range []struct {
		role, session string
		d             time.Duration
	}{
		{"", "s", time.Hour},
		{"arn:aws:iam::123456789012:role/b", "", time.Hour},
		{"arn:aws:iam::123456789012:role/b", "s", 14 * time.Minute},
		{"arn:aws:iam::123456789012:role/b", "s", 13 * time.Hour},
	} {
		if _, err := c.Role(tc.role, tc.session, tc.d); err == nil {
			t.Errorf("Role(%q, %q, %s) was taken", tc.role, tc.session, tc.d)
		}
	}
}
