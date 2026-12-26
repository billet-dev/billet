package runnerimages_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/runnerimages"
)

// requireUpstream makes an upstream that will not answer a failure in place of a skip. The
// daily "Upstream toolsets" workflow sets it, so a check every other run skipped is noticed
// within a day.
const requireUpstream = "BILLET_REQUIRE_UPSTREAM"

// maxUpstream bounds a declaration read, past any GitHub publishes.
const maxUpstream = 4 << 20

// errUnread is an upstream that gave no answer about the file: could-not-tell, never a
// file that differs or is not there.
var errUnread = errors.New("upstream gave no answer")

// errUnreached is an errUnread that never got as far as an answer, as on a machine with no
// egress.
var errUnreached = fmt.Errorf("%w, not even a refusal", errUnread)

// upstreamReader reads a pinned file, asking again while upstream will not answer.
type upstreamReader struct {
	client *http.Client
	// bound is how long it goes on asking, and pause how long it waits after its first
	// try, twice as long after each one, or what Retry-After asks for if longer.
	bound, pause time.Duration
	// persist asks an upstream that cannot be reached again too, which a local run with no
	// network is not made to wait for.
	persist bool
}

// read answers url's bytes; errUnread once the bound allows no other try; and any other
// error for an answer that says the pin is wrong.
func (r upstreamReader) read(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, r.bound)
	defer cancel()

	ends := time.Now().Add(r.bound)

	for pause := r.pause; ; pause *= 2 {
		body, after, err := r.try(ctx, url)
		if !errors.Is(err, errUnread) || errors.Is(err, errUnreached) && !r.persist {
			return body, err
		}

		wait := max(pause, after)
		if time.Now().Add(wait).After(ends) {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

// try is one request, with how long upstream asked to be left alone.
func (r upstreamReader) try(ctx context.Context, url string) ([]byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, 0, err
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errUnreached, err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout,
		resp.StatusCode >= http.StatusInternalServerError:
		// ONLY THE SECONDS FORM; a date, or nothing, leaves the reader's own pause.
		seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
		if err != nil || seconds < 0 {
			seconds = 0
		}

		return nil, time.Duration(seconds) * time.Second, fmt.Errorf("%w: %s for %s", errUnread, resp.Status, url)
	case resp.StatusCode != http.StatusOK:
		return nil, 0, fmt.Errorf("upstream answered %s for %s; the pinned commit or path may not exist",
			resp.Status, url)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstream+1))
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %w", errUnread, err)
	}

	if len(body) > maxUpstream {
		return nil, 0, fmt.Errorf("upstream answered more than %d bytes for %s", maxUpstream, url)
	}

	return body, 0, nil
}

// maySkip reports whether a read that failed with err leaves its check skipped: only
// could-not-tell, and never where the check is required.
func maySkip(err error, required bool) bool { return errors.Is(err, errUnread) && !required }

// upstreamDigest is the sha256 of what upstream serves at url. It skips t where upstream
// cannot be read, unless requireUpstream is set, and fails it where the pin is wrong.
func upstreamDigest(t *testing.T, url string) string {
	t.Helper()

	required := os.Getenv(requireUpstream) != ""

	if os.Getenv("BILLET_OFFLINE") != "" && !required {
		t.Skip("BILLET_OFFLINE is set")
	}

	reader := upstreamReader{client: ownClient(), bound: 45 * time.Second, pause: 2 * time.Second}
	if required {
		reader.bound, reader.persist = 8*time.Minute, true
	}

	body, err := reader.read(t.Context(), url)
	if maySkip(err, required) {
		// A PIN NOBODY COULD CHECK IS NOT A WRONG ONE, on a machine with no egress or
		// while GitHub is refusing.
		t.Skipf("NOT CHECKED, upstream could not be read: %v", err)
	}

	if err != nil {
		t.Fatalf("read the pinned file: %v", err)
	}

	sum := sha256.Sum256(body)

	return hex.EncodeToString(sum[:])
}

// ownClient is a client on a transport of its own, which no httptest.Server's Close
// empties.
func ownClient() *http.Client {
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}, Timeout: 30 * time.Second}
}

// EACH DECLARATION IS UPSTREAM'S AT THE PINNED COMMIT. The digest in pinned.txt proves only
// that nobody edited one file without the other; that the pair is what GitHub published is
// a claim about GitHub, asked of GitHub. An upstream that will not answer is asked again
// and then skipped, and required once a day (#2601).
func TestTheVendoredToolsetsAreUpstreamAtThePinnedCommit(t *testing.T) {
	t.Parallel()

	for _, name := range []string{runnerimages.ArchX64, runnerimages.ArchArm64, runnerimages.Windows2025} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			url, err := runnerimages.SourceURLFor(name)
			if err != nil {
				t.Fatal(err)
			}

			want, err := runnerimages.PinnedSHA256For(name)
			if err != nil {
				t.Fatal(err)
			}

			file, err := runnerimages.ToolsetFileFor(name)
			if err != nil {
				t.Fatal(err)
			}

			if got := upstreamDigest(t, url); got != want {
				t.Errorf("upstream %s hashes to %s and pinned.txt names %s.\nThe vendored file is NOT "+
					"byte-for-byte what GitHub published at that commit. Re-download it:\n  curl -fsSL %s -o "+
					"internal/runnerimages/%s\nthen put its sha256 in pinned.txt beside the same commit.",
					url, got, want, url, file)
			}
		})
	}
}

