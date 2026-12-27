package imagesource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// MaxBundleBytes bounds a signature bundle.
//
// A real one is around ten kilobytes -- certificate, signature, and a transparency
// log entry. The bound is generous against that and exists for the same reason the
// manifest's does: it is fetched over the network before anything about the far end
// has been proven, and an unbounded read of an untrusted stream is how a fetch
// becomes a memory exhaustion.
const MaxBundleBytes = 512 << 10

// MaxChannelBytes bounds the first-party release pointer.
const MaxChannelBytes = 4 << 10

const (
	channelSchema       = 1
	channelPairAttempts = 2
	maxChannelLifetime  = 10 * 24 * time.Hour
	channelClockSkew    = 5 * time.Minute
)

// ErrNotFound is returned when the source has no such artifact.
//
// DISTINGUISHED FROM EVERY OTHER FAILURE because the callers act on it
// differently: a deployment that has never published an image is a normal state
// with an instruction attached, while a network failure is a retry.
var ErrNotFound = errors.New("imagesource: no such artifact at this source")

// ErrTransfer is a download that failed in its transfer: the source could not be reached,
// answered with a server's failure, or the connection ended before the last byte (#1577).
// The one failure a download is asked again for: a digest or a length that does not match
// is the bytes being wrong, and asking again fetches the same wrong bytes.
var ErrTransfer = errors.New("imagesource: the transfer failed")

// ErrUnavailable is a small document the source could not serve at any try: it could not be
// reached, its answer broke off, or it answered 5xx or 429. Never what an answer said, so it may
// be worth asking for again later.
var ErrUnavailable = errors.New("imagesource: the source could not serve it")

// errForbidden is a source answering 403, which an S3 bucket the reader may not
// list, or CloudFront in front of one, answers for a key that is not there: on
// an operator's own source it is as good as a 404 for falling back, and on
// billet's own it is a refusal like any other.
var errForbidden = errors.New("imagesource: the source refused the request")

// misspelledMachines are names a channel's architectures must never carry, since
// they are some other vocabulary's (billet's, Go's) for a machine `uname -m` spells
// otherwise, and a reader would take each for a machine the release leaves out.
var misspelledMachines = []string{"x64", "arm64", "amd64"}

// unameMachine is the shape of a `uname -m` name, lowercase as uname prints it, so
// a channel list in another case (ARM64) is refused with the other spellings.
var unameMachine = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// ErrNoImageForMachine is the signed channel saying its current release carries no
// image for this machine: final until the channel moves, unlike a manifest that
// could not be fetched, which says nothing about whether one exists.
var ErrNoImageForMachine = errors.New("imagesource: the channel's current release carries no image for this machine")

// Client fetches artifacts from a source and proves they are what was
// published before letting anything else see them.
type Client struct {
	// HTTP is the transport. Nil means a bounded default.
	HTTP *http.Client

	// Source is where artifacts are fetched from.
	Source Source

	// Machine is the machine whose image is fetched, as `uname -m` spells it;
	// empty is x86_64, which every release carries as ManifestName.
	Machine string

	// Stall is how long a download's body may give no byte before its transfer has
	// failed; zero is DefaultDownloadStall.
	Stall time.Duration

	verifyChannel func([]byte, []byte, Policy) error

	// backoff is the wait before a small document's second try, doubling after it; zero is getBackoff.
	backoff time.Duration
	// attempt bounds one try at a small document, its body included; zero is getBound.
	attempt time.Duration
	// waiting, when set, is told a failed fetch has begun its wait to try again, so a test can cancel it
	// there.
	waiting func()

	// channelArchitectures is what the resolved channel pointer said its release
	// carries, and channelSaid whether it said: a pointer published before the
	// member existed says nothing, which is not the same as an empty list.
	channelArchitectures []string
	channelSaid          bool
}

// DefaultDownloadStall is how long a download's body may give no byte before its
// transfer has failed (#1577): a connection that stops delivering without ending would
// otherwise hold a pull for its whole budget rather than being asked again.
const DefaultDownloadStall = 2 * time.Minute

// errStalled is a download whose body gave no byte for its stall.
var errStalled = errors.New("the body gave no byte for its stall")

// stall is c.Stall, with zero read as DefaultDownloadStall.
func (c *Client) stall() time.Duration {
	if c.Stall <= 0 {
		return DefaultDownloadStall
	}

	return c.Stall
}

// machine is c.Machine, with empty read as the x86_64 every release carries.
func (c *Client) machine() string {
	if c.Machine == "" {
		return manifestMachine
	}

	return c.Machine
}

