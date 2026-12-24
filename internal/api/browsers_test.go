package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/webauth"
)

// fakeBrowsers holds sessions by id and records what it was asked; err, when set, is
// every start's answer.
type fakeBrowsers struct {
	liveViews

	mu       sync.Mutex
	sessions map[string]browser.Session
	started  []api.BrowserStart
	released []string
	// releasedBy is who each release named as asking.
	releasedBy []string
	err        error
	// recording is the sessions that record their hosts (#1587).
	recording map[string]bool
	// egress is each session's measured address, and egressAt when (#1565).
	egress   map[string]netip.Addr
	egressAt time.Time
}

func (f *fakeBrowsers) Start(_ context.Context, req api.BrowserStart) (api.BrowserSessionView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.started = append(f.started, req)
	if f.err != nil {
		return api.BrowserSessionView{}, f.err
	}

	s := browser.Session{ID: wsID(40 + len(f.started)), ApplicationID: req.ApplicationID, KeyID: req.KeyID,
		State: browser.StateStarting, CreatedAt: now, Deadline: now.Add(time.Hour), IdleTimeout: 5 * time.Minute}
	f.sessions[s.ID] = s

	return api.BrowserSessionView{Session: s}, nil
}

func (f *fakeBrowsers) Session(_ context.Context, id string) (api.BrowserSessionView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s, ok := f.sessions[id]
	if !ok {
		return api.BrowserSessionView{}, api.ErrNoBrowserSession
	}

	return api.BrowserSessionView{Session: s, Identity: map[string]any{"locale": "en-US"},
		GuestReport: map[string]any{"chrome": "158.0.8127.88"}, RecordsHosts: f.recording[id],
		EgressAddress: f.egress[id], EgressMeasuredAt: f.egressAt}, nil
}

func (f *fakeBrowsers) Sessions(_ context.Context, applicationID string, includeEnded bool, _ int,
) ([]api.BrowserSessionView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []api.BrowserSessionView

	for id := range f.sessions {
		if s := f.sessions[id]; s.ApplicationID == applicationID && (includeEnded || !s.State.Terminal()) {
			out = append(out, api.BrowserSessionView{Session: s})
		}
	}

	return out, nil
}

func (f *fakeBrowsers) Release(_ context.Context, id, by string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.released, f.releasedBy = append(f.released, id), append(f.releasedBy, by)

	s := f.sessions[id]
	s.State, s.Reason = browser.StateReleasing, browser.ReleaseExplicit
	f.sessions[id] = s

	return nil
}

// browsersAPI is the API over b, its CDP endpoints on https://edge.example.
func browsersAPI(t *testing.T, b api.Browsers) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now },
		api.WithBrowsers(b, "https://edge.example"))
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// twoApplications holds a running session of application 7 and one of application 9.
func twoApplications() *fakeBrowsers {
	return &fakeBrowsers{sessions: map[string]browser.Session{
		wsID(20): {ID: wsID(20), ApplicationID: wsID(7), State: browser.StateRunning, CreatedAt: now,
			StartedAt: now, Deadline: now.Add(time.Hour), IdleTimeout: 5 * time.Minute, Product: "Chrome/158"},
		wsID(21): {ID: wsID(21), ApplicationID: wsID(9), State: browser.StateRunning, CreatedAt: now,
			Deadline: now.Add(time.Hour)},
	}}
}

