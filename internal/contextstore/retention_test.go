package contextstore_test

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/contextstore"
)

// rule is one lifecycle rule's XML, with the store's default prefix written where it says.
func rule(body string) string {
	return "<Rule><ID>r</ID>" + body + "</Rule>"
}

const expire = "<NoncurrentVersionExpiration><NoncurrentDays>7</NoncurrentDays></NoncurrentVersionExpiration>"

// A CONTEXT BUCKET SAYS WHAT A DELETED VERSION LEAVES (#1185): never versioned keeps
// nothing; versioned, enabled or suspended, keeps the noncurrent version unless an enabled
// rule expires every one under the store's prefix; anything but S3's own answer, read
// whole, is could-not-tell, never a bucket that keeps nothing. The answers' shapes are those
// measured against S3 by TestTheRealContextBucketSaysWhatItKeeps.
func TestAContextBucketSaysWhatADeletedVersionLeaves(t *testing.T) {
	t.Parallel()

	const enabled = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
		`<Status>Enabled</Status></VersioningConfiguration>`

	for name, c := range map[string]struct {
		versioning string
		lifecycle  string // empty: S3's NoSuchLifecycleConfiguration
		want       contextstore.Retention
		refused    string // an error naming this, where the bucket could not be read
	}{
		"never versioned": {versioning: `<VersioningConfiguration ` +
			`xmlns="http://s3.amazonaws.com/doc/2006-03-01/"/>`, want: contextstore.Retention{}},
		"enabled, no lifecycle": {versioning: enabled,
			want: contextstore.Retention{Versioning: contextstore.VersioningEnabled}},
		"suspended, no lifecycle": {versioning: "<VersioningConfiguration><Status>Suspended</Status>" +
			"</VersioningConfiguration>", want: contextstore.Retention{Versioning: contextstore.VersioningSuspended}},
		"a rule over the whole bucket": {versioning: enabled,
			lifecycle: rule("<Filter></Filter><Status>Enabled</Status>" + expire),
			want:      contextstore.Retention{Versioning: contextstore.VersioningEnabled, Expired: true}},
		"a rule over the store's prefix": {versioning: enabled,
			lifecycle: rule("<Filter><Prefix>billet-browser-contexts/</Prefix></Filter><Status>Enabled</Status>" +
				expire),
			want: contextstore.Retention{Versioning: contextstore.VersioningEnabled, Expired: true}},
		"an older rule's prefix over it": {versioning: enabled,
			lifecycle: rule("<Prefix>billet-</Prefix><Status>Enabled</Status>" + expire),
			want:      contextstore.Retention{Versioning: contextstore.VersioningEnabled, Expired: true}},
		"a rule over another prefix": {versioning: enabled,
			lifecycle: rule("<Filter><Prefix>other/</Prefix></Filter><Status>Enabled</Status>" + expire),
			want:      contextstore.Retention{Versioning: contextstore.VersioningEnabled}},
		"a disabled rule": {versioning: enabled,
			lifecycle: rule("<Filter></Filter><Status>Disabled</Status>" + expire),
			want:      contextstore.Retention{Versioning: contextstore.VersioningEnabled}},
		"a rule of tags": {versioning: enabled,
			lifecycle: rule("<Filter><Tag><Key>k</Key><Value>v</Value></Tag></Filter><Status>Enabled</Status>" +
				expire),
			want: contextstore.Retention{Versioning: contextstore.VersioningEnabled}},
		"a rule of a prefix and a size": {versioning: enabled,
			lifecycle: rule("<Filter><And><Prefix>billet-browser-contexts/</Prefix><ObjectSizeGreaterThan>1" +
				"</ObjectSizeGreaterThan></And></Filter><Status>Enabled</Status>" + expire),
			want: contextstore.Retention{Versioning: contextstore.VersioningEnabled}},
		"a rule that keeps newer versions": {versioning: enabled,
			lifecycle: rule("<Filter></Filter><Status>Enabled</Status><NoncurrentVersionExpiration>" +
				"<NoncurrentDays>7</NoncurrentDays><NewerNoncurrentVersions>1</NewerNoncurrentVersions>" +
				"</NoncurrentVersionExpiration>"),
			want: contextstore.Retention{Versioning: contextstore.VersioningEnabled}},
		"a rule that expires only current objects": {versioning: enabled,
			lifecycle: rule("<Filter></Filter><Status>Enabled</Status><Expiration><Days>7</Days></Expiration>"),
			want:      contextstore.Retention{Versioning: contextstore.VersioningEnabled}},
		"a versioning no one knows": {versioning: "<VersioningConfiguration><Status>Paused</Status>" +
			"</VersioningConfiguration>", refused: "none billet knows"},
		"a versioning that is not XML": {versioning: "{}", refused: "not one billet can read"},
		"versioning refused":           {versioning: "403", refused: "AccessDenied"},
		"lifecycle refused":            {versioning: enabled, lifecycle: "403", refused: "AccessDenied"},
		"a lifecycle that is not XML":  {versioning: enabled, lifecycle: "{", refused: "not one billet can read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeS3{objects: map[string][]byte{}}
			f.answer = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || r.URL.Path != "/billet-contexts" ||
					!strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
					http.Error(w, "not a signed read of the bucket's configuration", http.StatusBadRequest)

					return true
				}

				var answer string

				switch r.URL.RawQuery {
				case "versioning":
					answer = c.versioning
				case "lifecycle":
					if c.lifecycle == "" {
						writeError(w, http.StatusNotFound, "NoSuchLifecycleConfiguration")

						return true
					}

					answer = "<LifecycleConfiguration>" + c.lifecycle + "</LifecycleConfiguration>"
					if c.lifecycle == "403" || c.lifecycle == "{" {
						answer = c.lifecycle
					}
				default:
					http.Error(w, "an unknown subresource", http.StatusBadRequest)

					return true
				}

				if answer == "403" {
					writeError(w, http.StatusForbidden, "AccessDenied")

					return true
				}

				if _, err := w.Write([]byte(answer)); err != nil {
					t.Errorf("answer the store: %v", err)
				}

				return true
			}

			got, err := newS3(t, f).Retention(t.Context())

			switch {
			case c.refused != "":
				if err == nil || !strings.Contains(err.Error(), c.refused) {
					t.Errorf("Retention answered %+v, %v, want an error naming %q", got, err, c.refused)
				}
			case err != nil:
				t.Errorf("Retention: %v", err)
			case got != c.want:
				t.Errorf("Retention answered %+v, want %+v", got, c.want)
			}
		})
	}
}