// defaultHTTP is used when a caller supplies none.
//
// NO CLIENT-LEVEL TIMEOUT, DELIBERATELY. http.Client.Timeout covers the whole
// exchange INCLUDING the body read, so a value large enough for four hundred
// megabytes on a slow link is far too large to bound a manifest fetch, and a
// value sized for the manifest would sever every image download partway. The
// bound belongs on the context, which each caller sets to suit what it is
// fetching. What is bounded here is establishing the connection, which is the
// part that hangs when a host is blackholed.
func defaultHTTP() *http.Client {
	return &http.Client{
		// A REDIRECT MUST NOT DOWNGRADE THE TRANSPORT. Go's default client happily
		// follows https to http, so a source verified as https at configuration
		// time can be moved onto plaintext by whoever answers the first request --
		// and the whole reason ParseSource insists on https is that plaintext lets
		// somebody pin a node to an older-but-genuine manifest indefinitely, which
		// passes every digest check and walks the fleet into github's thirty-day
		// expiry.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("imagesource: stopped after 10 redirects")
			}

			if req.URL.Scheme != "https" {
				return fmt.Errorf("imagesource: %s redirected to %s, which is not https",
					via[len(via)-1].URL.Host, req.URL.Scheme)
			}

			return nil
		},
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			ExpectContinueTimeout: 5 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}
}

// WithoutSignedQuery removes the query string, fragment and userinfo from the URL
// a failed request names, keeping its scheme, host and path.
//
// A RELEASE ASSET REDIRECTS TO A PRE-SIGNED URL, and http.Client reports the URL
// it was fetching when it failed, not the one it was asked for. On 2026-09-25 a
// TLS timeout on that hop put a SAS signature and a JWT into a rollout refusal,
// which `billet rollout status` printed and the journal kept (#253).
func WithoutSignedQuery(err error) error {
	failed, ok := errors.AsType[*neturl.Error](err)
	if !ok {
		return err
	}

	u, parseErr := neturl.Parse(failed.URL)
	if parseErr != nil {
		return &neturl.Error{Op: failed.Op, URL: "(unparsable URL withheld)", Err: failed.Err}
	}

	if u.RawQuery == "" && u.Fragment == "" && u.User == nil {
		return err
	}

	u.RawQuery, u.Fragment, u.User = "", "", nil

	return &neturl.Error{Op: failed.Op, URL: u.String(), Err: failed.Err}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}

	return defaultHTTP()
}

// Resolve discovers the immutable dated release behind the default channel.
// Custom and already-resolved sources are unchanged.
func (c *Client) Resolve(ctx context.Context) error {
	if c.Source.channelURL == "" {
		return nil
	}

	policy := Policy{}
	var err error

	if c.Source.channelPolicy != nil {
		policy = *c.Source.channelPolicy
	} else {
		policy, err = PolicyFor(c.Source, "", "", false)
		if err != nil {
			return err
		}
	}

	var body []byte
	verify := VerifySignature

	if c.verifyChannel != nil {
		verify = c.verifyChannel
	}

	// refused is what the pair before this one failed its verification on.
	var refused error

	for attempt := 1; attempt <= channelPairAttempts; attempt++ {
		body, err = c.get(ctx, c.Source.channelURL, MaxChannelBytes)
		if err != nil {
			if refused != nil {
				return unauthentic(refused, err)
			}

			return fmt.Errorf("imagesource: could not discover the current guest image: %w", err)
		}

		var signature []byte

		if policy.Required {
			signature, err = c.get(ctx, c.Source.channelBundleURL, MaxBundleBytes)
			if err != nil {
				if refused != nil {
					return unauthentic(refused, err)
				}

				return fmt.Errorf("imagesource: could not authenticate the guest-image channel: %w", err)
			}
		}
		if err = verify(body, signature, policy); err == nil {
			break
		}
		if attempt == channelPairAttempts {
			return fmt.Errorf("imagesource: the guest-image channel is not authentic: %w", err)
		}

		refused = err
	}

	channel, err := ParseChannel(body, time.Now())
	if err != nil {
		return err
	}

	return c.adoptChannel(channel.Tag, channel.Architectures)
}

// unauthentic is a channel whose pair failed its verification and could not be read again. Only the
// refusal is wrapped: ErrUnavailable here would have it asked for later as if nothing had answered.
func unauthentic(refused, again error) error {
	return fmt.Errorf("imagesource: the guest-image channel is not authentic: %w (and asked for again: %s)",
		refused, again.Error())
}

