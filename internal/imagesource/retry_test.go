package imagesource

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// answering serves each of answers in turn, the last one for every request after it, and counts them.
func answering(t *testing.T, answers ...http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var served atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answers[min(int(served.Add(1)), len(answers))-1](w, r)
	}))
	t.Cleanup(srv.Close)

	return srv, &served
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func saying(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(body)); err != nil {
			panic(err)
		}
	}
}

// dropped ends the connection with no answer, and brokenOff after part of a body it said was longer.
func dropped(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func brokenOff(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", strconv.Itoa(len("whole")))

	if _, err := w.Write([]byte("wh")); err != nil {
		panic(err)
	}

	if err := http.NewResponseController(w).Flush(); err != nil {
		panic(err)
	}

	panic(http.ErrAbortHandler)
}

func redirected(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/elsewhere", http.StatusFound)
}

// stalled sends part of a body and then nothing, until its caller goes.
func stalled(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Length", strconv.Itoa(len("whole")))

	if _, err := w.Write([]byte("wh")); err != nil {
		panic(err)
	}

	if err := http.NewResponseController(w).Flush(); err != nil {
		panic(err)
	}

	<-r.Context().Done()
}

// A SMALL DOCUMENT IS ASKED FOR AGAIN after what a moment can cause, at most three times, and an answer a
// caller decides from is taken the first time (#2622).
func TestASmallDocumentIsAskedForAgainOnlyAfterWhatAMomentCanCause(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answers []http.HandlerFunc
		asked   int64
		is      error
		says    string
	}{
		"a 503 and then the document":          {[]http.HandlerFunc{status(503), saying("whole")}, 2, nil, ""},
		"a 429 and then the document":          {[]http.HandlerFunc{status(429), saying("whole")}, 2, nil, ""},
		"a dropped connection, then it":        {[]http.HandlerFunc{dropped, saying("whole")}, 2, nil, ""},
		"a body broken off, then it":           {[]http.HandlerFunc{brokenOff, saying("whole")}, 2, nil, ""},
		"two failures and then the document":   {[]http.HandlerFunc{status(502), dropped, saying("whole")}, 3, nil, ""},
		"three failures":                       {[]http.HandlerFunc{status(502), status(500), status(503), saying("whole")}, 3, nil, "503"},
		"a 404":                                {[]http.HandlerFunc{status(404), saying("whole")}, 1, ErrNotFound, "no such artifact"},
		"a 403":                                {[]http.HandlerFunc{status(403), saying("whole")}, 1, errForbidden, "refused"},
		"a 401":                                {[]http.HandlerFunc{status(401), saying("whole")}, 1, nil, "401"},
		"a body over its bound":                {[]http.HandlerFunc{saying("whole and more"), saying("whole")}, 1, nil, "more than 5 bytes"},
		"a redirect the client refuses":        {[]http.HandlerFunc{redirected, saying("whole")}, 1, nil, "refused redirect"},
		"a body that stops arriving":           {[]http.HandlerFunc{stalled, saying("whole")}, 2, nil, ""},
		"a 503 and then a 404, which is final": {[]http.HandlerFunc{status(503), status(404), saying("whole")}, 2, ErrNotFound, "no such artifact"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv, served := answering(t, tc.answers...)
			client := srv.Client()
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("refused redirect") }

			c := &Client{HTTP: client, backoff: time.Millisecond, attempt: 10 * time.Second}
			if name == "a body that stops arriving" {
				c.attempt = 200 * time.Millisecond
			}

			body, err := c.get(t.Context(), srv.URL, int64(len("whole")))
			if got := served.Load(); got != tc.asked {
				t.Errorf("asked %d times, want %d", got, tc.asked)
			}

			if tc.says == "" {
				if err != nil || string(body) != "whole" {
					t.Errorf("get = %q, %v, want the document", body, err)
				}

				return
			}

			if spent := name == "three failures"; errors.Is(err, ErrUnavailable) != spent {
				t.Errorf("get = %v, and it reads as a source that could not serve it: %v, want %v", err, !spent, spent)
			}

			if err == nil || !strings.Contains(err.Error(), tc.says) || tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("get = %q, %v, want an error saying %q (%v)", body, err, tc.says, tc.is)
			}
		})
	}
}