// A LIFECYCLE THAT IS NOT S3'S OWN ABSENCE IS NOT ABSENT: a 404 of another code is
// could-not-tell, never a bucket with no rule.
func TestOnlyS3sOwnCodeIsNoLifecycle(t *testing.T) {
	t.Parallel()

	f := &fakeS3{objects: map[string][]byte{}}
	f.answer = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.RawQuery == "versioning" {
			if _, err := w.Write([]byte("<VersioningConfiguration><Status>Enabled</Status>" +
				"</VersioningConfiguration>")); err != nil {
				t.Errorf("answer the store: %v", err)
			}

			return true
		}

		writeError(w, http.StatusNotFound, "NoSuchBucket")

		return true
	}

	if got, err := newS3(t, f).Retention(t.Context()); err == nil {
		t.Errorf("a lifecycle answered NoSuchBucket read as %+v", got)
	}
}

// A BUCKET KEEPS A DELETED VERSION'S OBJECT whenever it was ever versioned, a suspended one
// too, unless its noncurrent versions expire.
func TestWhatABucketKeeps(t *testing.T) {
	t.Parallel()

	for r, want := range map[contextstore.Retention]bool{
		{}: false,
		{Versioning: contextstore.VersioningEnabled}:                  true,
		{Versioning: contextstore.VersioningSuspended}:                true,
		{Versioning: contextstore.VersioningEnabled, Expired: true}:   false,
		{Versioning: contextstore.VersioningSuspended, Expired: true}: false,
	} {
		if got := r.Kept(); got != want {
			t.Errorf("%+v keeps %v, want %v", r, got, want)
		}
	}
}

// THE REAL BUCKET'S ANSWERS (#1185), against a bucket an operator configured as
// BILLET_CONTEXT_RETENTION_WANT says: never, Enabled, Suspended, Enabled+expired or
// Suspended+expired. Skipped without it; it reads two configurations and writes nothing.
func TestTheRealContextBucketSaysWhatItKeeps(t *testing.T) {
	bucket := os.Getenv("BILLET_CONTEXT_RETENTION_BUCKET")
	region := os.Getenv("BILLET_CONTEXT_RETENTION_REGION")
	want := os.Getenv("BILLET_CONTEXT_RETENTION_WANT")

	if bucket == "" || region == "" || want == "" {
		t.Skip("set BILLET_CONTEXT_RETENTION_BUCKET, _REGION and _WANT")
	}

	s, err := contextstore.NewS3(config.ObjectStoreS3{Bucket: bucket, Region: region}, awscreds.Default())
	if err != nil {
		t.Fatalf("new: %v", err)
	}

	got, err := s.Retention(t.Context())
	if err != nil {
		t.Fatalf("Retention: %v", err)
	}

	said := got.Versioning
	if said == "" {
		said = "never"
	}

	if got.Expired {
		said += "+expired"
	}

	if said != want {
		t.Errorf("the bucket says %s (kept %v), want %s", said, got.Kept(), want)
	}

	t.Logf("the bucket says %s, kept %v", said, got.Kept())
}