// Channel is what a guest channel pointer names.
type Channel struct {
	Tag string
	// Architectures is nil for a pointer that says nothing of them.
	Architectures *[]string
}

// ParseChannel reads a channel pointer whose signature was already proved, and refuses
// one a reader cannot take at now: everything but its list of architectures, which
// CheckChannelArchitectures judges. It is exported for what writes a pointer, which a test
// holds to it, because a pointer every reader refuses stops every node of every machine.
//
// ARCHITECTURES IS OPTIONAL, and schema 1 is unchanged by it (ADR-022): a
// reader before it ignores the member, and a pointer before it says nothing,
// which leaves the reader to try the manifest named for its machine.
func ParseChannel(body []byte, now time.Time) (Channel, error) {
	var channel struct {
		Schema           int       `json:"schema"`
		Tag              string    `json:"tag"`
		PublishedAt      time.Time `json:"published_at"`
		ExpiresAt        time.Time `json:"expires_at"`
		ReleaseImmutable bool      `json:"release_immutable"`
		Architectures    *[]string `json:"architectures"`
	}
	if err := json.Unmarshal(body, &channel); err != nil {
		return Channel{}, fmt.Errorf("imagesource: the guest-image channel is invalid: %w", err)
	}
	if channel.Schema != channelSchema {
		return Channel{}, fmt.Errorf("imagesource: the guest-image channel uses schema %d, want %d",
			channel.Schema, channelSchema)
	}
	if !guestReleasePattern.MatchString(channel.Tag) {
		return Channel{}, fmt.Errorf("imagesource: the guest-image channel names invalid release %q", channel.Tag)
	}
	if !channel.ReleaseImmutable {
		return Channel{}, fmt.Errorf("imagesource: the guest-image channel does not attest that release %s is immutable", channel.Tag)
	}
	if channel.PublishedAt.IsZero() || channel.ExpiresAt.IsZero() ||
		!channel.ExpiresAt.After(channel.PublishedAt) ||
		channel.ExpiresAt.Sub(channel.PublishedAt) > maxChannelLifetime {
		return Channel{}, errors.New("imagesource: the guest-image channel has an invalid validity window")
	}
	if channel.PublishedAt.After(now.Add(channelClockSkew)) {
		return Channel{}, fmt.Errorf("imagesource: the guest-image channel claims a future publication time %s",
			channel.PublishedAt.Format(time.RFC3339))
	}
	if !now.Before(channel.ExpiresAt) {
		return Channel{}, fmt.Errorf("imagesource: the guest-image channel expired at %s; refusing a replayed pointer",
			channel.ExpiresAt.Format(time.RFC3339))
	}

	return Channel{Tag: channel.Tag, Architectures: channel.Architectures}, nil
}

// adoptChannel moves the client onto the release the channel names, with the
// architectures it lists, having refused a list this reader cannot take at its
// word: nothing is adopted from a channel that is refused.
//
// A LIST THAT WOULD TELL EVERY NODE THERE IS NOTHING TO TAKE UP is refused, never
// read as a final no: one leaving out x86_64, which every release carries as
// manifest.json (an empty one among them), and one naming a machine in another
// vocabulary's spelling or a file. A well-formed `uname -m` name this reader does
// not know is let through, so a release adding a machine is not a flag day for
// readers of this one (ADR-022).
func (c *Client) adoptChannel(tag string, architectures *[]string) error {
	if architectures != nil {
		if err := CheckChannelArchitectures(*architectures); err != nil {
			return err
		}
	}

	c.Source = Source{
		BaseURL:  defaultDownloadPrefix + tag,
		official: true,
	}

	if architectures != nil {
		c.channelArchitectures, c.channelSaid = *architectures, true
	}

	return nil
}

// CheckChannelArchitectures refuses a channel's list of architectures this reader
// cannot take at its word. It is exported for what writes the list, which a test holds
// to it: a list every node refuses stops every node.
func CheckChannelArchitectures(list []string) error {
	if !slices.Contains(list, manifestMachine) || slices.ContainsFunc(list, func(m string) bool {
		return slices.Contains(misspelledMachines, m) || !unameMachine.MatchString(m)
	}) {
		return fmt.Errorf("imagesource: the guest-image channel lists architectures %v, which a "+
			"reader cannot take at its word: they are `uname -m` names and include %s", list,
			manifestMachine)
	}

	return nil
}