// A KEY STARTS A SESSION FOR ITS OWN APPLICATION, by the ids its grant carries, and the
// session's CDP endpoint is said only once it runs, on the edge's WebSocket origin.
func TestAKeyStartsASessionForItsApplication(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	a := browsersAPI(t, b)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)

	code, body := send(t, a, g, http.MethodPost, "/api/v1/browser/sessions", "/api/v1/browser/sessions",
		`{"interactive": true, "idle_timeout_s": 120, "identity": {"locale": "de-DE"}}`)
	if code != http.StatusCreated {
		t.Fatalf("a start answered %d %s", code, body)
	}

	if len(b.started) != 1 || b.started[0].ApplicationID != wsID(7) || b.started[0].KeyID != wsID(8) ||
		!b.started[0].Interactive || b.started[0].IdleTimeout != 2*time.Minute ||
		!strings.Contains(string(b.started[0].Identity), `"locale":"de-DE"`) {
		t.Errorf("the start asked %+v", b.started)
	}

	var started api.BrowserSessionResponse
	if err := json.Unmarshal(body, &started); err != nil || started.CDPURL != "" {
		t.Errorf("a starting session answered %+v (%v), want no CDP endpoint yet", started, err)
	}

	code, body = get(t, a, g, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(20))

	var running api.BrowserSessionResponse
	if err := json.Unmarshal(body, &running); err != nil || code != http.StatusOK ||
		running.CDPURL != "wss://edge.example/api/v1/browser/sessions/"+wsID(20)+"/cdp" ||
		running.GuestReport["chrome"] != "158.0.8127.88" || running.Identity["locale"] != "en-US" {
		t.Errorf("a running session answered %d %s", code, body)
	}
}

// A SESSION SAYS WHETHER IT RECORDS ITS HOSTS (#1587), and says it when it does not: the
// field is always present, so an application never reads a missing flag as either.
func TestASessionSaysWhetherItRecordsItsHosts(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	b.recording = map[string]bool{wsID(20): true}
	a := browsersAPI(t, b)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)

	_, body := get(t, a, g, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(20))
	if !strings.Contains(string(body), `"records_hosts":true`) {
		t.Errorf("a recording session answered %s", body)
	}

	b.recording = nil

	if _, body = get(t, a, g, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(20)); !strings.Contains(
		string(body), `"records_hosts":false`) {
		t.Errorf("a session that does not record answered %s", body)
	}
}

// A SESSION SAYS WHERE ITS TRAFFIC LEAVES FROM ONCE MEASURED (#1565), and nothing while unknown.
func TestASessionSaysItsMeasuredEgressAddress(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	a := browsersAPI(t, b)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)

	if _, body := get(t, a, g, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(20)); strings.Contains(
		string(body), `"egress_`) {
		t.Errorf("a session whose address is unknown answered %s", body)
	}

	b.egress = map[string]netip.Addr{wsID(20): netip.MustParseAddr("9.9.9.9")}
	b.egressAt = time.Date(2026, 12, 14, 7, 0, 0, 0, time.UTC)

	_, body := get(t, a, g, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(20))
	if !strings.Contains(string(body), `"egress_address":"9.9.9.9"`) ||
		!strings.Contains(string(body), `"egress_measured_at":"2026-12-14T07:00:00Z"`) {
		t.Errorf("a measured session answered %s", body)
	}
}

// ANOTHER APPLICATION'S SESSION IS ONE THAT DOES NOT EXIST: it is neither read, listed
// nor released.
func TestAnotherApplicationsSessionDoesNotExist(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	a := browsersAPI(t, b)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)

	if code, body := get(t, a, g, "/api/v1/browser/sessions/{id}", "/api/v1/browser/sessions/"+wsID(21)); code !=
		http.StatusNotFound || codeOf(t, body) != api.CodeNotFound {
		t.Errorf("another application's session answered %d %s", code, body)
	}

	if code, body := send(t, a, g, http.MethodPost, "/api/v1/browser/sessions/{id}/release",
		"/api/v1/browser/sessions/"+wsID(21)+"/release", ""); code != http.StatusNotFound || len(b.released) != 0 {
		t.Errorf("another application's release answered %d %s after releasing %v", code, body, b.released)
	}

	code, body := get(t, a, g, "/api/v1/browser/sessions", "/api/v1/browser/sessions")

	var list api.BrowserSessionList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Sessions) != 1 ||
		list.Sessions[0].ID != wsID(20) {
		t.Errorf("the list answered %d %s, want its own session alone", code, body)
	}

	// ITS OWN IS RELEASED, and answered as asked.
	code, body = send(t, a, g, http.MethodPost, "/api/v1/browser/sessions/{id}/release",
		"/api/v1/browser/sessions/"+wsID(20)+"/release", "")
	if code != http.StatusAccepted || len(b.released) != 1 || !strings.Contains(string(body), `"releasing"`) {
		t.Errorf("its own release answered %d %s", code, body)
	}
}