// AN UPSTREAM THAT WILL NOT ANSWER IS ASKED AGAIN, AND IS NEVER A WRONG PIN (#2601), while
// one that answers it has no such file is a wrong pin at once.
func TestAnUpstreamThatWillNotAnswerIsAskedAgain(t *testing.T) {
	t.Parallel()

	const forGood = 1 << 30

	for name, tc := range map[string]struct {
		// refusals is how many answers are status before the file is served.
		status, refusals int
		truncated        bool
		unread, wrong    bool
	}{
		"429 then the file":      {status: http.StatusTooManyRequests, refusals: 2},
		"503 then the file":      {status: http.StatusServiceUnavailable, refusals: 1},
		"a cut body, then whole": {truncated: true, refusals: 1},
		"429 for good":           {status: http.StatusTooManyRequests, refusals: forGood, unread: true},
		"503 for good":           {status: http.StatusServiceUnavailable, refusals: forGood, unread: true},
		"404":                    {status: http.StatusNotFound, refusals: forGood, wrong: true},
		"403":                    {status: http.StatusForbidden, refusals: forGood, wrong: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asked atomic.Int64

			ctx, giveUp := context.WithCancel(t.Context())
			defer giveUp()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				n := asked.Add(1)
				if tc.unread && n == 3 {
					// THE READER'S TIME ENDS HERE, by a count and not a clock.
					giveUp()
				}

				switch {
				case n > int64(tc.refusals):
					_, _ = fmt.Fprint(w, "the file")
				case tc.truncated:
					w.Header().Set("Content-Length", "100")
					_, _ = fmt.Fprint(w, "the")
				default:
					w.WriteHeader(tc.status)
				}
			}))
			defer server.Close()

			reader := upstreamReader{client: ownClient(), bound: time.Minute, pause: time.Millisecond}
			body, err := reader.read(ctx, server.URL)

			switch {
			case tc.unread:
				if !errors.Is(err, errUnread) || asked.Load() != 3 {
					t.Errorf("read = %v after %d requests, want could-not-tell after 3", err, asked.Load())
				}
			case tc.wrong:
				if err == nil || errors.Is(err, errUnread) || asked.Load() != 1 {
					t.Errorf("read = %v after %d requests, want a wrong pin after one", err, asked.Load())
				}
			case err != nil || string(body) != "the file" || asked.Load() != int64(tc.refusals)+1:
				t.Errorf("read = %q, %v after %d requests, want the file after %d", body, err, asked.Load(),
					tc.refusals+1)
			}
		})
	}
}

// AN UPSTREAM'S OWN Retry-After IS WAITED OUT, and one longer than the bound ends the read
// rather than being cut short.
func TestARetryAfterIsKept(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		after  string
		bound  time.Duration
		asked  int64
		unread bool
	}{
		"within the bound": {after: "1", bound: time.Minute, asked: 2},
		"past the bound":   {after: "3600", bound: time.Minute, asked: 1, unread: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asked atomic.Int64

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if asked.Add(1) == 1 {
					w.Header().Set("Retry-After", tc.after)
					w.WriteHeader(http.StatusTooManyRequests)
				}
			}))
			defer server.Close()

			began := time.Now()
			reader := upstreamReader{client: ownClient(), bound: tc.bound, pause: time.Millisecond}
			_, err := reader.read(t.Context(), server.URL)
			took := time.Since(began)

			if errors.Is(err, errUnread) != tc.unread || !tc.unread && err != nil || asked.Load() != tc.asked {
				t.Errorf("read = %v after %d requests, want could-not-tell %t after %d", err, asked.Load(),
					tc.unread, tc.asked)
			}

			if !tc.unread && took < time.Second {
				t.Errorf("upstream was asked again after %s, sooner than the second it asked for", took)
			}
		})
	}
}

// AN UPSTREAM THAT CANNOT BE REACHED IS ASKED ONCE, so a machine with no network does not
// wait out the bound, unless the reader persists.
func TestAnUnreachedUpstreamIsAskedAgainOnlyByOneThatPersists(t *testing.T) {
	t.Parallel()

	for _, persist := range []bool{false, true} {
		asked := 0
		client := &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			asked++
			if asked == 1 {
				return nil, errors.New("no route to host")
			}

			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})}

		reader := upstreamReader{client: client, bound: time.Minute, pause: time.Millisecond, persist: persist}
		_, err := reader.read(t.Context(), "https://upstream.invalid")

		want := 1
		if persist {
			want = 2
		}

		if errors.Is(err, errUnread) == persist || persist && err != nil || asked != want {
			t.Errorf("persisting %t: read = %v after %d requests, want %d", persist, err, asked, want)
		}
	}
}

// roundTrip is a transport that is a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ONLY COULD-NOT-TELL IS SKIPPED, and nothing is where the check is required.
func TestOnlyAnUnreadUpstreamIsSkipped(t *testing.T) {
	t.Parallel()

	unread := fmt.Errorf("%w: 503", errUnread)

	if !maySkip(unread, false) || maySkip(unread, true) {
		t.Error("an unread upstream is skipped unless it is required")
	}

	if maySkip(errors.New("404"), false) || maySkip(nil, false) {
		t.Error("a wrong pin, or a read that answered, was skipped")
	}
}