// Manifest fetches the index for the current release, proves it, and validates it.
//
// THE ONLY WAY A Manifest IS PRODUCED FROM THE NETWORK, and it takes a policy for
// that reason: a caller cannot obtain one without having said what would make it
// trustworthy. ParseManifest validates before returning, so no caller can hold an
// unvalidated one either — which is what lets the download path treat the digests
// and names as constrained.
//
// THE SIGNATURE IS CHECKED OVER THE BYTES THAT ARRIVED, before anything is parsed
// out of them. Verifying a re-serialised manifest would verify a document this
// program produced rather than the one that was signed, and the two can differ in
// whitespace, key order, or any field a future reader drops.
//
// THE MANIFEST NAMED FOR THIS CLIENT'S MACHINE (ADR-022). A channel that lists its
// release's architectures and leaves this one out is final (ErrNoImageForMachine).
// One that does not say, and a dated release of billet's own, leave the reader to
// try the manifest, and a failure there, a 404 included, is could-not-tell: a 404
// can be temporary or cached, and GitHub's API, which could say more, is not asked.
// An operator's own source that publishes no manifest for this machine is read
// from ManifestName instead, which Usable then judges, so a mirror publishing a
// single arm64 manifest.json keeps working.
func (c *Client) Manifest(ctx context.Context, p Policy) (*Manifest, error) {
	if err := c.Resolve(ctx); err != nil {
		return nil, err
	}

	machine := c.machine()
	if c.channelSaid && !slices.Contains(c.channelArchitectures, machine) {
		return nil, fmt.Errorf("%w: the channel lists %v for %s, and this is %s", ErrNoImageForMachine,
			c.channelArchitectures, c.Source.BaseURL, machine)
	}

	name, bundle := ManifestNamesFor(machine)

	body, err := c.get(ctx, c.Source.BaseURL+"/"+name, MaxManifestBytes)
	switch {
	case err != nil && c.Source.official && errors.Is(err, ErrNotFound):
		// BILLET'S OWN RELEASE IS IMMUTABLE AND SIGNED, so a 404 from it, which a
		// cache or a moment can produce, is never taken for what it publishes.
		return nil, fmt.Errorf("imagesource: could not tell whether %s carries an image for %s: "+
			"%s was not found, and only the channel's signed list says what a release carries: %v",
			c.Source.BaseURL, machine, name, err)
	case err != nil && !c.Source.official && name != ManifestName &&
		(errors.Is(err, ErrNotFound) || errors.Is(err, errForbidden)):
		// AN OPERATOR'S OWN SOURCE THAT HAS NONE FOR THIS MACHINE is read from
		// manifest.json, which Usable and the policy then judge; both attempts are
		// named if that fails too.
		first := err
		name, bundle = ManifestName, BundleName

		if body, err = c.get(ctx, c.Source.BaseURL+"/"+name, MaxManifestBytes); err != nil {
			// ONLY THE FALLBACK'S OWN FAILURE IS WRAPPED: a 404 before it must not
			// make a 500 after it read as absence.
			err = fmt.Errorf("%w (and before it: %s)", err, first.Error())
		}
	}

	if err != nil {
		return nil, err
	}

	var signature []byte

	if p.Required {
		signature, err = c.get(ctx, c.Source.BaseURL+"/"+bundle, MaxBundleBytes)
		if err != nil {
			switch {
			case errors.Is(err, ErrNotFound) && c.Source.official:
				return nil, fmt.Errorf("imagesource: could not tell whether %s signed %s: %s was not "+
					"found: %v", c.Source.BaseURL, name, bundle, err)
			case errors.Is(err, ErrNotFound):
				return nil, fmt.Errorf("imagesource: this source requires a signature and %s "+
					"publishes none: %w", c.Source.BaseURL, err)
			}

			return nil, err
		}
	}

	if err := VerifySignature(body, signature, p); err != nil {
		return nil, err
	}

	return ParseManifest(body)
}

// getAttempts is how many times a small document is asked for, and getBackoff the wait before the second
// try, doubling after it: releasesource's rule (#817). The guest-image channel answered one 503 on
// 2026-12-25, and a host's refresh gave up until its timer's next run a day later (#2622).
const (
	getAttempts = 3
	getBackoff  = time.Second
)

// getBound is how long one try may take, its body included: a check asks under a context with no deadline,
// and a body that stops arriving would hold it for good.
const getBound = 2 * time.Minute