// A PERSON, A KEY WITHOUT THE SCOPE, AND A CONTROL PLANE THAT RUNS NO SESSION ARE EACH
// REFUSED BEFORE ANYTHING IS ASKED.
func TestOnlyAKeyWithTheScopeReachesSessions(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	a := browsersAPI(t, b)

	person := grantFor(t, "acme/api")
	if code, body := send(t, a, person, http.MethodPost, "/api/v1/browser/sessions", "/api/v1/browser/sessions",
		`{}`); code != http.StatusForbidden || codeOf(t, body) != api.CodeForbidden {
		t.Errorf("a person's start answered %d %s", code, body)
	}

	unscoped := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserLiveView)
	if code, body := send(t, a, unscoped, http.MethodPost, "/api/v1/browser/sessions", "/api/v1/browser/sessions",
		`{}`); code != http.StatusForbidden || !strings.Contains(string(body), webauth.ScopeBrowserSessions) {
		t.Errorf("a key without browser:sessions answered %d %s", code, body)
	}

	none, err := api.New(&fakeJobs{}, backend(), nil, &fakeApplications{}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)
	if code, body := send(t, none, g, http.MethodPost, "/api/v1/browser/sessions", "/api/v1/browser/sessions",
		`{}`); code != http.StatusNotImplemented || codeOf(t, body) != api.CodeNotOffered {
		t.Errorf("a start where no session runs answered %d %s", code, body)
	}

	if len(b.started) != 0 {
		t.Errorf("a refused start was asked of the controller: %+v", b.started)
	}
}

