package awssts

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// A ROLE'S SOURCE IS ASKED FOR WITH ITS SESSION AND ITS DURATION, a refreshed credential replaces
// the cached one, an answer with no expiry is refused, and a refusal is asked again by the next.
func TestARolesSourceAsksAsItIsAndReplacesWhatItHolds(t *testing.T) {
	t.Parallel()

	var (
		forms []url.Values
		body  atomic.Value
	)

	body.Store(assumeOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		form, err := url.ParseQuery(string(raw))
		if err != nil {
			t.Error(err)
		}

		forms = append(forms, form)

		_, _ = w.Write([]byte(body.Load().(string))) //nolint:errcheck,forcetypeassert // the read is the assertion
	}))
	t.Cleanup(srv.Close)

	role, err := client(srv).Role("arn:aws:iam::123456789012:role/b", "billet-image-builder", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	expires := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
	role.now = func() time.Time { return expires.Add(-time.Hour) }

	if _, err := role.Credentials(t.Context()); err != nil {
		t.Fatal(err)
	}

	if f := forms[0]; f.Get("RoleArn") != "arn:aws:iam::123456789012:role/b" ||
		f.Get("RoleSessionName") != "billet-image-builder" || f.Get("DurationSeconds") != "3600" {
		t.Errorf("the role was asked %v", f)
	}

	// A REFRESH REPLACES WHAT IT HELD.
	body.Store(strings.Replace(strings.Replace(assumeOK, "ASIAEXAMPLEEXAMPLE12", "ASIAREFRESHEDEXAMPL1", 1),
		"2026-11-30T04:00:00Z", "2026-11-30T06:00:00Z", 1))
	role.now = func() time.Time { return expires.Add(-time.Minute) }

	if creds, err := role.Credentials(t.Context()); err != nil || creds.AccessKeyID != "ASIAREFRESHEDEXAMPL1" {
		t.Errorf("a refresh answered %v %v, want the new credential", creds.AccessKeyID, err)
	}

	// THE NEW ONE IS KEPT, an hour and more from its own expiry.
	asked := len(forms)

	if creds, err := role.Credentials(t.Context()); err != nil || creds.AccessKeyID != "ASIAREFRESHEDEXAMPL1" ||
		len(forms) != asked {
		t.Errorf("after a refresh: %v %v and %d more asks, want the new credential kept", creds.AccessKeyID, err,
			len(forms)-asked)
	}

	// AN ANSWER WITH NO EXPIRY IS REFUSED (STS's own read refuses it), and asked again by the next.
	fresh, err := client(srv).Role("arn:aws:iam::123456789012:role/b", "billet-image-builder", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	body.Store(strings.Replace(assumeOK, "<Expiration>2026-11-30T04:00:00Z</Expiration>", "", 1))

	before := len(forms)

	for range 2 {
		if _, err := fresh.Credentials(t.Context()); err == nil {
			t.Error("a credential with no expiry was answered")
		}
	}

	if len(forms) != before+2 {
		t.Errorf("a refused source was asked %d times for two callers, want two", len(forms)-before)
	}
}

// A ROLE'S SOURCE NEVER RENDERS ITS CREDENTIAL, by any verb or a log.
func TestARolesSourceRedactsItsCredential(t *testing.T) {
	t.Parallel()

	srv, _ := stsServer(t, http.StatusOK, assumeOK)

	role, err := client(srv).Role("arn:aws:iam::123456789012:role/b", "billet-image-builder", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	role.now = func() time.Time { return time.Date(2026, 11, 30, 3, 0, 0, 0, time.UTC) }

	if _, err := role.Credentials(t.Context()); err != nil {
		t.Fatal(err)
	}

	var logged strings.Builder

	slog.New(slog.NewTextHandler(&logged, nil)).Info("role", "source", role)

	var jsonLogged strings.Builder

	slog.New(slog.NewJSONHandler(&jsonLogged, nil)).Info("role", "source", role)

	marshalled, err := json.Marshal(role)
	if err != nil {
		t.Fatal(err)
	}

	// EVERY VERB, those a Stringer does not answer among them, which print a struct's fields.
	for _, rendered := range []string{role.String(), fmt.Sprintf("%v %+v %#v %s %q", role, role, role, role, role),
		fmt.Sprintf("%d %+d %x %t %T", role, role, role, role, role), fmt.Sprintf("%v", struct{ R *Role }{role}),
		logged.String(), jsonLogged.String(), string(marshalled)} {
		if strings.Contains(rendered, assumedSecret) || strings.Contains(rendered, assumedToken) {
			t.Errorf("the source rendered its credential: %s", rendered)
		}
	}
}