// A FETCH CANCELLED WHILE IT WAITS ASKS NO MORE, and says what failed.
func TestAFetchCancelledWhileItWaitsAsksNoMore(t *testing.T) {
	t.Parallel()

	srv, served := answering(t, status(http.StatusServiceUnavailable))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	// THE HOUR IS WHAT A FETCH THAT DID NOT STOP WOULD WAIT OUT.
	waits := 0
	c := &Client{HTTP: srv.Client(), backoff: time.Hour, waiting: func() { waits++; cancel() }}

	if _, err := c.get(ctx, srv.URL, 5); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("a cancelled fetch = %v, want the 503 it was waiting out", err)
	}

	if got := served.Load(); got != 1 || waits != 1 {
		t.Errorf("asked %d times over %d waits, want once each", got, waits)
	}
}

// THE CHANNEL IS FOUND THROUGH ONE 503, as the refresh of 2026-12-25 was not.
func TestTheChannelIsFoundThroughOne503(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()

	body, err := json.Marshal(map[string]any{
		"schema": channelSchema, "tag": "guest-20260821-000000", "release_immutable": true,
		"published_at": now.Add(-time.Hour), "expires_at": now.Add(9 * 24 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, served := answering(t, status(http.StatusServiceUnavailable), saying(string(body)))
	c := &Client{HTTP: srv.Client(), backoff: time.Millisecond,
		Source: Source{BaseURL: srv.URL, channelURL: srv.URL + "/current.json", channelPolicy: &Policy{}}}

	if err := c.Resolve(t.Context()); err != nil {
		t.Fatalf("Resolve over a channel that answered 503 once: %v", err)
	}

	if got := served.Load(); got != 2 {
		t.Errorf("the channel was asked %d times, want 2", got)
	}

	if !strings.Contains(c.Source.BaseURL, "guest-20260821-000000") {
		t.Errorf("the source is %q, want the channel's release", c.Source.BaseURL)
	}
}

// A CHANNEL THAT FAILED ITS VERIFICATION IS REFUSED, though it could not be read again to be sure: what
// the first pair said is not a source that could not be served.
func TestAChannelRefusedAndThenUnreadableIsRefused(t *testing.T) {
	t.Parallel()

	notSigned := errors.New("not signed by billet")

	for name, answers := range map[string][]http.HandlerFunc{
		"the channel":       {saying("channel"), saying("signature"), status(http.StatusServiceUnavailable)},
		"the signature too": {saying("channel"), saying("signature"), saying("channel"), status(http.StatusServiceUnavailable)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv, _ := answering(t, answers...)
			c := &Client{HTTP: srv.Client(), backoff: time.Millisecond,
				Source: Source{BaseURL: srv.URL, channelURL: srv.URL + "/current.json",
					channelBundleURL: srv.URL + "/current.bundle", channelPolicy: &Policy{Required: true}},
				verifyChannel: func([]byte, []byte, Policy) error { return notSigned }}

			err := c.Resolve(t.Context())
			if !errors.Is(err, notSigned) || errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "503") {
				t.Errorf("Resolve = %v, want the refusal, saying the 503 and not reading as one", err)
			}
		})
	}
}

// tries answers every request with a 503, or what body says, and keeps when each came.
type tries struct {
	at   []time.Time
	body io.Reader
}

func (r *tries) RoundTrip(req *http.Request) (*http.Response, error) {
	r.at = append(r.at, time.Now())

	if r.body != nil {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(r.body), Request: req}, nil
	}

	return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable",
		Body: http.NoBody, Request: req}, nil
}

// THE WAITS ARE ONE SECOND AND THEN TWO.
func TestASmallDocumentIsAskedForAtOnceThenAfterOneSecondThenTwo(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		began, asked := time.Now(), &tries{}

		if _, err := (&Client{HTTP: &http.Client{Transport: asked}}).get(t.Context(), "https://channel.test/", 5); err == nil {
			t.Fatal("three 503s gave a document")
		}

		var waits []time.Duration
		for _, at := range asked.at {
			waits = append(waits, at.Sub(began))
		}

		if want := []time.Duration{0, time.Second, 3 * time.Second}; !slices.Equal(waits, want) {
			t.Errorf("asked after %v, want %v", waits, want)
		}
	})
}

// A BODY PAST ITS BOUND IS FINAL though its last read failed too: it is known to be too long.
func TestABodyPastItsBoundIsFinalThoughItBrokeOff(t *testing.T) {
	t.Parallel()

	asked := &tries{body: iotest.DataErrReader(io.MultiReader(strings.NewReader("whole!"), iotest.ErrReader(io.ErrUnexpectedEOF)))}

	_, err := (&Client{HTTP: &http.Client{Transport: asked}, backoff: time.Millisecond}).get(t.Context(), "https://channel.test/", 5)
	if err == nil || !strings.Contains(err.Error(), "more than 5 bytes") || len(asked.at) != 1 {
		t.Errorf("get = %v after %d tries, want the bound's refusal after one", err, len(asked.at))
	}
}