// A CONTEXT'S REFUSALS ARE ITS OWN (#1023), a quota's refusal is 429 naming it, and a
// request billet does not offer is 400 in billet's words.
func TestAStartIsRefusedAsItShouldBe(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions, webauth.ScopeBrowserContexts)

	for name, tc := range map[string]struct {
		err   error
		body  string
		code  int
		reply apiwire.ErrorCode
		retry string
	}{
		"a context held": {api.ErrContextLocked, `{"context_id": "c1", "persist": true}`, http.StatusConflict,
			api.CodeContextLocked, ""},
		"a context saving": {&api.ContextNotReady{RetryAfter: 1500 * time.Millisecond},
			`{"context_id": "c1", "persist": true}`, http.StatusConflict, api.CodeContextNotReady, "2"},
		"a context not there": {api.ErrNoContext, `{"context_id": "c1"}`, http.StatusNotFound, api.CodeNotFound, ""},
		"no contexts kept": {api.ErrContextsNotOffered, `{"context_id": "c1"}`, http.StatusNotImplemented,
			api.CodeNotOffered, ""},
		"a stray member":  {nil, `{"profile": "x"}`, http.StatusBadRequest, api.CodeBadRequest, ""},
		"negative bounds": {nil, `{"lifetime_s": -1}`, http.StatusBadRequest, api.CodeBadRequest, ""},
		"the rate": {&application.Exceeded{Which: application.QuotaSessionsPerMinute, Limit: 2,
			RetryAfter: 1500 * time.Millisecond}, `{}`, http.StatusTooManyRequests, api.CodeQuotaExceeded, "2"},
		"not one offered": {errors.Join(api.ErrBrowserRefused, errors.New("x")), `{}`, http.StatusBadRequest,
			api.CodeBadRequest, ""},
		"a null body":     {nil, `null`, http.StatusBadRequest, api.CodeBadRequest, ""},
		"a null identity": {nil, `{"identity": null}`, http.StatusBadRequest, api.CodeBadRequest, ""},
		"its application gone": {api.ErrNoApplication, `{}`, http.StatusUnauthorized,
			api.CodeUnauthenticated, ""},
		"no room":            {api.ErrNoBrowserRoom, `{}`, http.StatusServiceUnavailable, api.CodeUnavailable, "5"},
		"no golden":          {api.ErrNoBrowserGolden, `{}`, http.StatusServiceUnavailable, api.CodeUnavailable, ""},
		"could not be read":  {errors.New("ledger"), `{}`, http.StatusServiceUnavailable, api.CodeUnavailable, ""},
		"every golden stale": {api.ErrBrowserGoldenStale, `{}`, http.StatusConflict, api.CodeConflict, ""},
		"a golden that takes passkeys": {&api.PasskeysNotRefused{GoldenID: "g1", Product: "Chrome/160.0.1.2"}, `{}`,
			http.StatusConflict, api.CodeConflict, ""},
		"a list no node enforces": {api.ErrAllowedHostsNotEnforced, `{"allowed_hosts": ["a.example"]}`,
			http.StatusNotImplemented, api.CodeNotOffered, ""},
		"a list whose host is starting": {api.ErrBrowserHostStarting, `{"allowed_hosts": ["a.example"]}`,
			http.StatusServiceUnavailable, api.CodeUnavailable, "5"},
		"a deployment admitting nothing for now": {api.ErrBrowsersSealed, `{}`, http.StatusServiceUnavailable,
			api.CodeUnavailable, "5"},
		"two lists naming nothing in common": {api.ErrAllowedHostsConflict, `{"context_id": "c1"}`,
			http.StatusConflict, api.CodeAllowedHostsConflict, ""},
		"a list billet did not write": {api.ErrAllowedHostsUnreadable, `{}`, http.StatusServiceUnavailable,
			api.CodeAllowedHostsUnreadable, ""},
		"a null list": {nil, `{"allowed_hosts": null}`, http.StatusBadRequest, api.CodeBadRequest, ""},
	} {
		b := twoApplications()
		b.err = tc.err
		a := browsersAPI(t, b)

		code, body, header := sendHeaders(t, a, g, http.MethodPost, "/api/v1/browser/sessions",
			"/api/v1/browser/sessions", tc.body)
		if code != tc.code || codeOf(t, body) != tc.reply || header.Get("Retry-After") != tc.retry {
			t.Errorf("%s: answered %d %s, Retry-After %q; want %d %s, %q", name, code, body,
				header.Get("Retry-After"), tc.code, tc.reply, tc.retry)
		}
	}
}

// A HOST THAT IS STARTING IS SAID IN ITS OWN WORDS (#2279), never the could-not-read 503 every
// other error answers, whose status and code it shares.
func TestAStartingBrowserHostIsSaidInItsOwnWords(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)
	b := twoApplications()
	b.err = api.ErrBrowserHostStarting

	code, body := send(t, browsersAPI(t, b), g, http.MethodPost, "/api/v1/browser/sessions",
		"/api/v1/browser/sessions", `{"allowed_hosts": ["a.example"]}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "is starting, or away, and has not yet said it can run one") {
		t.Errorf("a start while its host is starting answered %d %s, want 503 saying the host is starting", code, body)
	}
}

// A DEPLOYMENT THAT ADMITS NOTHING FOR NOW IS SAID IN ITS OWN WORDS (#2317), and that nothing was
// started, never no room nor a host that is starting, whose status, code and wait it shares.
func TestASealedDeploymentIsSaidInItsOwnWords(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)
	b := twoApplications()
	b.err = api.ErrBrowsersSealed

	code, body := send(t, browsersAPI(t, b), g, http.MethodPost, "/api/v1/browser/sessions",
		"/api/v1/browser/sessions", `{}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "not accepting new browser sessions") ||
		!strings.Contains(string(body), "nothing was started") {
		t.Errorf("a start while the deployment is sealed answered %d %s, want 503 saying so", code, body)
	}
}

