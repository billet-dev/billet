package imagesource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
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
		"a 503 and then a 404, which is final": {[]http.HandlerFunc{status(503), status(404), saying("whole")}, 2, ErrNotFound, "no such artifact"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			srv, served := answering(t, tc.answers...)
			c := &Client{HTTP: srv.Client(), backoff: time.Millisecond}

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
	c := &Client{HTTP: srv.Client(), backoff: time.Hour, waiting: cancel}

	if _, err := c.get(ctx, srv.URL, 5); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("a cancelled fetch = %v, want the 503 it was waiting out", err)
	}

	if got := served.Load(); got != 1 {
		t.Errorf("asked %d times, want once", got)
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
