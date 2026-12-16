package contextstore

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/awss3"
	"github.com/billet-dev/billet/internal/awssig"
)

// The bucket's two configurations the store reads to say whether a deleted version's object
// stays behind (#1185), on the bucket itself rather than its objects, which
// internal/awspolicy grants in a statement of their own.
const (
	IAMS3GetBucketVersioning       = "s3:GetBucketVersioning"
	IAMS3GetLifecycleConfiguration = "s3:GetLifecycleConfiguration"
)

// BucketIAMActions are the bucket-level permissions the store's retention read needs.
func BucketIAMActions() []string {
	return []string{IAMS3GetBucketVersioning, IAMS3GetLifecycleConfiguration}
}

// codeNoSuchLifecycleConfiguration is S3's answer for a bucket with no lifecycle
// configuration at all: a refusal, never an empty configuration.
const codeNoSuchLifecycleConfiguration = "NoSuchLifecycleConfiguration"

// maxBucketConfiguration bounds what one configuration's answer is read to: a lifecycle
// configuration holds at most 1,000 rules.
const maxBucketConfiguration = 4 << 20

// The bucket's versioning, as GetBucketVersioning's Status says it: absent on a bucket
// that was never versioned.
const (
	VersioningNever     = ""
	VersioningEnabled   = "Enabled"
	VersioningSuspended = "Suspended"
)

// Retention is what the store's bucket keeps of a version's object once billet deletes it.
type Retention struct {
	// Versioning is the bucket's versioning: VersioningNever, VersioningEnabled or
	// VersioningSuspended.
	Versioning string
	// Expired is whether an enabled lifecycle rule expires every noncurrent version under
	// the store's prefix.
	Expired bool
	// Scope is the keys judged: the deployment's own, or every deployment's under the prefix.
	Scope string
}

// Kept is whether a deleted version's object may stay in the bucket for good: a bucket that
// was ever versioned keeps the noncurrent version a delete leaves (a suspended one, those
// written while it was enabled), unless a lifecycle rule expires them.
func (r Retention) Kept() bool { return r.Versioning != VersioningNever && !r.Expired }

// Retention reads the bucket's versioning and lifecycle configurations, and answers what
// it keeps of a deleted version's object: deployment's, where it is named, and otherwise
// every deployment's under the store's prefix, which only a rule over the whole prefix
// expires. Any answer but S3's own, read whole, is an error, never a bucket that keeps
// nothing.
func (s S3) Retention(ctx context.Context, deployment string) (Retention, error) {
	scope := s.cfg.Prefix + "/"
	if deployment != "" {
		if !idShape.MatchString(deployment) {
			return Retention{}, errors.New("contextstore: the deployment is not an id a key is made of")
		}

		scope += deployment + "/browser-contexts/"
	}

	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()

	var versioning struct {
		XMLName xml.Name `xml:"VersioningConfiguration"`
		Status  *string  `xml:"Status"`
	}

	if _, err := s.bucketConfiguration(ctx, "versioning", &versioning); err != nil {
		return Retention{}, err
	}

	r := Retention{Scope: scope}

	if versioning.Status != nil {
		switch *versioning.Status {
		case VersioningEnabled, VersioningSuspended:
			r.Versioning = *versioning.Status
		default:
			// WHAT S3 WROTE IS NOT QUOTED: it is remote text, of any length.
			return Retention{}, errors.New("contextstore: the bucket's versioning is none billet knows")
		}
	}

	if r.Versioning == VersioningNever {
		return r, nil
	}

	var lifecycle lifecycleConfiguration

	found, err := s.bucketConfiguration(ctx, "lifecycle", &lifecycle)
	if err != nil {
		return Retention{}, err
	}

	r.Expired = found && lifecycle.expiresNoncurrent(scope)

	return r, nil
}

// lifecycleConfiguration is the part of a bucket's lifecycle configuration that says
// whether its noncurrent versions expire.
type lifecycleConfiguration struct {
	XMLName xml.Name        `xml:"LifecycleConfiguration"`
	Rules   []lifecycleRule `xml:"Rule"`
}