// A REFUSAL OF WHAT A START ASKED ANSWERS ITS OWN WORDS AND NOTHING ELSE: a typed
// refusal's reason whole, and any other refusal a fixed sentence.
func TestABrowserRefusalAnswersOnlyItsReason(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)

	for err, want := range map[error]string{
		&api.BrowserRefusal{Reason: "an idle timeout of 1s is outside 30s to 20m0s"}: "an idle timeout of 1s " +
			"is outside 30s to 20m0s",
		fmt.Errorf("%w: from the request %s", api.ErrBrowserRefused, "secret"): "the browser session request " +
			"is not one this control plane offers",
	} {
		b := twoApplications()
		b.err = err

		code, body := send(t, browsersAPI(t, b), g, http.MethodPost, "/api/v1/browser/sessions",
			"/api/v1/browser/sessions", `{}`)

		var e api.ErrorResponse
		if jerr := json.Unmarshal(body, &e); jerr != nil || code != http.StatusBadRequest || e.Error.Message != want {
			t.Errorf("%v answered %d %s, want 400 %q", err, code, body, want)
		}
	}
}

// A TIMEOUT PAST A MONTH IS THE CONFIGURATION'S TO JUDGE: the API passes it on whole.
func TestALongTimeoutIsTheControlPlanesToJudge(t *testing.T) {
	t.Parallel()

	b := twoApplications()
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)

	code, body := send(t, browsersAPI(t, b), g, http.MethodPost, "/api/v1/browser/sessions",
		"/api/v1/browser/sessions", `{"lifetime_s": 5184000}`)
	if code != http.StatusCreated {
		t.Fatalf("a sixty-day lifetime answered %d %s", code, body)
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.started) != 1 || b.started[0].Lifetime != 60*24*time.Hour {
		t.Errorf("the controller was asked %v", b.started)
	}
}

// A GOLDEN WHOSE CHROME DOES NOT REFUSE PASSKEYS IS NAMED WITH IT (#2452), and what mends it said; one
// whose Chrome named no build is named alone.
func TestAPasskeysRefusalNamesTheGoldenToRebuild(t *testing.T) {
	t.Parallel()

	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)

	for product, want := range map[string]string{
		"Chrome/160.0.1.2": "browser golden g1 runs Chrome/160.0.1.2, a Chrome that does not refuse passkeys",
		"":                 "browser golden g1 runs a Chrome that does not refuse passkeys",
	} {
		b := twoApplications()
		b.err = fmt.Errorf("x: %w", &api.PasskeysNotRefused{GoldenID: "g1", Product: product})

		code, body := send(t, browsersAPI(t, b), g, http.MethodPost, "/api/v1/browser/sessions",
			"/api/v1/browser/sessions", `{"interactive": true}`)
		if code != http.StatusConflict || !strings.Contains(string(body), want) ||
			!strings.Contains(string(body), "to fix it, an operator builds another browser golden") ||
			!strings.Contains(string(body), "retires this one") ||
			!strings.Contains(string(body), "billet workspaces goldens recheck-passkeys") {
			t.Errorf("a start refused for %q answered %d %s, want 409 saying %q", product, code, body, want)
		}
	}
}

// A SESSION REFUSED BY AN ANSWER SINCE ASKED AGAIN is told to start another, never to mend a golden that may be
// sound (#2452).
func TestAPasskeysRefusalSinceRecheckedSaysToStartAnother(t *testing.T) {
	t.Parallel()

	got := (&api.PasskeysNotRefused{GoldenID: "g1", Product: "Chrome/160.0.1.2", Rechecked: true})

	b := twoApplications()
	b.err = fmt.Errorf("x: %w", got)

	code, body := send(t, browsersAPI(t, b), keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions),
		http.MethodPost, "/api/v1/browser/sessions", "/api/v1/browser/sessions", `{}`)
	if code != http.StatusConflict || !strings.Contains(string(body), "start another session") ||
		!strings.Contains(string(body), "g1") || strings.Contains(string(body), "to fix it") {
		t.Errorf("it answered %d %s, want 409 saying to start another", code, body)
	}
}