// get retrieves a small document whole, bounded, trying again after a transport failure, a body that
// breaks off, a 5xx or a 429 while ctx allows. A 404, a 403 and any other answer are final.
func (c *Client) get(ctx context.Context, url string, limit int64) ([]byte, error) {
	wait := c.backoff
	if wait == 0 {
		wait = getBackoff
	}

	for attempt := 1; ; attempt++ {
		body, retry, err := c.getOnce(ctx, url, limit)
		if err == nil || !retry {
			return body, err
		}

		if attempt == getAttempts {
			return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}

		timer := time.NewTimer(wait)
		if c.waiting != nil {
			c.waiting()
		}

		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, err
		case <-timer.C:
		}

		// BOTH MAY BE READY, and a try under an ended context would lose what failed.
		if ctx.Err() != nil {
			return nil, err
		}

		wait *= 2
	}
}

// getOnce is one fetch, and whether its failure is worth another.
func (c *Client) getOnce(asked context.Context, url string, limit int64) ([]byte, bool, error) {
	bound := c.attempt
	if bound == 0 {
		bound = getBound
	}

	ctx, cancel := context.WithTimeout(asked, bound)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, false, fmt.Errorf("imagesource: could not build a request for %s: %w", url, err)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		// A REDIRECT THE CLIENT REFUSED comes with the answer that named it, and is refused as well again.
		return nil, asked.Err() == nil && resp == nil, fmt.Errorf("imagesource: could not reach %s: %w", url, WithoutSignedQuery(err))
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, false, fmt.Errorf("%w: %s", ErrNotFound, url)
	}

	if resp.StatusCode == http.StatusForbidden {
		return nil, false, fmt.Errorf("%w: %s answered %s", errForbidden, url, resp.Status)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests,
			fmt.Errorf("imagesource: %s answered %s", url, resp.Status)
	}

	// LIMIT+1 SO THAT "EXACTLY AT THE LIMIT" AND "OVER IT" ARE DISTINGUISHABLE.
	// Reading exactly limit bytes cannot tell a document that just fits from one
	// that was truncated, and silently truncating a manifest produces a parse
	// error that blames the publisher for something the reader did.
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(body)) > limit {
		return nil, false, fmt.Errorf("imagesource: %s returned more than %d bytes", url, limit)
	}

	if err != nil {
		return nil, asked.Err() == nil, fmt.Errorf("imagesource: could not read %s: %w", url, err)
	}

	return body, false, nil
}