// lifecycleRule is one rule, its filter in either of the forms S3 answers with: Filter, or
// the older Prefix in its place. What a filter or an expiry holds beyond what billet reads is
// kept as unknown, so a rule billet cannot read whole never counts.
type lifecycleRule struct {
	Status string  `xml:"Status"`
	Prefix *string `xml:"Prefix"`
	Filter *struct {
		Prefix  *string     `xml:"Prefix"`
		Unknown []xmlUnread `xml:",any"`
	} `xml:"Filter"`
	NoncurrentVersionExpiration *struct {
		NoncurrentDays          *string     `xml:"NoncurrentDays"`
		NewerNoncurrentVersions *string     `xml:"NewerNoncurrentVersions"`
		Unknown                 []xmlUnread `xml:",any"`
	} `xml:"NoncurrentVersionExpiration"`
}

// xmlUnread is an element billet does not read, by its name alone.
type xmlUnread struct {
	XMLName xml.Name
}

// expiresNoncurrent is whether one enabled rule expires every noncurrent version under
// scope: a filter of a prefix of it alone, or none, and a positive number of days with no
// count of versions kept. A filter holding anything else (a tag, a size, an And of them, or
// what billet does not know) limits which objects a rule reaches, so it covers less than
// every one; a count of newer versions kept keeps a version billet writes once and deletes,
// since it is never followed by a newer one (NewerNoncurrentVersions, read from S3's API
// reference on 2026-12-16, not measured: a lifecycle runs once a day and its expiry was not
// waited for). A rule with both a Filter and the older Prefix is none S3 writes, and counts
// for nothing.
func (c lifecycleConfiguration) expiresNoncurrent(scope string) bool {
	for _, rule := range c.Rules {
		e := rule.NoncurrentVersionExpiration
		if rule.Status != "Enabled" || e == nil || e.NoncurrentDays == nil || e.NewerNoncurrentVersions != nil ||
			len(e.Unknown) != 0 {
			continue
		}

		if days, err := strconv.Atoi(*e.NoncurrentDays); err != nil || days < 1 {
			continue
		}

		reaches := ""

		switch f := rule.Filter; {
		case f != nil && (len(f.Unknown) != 0 || rule.Prefix != nil):
			continue
		case f != nil && f.Prefix != nil:
			reaches = *f.Prefix
		case f == nil && rule.Prefix != nil:
			reaches = *rule.Prefix
		}

		if strings.HasPrefix(scope, reaches) {
			return true
		}
	}

	return false
}

// bucketConfiguration reads one of the bucket's configurations into into, answering
// whether the bucket has one: only a lifecycle may be absent, and only on S3's own code
// for it.
func (s S3) bucketConfiguration(ctx context.Context, subresource string, into any) (bool, error) {
	base, err := url.Parse(s.base)
	if err != nil {
		return false, errors.New("contextstore: the store does not resolve to a url billet can dial")
	}

	// THE BUCKET ITSELF: its root, with the configuration a subresource of no value.
	if base.Path != "/" {
		base.Path = strings.TrimSuffix(base.Path, "/")
	}

	base.RawQuery = subresource

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), http.NoBody)
	if err != nil {
		return false, fmt.Errorf("contextstore: build the %s request: %w", subresource, err)
	}

	credentials, err := s.creds.Credentials(ctx)
	if err != nil {
		return false, fmt.Errorf("contextstore: resolve AWS credentials: %w", err)
	}

	if err := awssig.SignHashed(req, awssig.SHA256Hex(nil), credentials, s.cfg.Region, "s3", s.now()); err != nil {
		return false, err
	}

	response, err := s.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("contextstore: ask the bucket's %s: %w", subresource, err)
	}

	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		refusal := awss3.ReadRefusal(response)
		if subresource == "lifecycle" && response.StatusCode == http.StatusNotFound &&
			refusal.Code == codeNoSuchLifecycleConfiguration {
			return false, nil
		}

		return false, s.refusalError("GET ?"+subresource, s.cfg.Bucket, refusal, response)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxBucketConfiguration+1))
	if err != nil {
		return false, fmt.Errorf("contextstore: read the bucket's %s: %w", subresource, err)
	}

	if len(body) > maxBucketConfiguration {
		return false, fmt.Errorf("contextstore: the bucket's %s is longer than %d bytes", subresource,
			maxBucketConfiguration)
	}

	// WHAT S3 WROTE IS NOT QUOTED: the decoder's error names its elements.
	if err := xml.Unmarshal(body, into); err != nil {
		return false, fmt.Errorf("contextstore: the bucket's %s is not one billet can read", subresource)
	}

	return true, nil
}