// Download retrieves one asset into dir and returns the path it landed at.
//
// THE ORDER IS THE POINT. Bytes are streamed to a temporary name while being
// hashed, the length and digest are checked against what the manifest promised,
// and ONLY THEN does the file get the name the caller will use. A verifier that
// runs after the final rename has already published unverified bytes under a
// trusted name, and anything reading the directory concurrently — or after a
// crash between the two steps — cannot tell the difference.
//
// The alternative shape, streaming straight into the cluster and verifying
// afterwards, is worse in the same way and harder to undo: it imports unverified
// bytes into shared storage. Staging costs one disk write and makes the failure
// a deleted temporary file.
func (c *Client) Download(ctx context.Context, asset Asset, dir string) (string, error) {
	if err := c.Resolve(ctx); err != nil {
		return "", err
	}

	if err := asset.validate("asset"); err != nil {
		return "", err
	}

	url, err := c.Source.AssetURL(asset.Name)
	if err != nil {
		return "", err
	}

	// ITS OWN CONTEXT, which a body that stops giving bytes cancels as stalled.
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("imagesource: could not build a request for %s: %w", url, err)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		// A PULL THAT ENDED is not a transfer that failed, and is asked nothing again.
		if ctx.Err() != nil {
			return "", fmt.Errorf("imagesource: could not reach %s: %w", url, WithoutSignedQuery(err))
		}

		return "", fmt.Errorf("%w: could not reach %s: %w", ErrTransfer, url, WithoutSignedQuery(err))
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%w: %s", ErrNotFound, url)
	}

	// A SERVER'S FAILURE IS A TRANSFER'S, asked again; anything else it answered is its
	// verdict.
	if resp.StatusCode >= http.StatusInternalServerError {
		return "", fmt.Errorf("%w: %s answered %s", ErrTransfer, url, resp.Status)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("imagesource: %s answered %s", url, resp.Status)
	}

	tmp, err := os.CreateTemp(dir, ".billet-image-*")
	if err != nil {
		return "", fmt.Errorf("imagesource: could not stage a download in %s: %w", dir, err)
	}

	staged := tmp.Name()

	// REMOVED ON EVERY FAILURE PATH. A staged file that outlives its failure is
	// several hundred megabytes of garbage that nothing will ever collect, and
	// on a node that retries weekly it is the disk-filling kind.
	committed := false

	defer func() {
		_ = tmp.Close()

		if !committed {
			_ = os.Remove(staged)
		}
	}()

	sum := sha256.New()

	// SIZE+1 AGAIN, so a body longer than promised is an error rather than a
	// silent truncation to the promised length -- which would otherwise let a
	// publisher's digest match a prefix of something larger.
	// A READ'S FAILURE IS THE TRANSFER'S, a write's the disk's: a full staging disk is no
	// transfer to ask again.
	stall := c.stall()
	watch := time.AfterFunc(stall, func() { cancel(errStalled) })
	defer watch.Stop()

	body := &readFailure{r: io.LimitReader(resp.Body, asset.Size+1)}
	// A WRITE IS NOT THE BODY'S: the watch waits while the staging disk takes the bytes,
	// and starts again from each write, so only a body that gives nothing for stall ends.
	staging := &pausing{w: io.MultiWriter(tmp, sum), pause: func() { watch.Stop() }, resume: func() { watch.Reset(stall) }}
	written, err := io.Copy(staging, body)
	if err != nil {
		switch {
		case body.err == nil:
		case ctx.Err() != nil:
			return "", fmt.Errorf("imagesource: could not download %s: %w", asset.Name, err)
		case errors.Is(context.Cause(reqCtx), errStalled):
			return "", fmt.Errorf("%w: could not download %s: %w after %s", ErrTransfer, asset.Name, errStalled, stall)
		default:
			return "", fmt.Errorf("%w: could not download %s: %w", ErrTransfer, asset.Name, err)
		}

		return "", fmt.Errorf("imagesource: could not stage %s: %w", asset.Name, err)
	}

	if written != asset.Size {
		return "", fmt.Errorf("imagesource: %s was published as %d bytes and %d arrived; "+
			"refusing rather than importing a partial image", asset.Name, asset.Size, written)
	}

	// FSYNC BEFORE THE RENAME. The digest was computed over what passed through
	// memory; without a sync, what the rename publishes is whatever reached the
	// disk, and a crash here would leave a trusted name over a partial file that
	// nothing will check again.
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("imagesource: could not flush %s: %w", asset.Name, err)
	}

	got := hex.EncodeToString(sum.Sum(nil))
	if got != asset.SHA256 {
		return "", fmt.Errorf("imagesource: %s hashes to %s and the manifest published %s; "+
			"the bytes that arrived are not the bytes that were signed",
			asset.Name, got, asset.SHA256)
	}

	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("imagesource: could not close %s: %w", asset.Name, err)
	}

	final := filepath.Join(dir, asset.Name)

	if err := os.Rename(staged, final); err != nil {
		return "", fmt.Errorf("imagesource: could not place %s: %w", asset.Name, err)
	}

	committed = true

	return final, nil
}

// pausing is a writer that calls pause before each write and resume after it.
type pausing struct {
	w      io.Writer
	pause  func()
	resume func()
}

func (p *pausing) Write(b []byte) (int, error) {
	p.pause()
	defer p.resume()

	return p.w.Write(b)
}

// readFailure is a reader that keeps the first error its reader answered, other than the
// end of it.
type readFailure struct {
	r   io.Reader
	err error
}

func (f *readFailure) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && f.err == nil {
		f.err = err
	}

	return n, err
}

// VerifyFile checks a file on disk against a published digest.
//
// THE SIDELOAD PATH'S EQUIVALENT OF WHAT Download DOES INLINE. A file that arrived
// on a USB stick is no more trustworthy than one that arrived over http — less,
// arguably, since nothing about its journey is even in principle observable — so
// it is checked against the same manifest with the same digest before anything
// imports it.
func VerifyFile(path, want string) error {
	if !digestPattern.MatchString(want) {
		return fmt.Errorf("imagesource: %q is not a sha256 digest", want)
	}

	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("imagesource: cannot read %s: %w", path, err)
	}

	defer func() { _ = f.Close() }()

	sum := sha256.New()

	if _, err := io.Copy(sum, f); err != nil {
		return fmt.Errorf("imagesource: could not read %s: %w", path, err)
	}

	got := hex.EncodeToString(sum.Sum(nil))
	if got != want {
		return fmt.Errorf("imagesource: %s hashes to %s and the manifest published %s; it is "+
			"not the file that was signed", path, got, want)
	}

	return nil
}
