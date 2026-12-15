package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/webauth"
)

// runsContexts is twoApplicationsContexts with runs: context 30's three, newest first, and
// application 7's context 34 with none, and records each page asked.
type runsContexts struct {
	*fakeContexts
	mu    sync.Mutex
	runs  map[string][]browser.ContextRun
	pages []runsPage
}

type runsPage struct {
	application, context string
	after                alloc.ContextRunPlace
	limit                int
}

func newRunsContexts() *runsContexts {
	c := twoApplicationsContexts()
	c.contexts[wsID(34)] = api.BrowserContextView{Context: browser.Context{ID: wsID(34), ApplicationID: wsID(7),
		ExternalID: "user-3", CreatedAt: now}, Status: browser.StatusEmpty}

	v := c.contexts[wsID(30)]
	v.Egress = &browser.ContextEgress{Session: wsID(40), Egress: browser.EgressMeasured, Address: "203.0.113.9",
		MeasuredAt: now}
	c.contexts[wsID(30)] = v

	return &runsContexts{fakeContexts: c, runs: map[string][]browser.ContextRun{
		wsID(30): {
			{SessionID: wsID(42), State: browser.StateRunning, CreatedAt: now.Add(2 * time.Minute),
				StartedAt: now.Add(2 * time.Minute), Egress: browser.EgressUnmeasured, SignIn: browser.RunSignInNotProbed},
			{SessionID: wsID(41), State: browser.StateReleased, KeepAlive: true, Reason: browser.ReleaseKeepAlive,
				CreatedAt: now.Add(time.Minute), EndedAt: now.Add(90 * time.Second), Egress: browser.EgressMeasured,
				Address: "203.0.113.9", MeasuredAt: now.Add(time.Minute),
				SignIn: browser.RunUnknown, SignInReason: browser.RunNotLoaded,
				Preference: browser.PreferenceLastAddressUnavailable},
			{SessionID: wsID(40), State: browser.StateReleased, Reason: browser.ReleaseExplicit, CreatedAt: now,
				EndedAt: now.Add(30 * time.Second), Egress: browser.EgressNotKept, SignIn: browser.RunSignInNotKept},
		},
	}}
}

func (f *runsContexts) Runs(_ context.Context, applicationID, id string, after alloc.ContextRunPlace, limit int,
) ([]browser.ContextRun, *alloc.ContextRunPlace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.pages = append(f.pages, runsPage{applicationID, id, after, limit})

	var out []browser.ContextRun

	for i := range f.runs[id] {
		run := &f.runs[id][i]
		if !after.At.IsZero() && !run.CreatedAt.Before(after.At) &&
			(!run.CreatedAt.Equal(after.At) || run.SessionID >= after.ID) {
			continue
		}

		if len(out) == limit {
			last := out[len(out)-1]

			return out, &alloc.ContextRunPlace{At: last.CreatedAt, ID: last.SessionID}, nil
		}

		out = append(out, *run)
	}

	return out, nil, nil
}

func runsOf(t *testing.T, a *api.API, g *webauth.Grant, id, query string) (int, api.BrowserContextRunList, []byte) {
	t.Helper()

	path := "/api/v1/browser/contexts/" + id + "/runs"
	if query != "" {
		path += "?" + query
	}

	code, body := send(t, a, g, http.MethodGet, "/api/v1/browser/contexts/{id}/runs", path, "")

	var out api.BrowserContextRunList
	if code == http.StatusOK {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("the runs answered %s: %v", body, err)
		}
	}

	return code, out, body
}

// A CONTEXT'S RUNS ARE ITS APPLICATION'S, PAGED BY A CURSOR SEALED TO THEM (#1565): each run says
// what is known of its address and its sign-in, an address only where it was measured; a page's
// cursor asks for the next, and no other context's runs; a limit out of its range and a cursor
// billet did not give are refused; and another application's context, or a key without the
// contexts' scope, is answered nothing of it.
func TestAContextsRunsAreItsApplicationsPagedBySealedCursors(t *testing.T) {
	t.Parallel()

	c := newRunsContexts()
	a := contextsAPI(t, c)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)

	code, first, body := runsOf(t, a, g, wsID(30), "limit=2")
	if code != http.StatusOK || len(first.Runs) != 2 || first.NextCursor == "" {
		t.Fatalf("the first page answered %d %s", code, body)
	}

	newest, kept := first.Runs[0], first.Runs[1]
	if newest.SessionID != wsID(42) || newest.Egress != "unmeasured" || newest.EgressAddress != "" ||
		newest.SignIn != "not_probed" || newest.EndedAt != "" || newest.KeepAlive {
		t.Errorf("the newest run reads %+v", newest)
	}

	if kept.SessionID != wsID(41) || kept.Egress != "measured" || kept.EgressAddress != "203.0.113.9" ||
		kept.EgressMeasuredAt == "" || kept.SignIn != "unknown" || kept.SignInReason != "not_loaded" ||
		!kept.KeepAlive || kept.ReleaseReason != "keep_alive" || kept.EndedAt == "" ||
		kept.EgressPreference != "last_address_unavailable" || newest.EgressPreference != "" {
		t.Errorf("the keep-alive's run reads %+v", kept)
	}

	code, second, body := runsOf(t, a, g, wsID(30), "limit=2&cursor="+url.QueryEscape(first.NextCursor))
	if code != http.StatusOK || len(second.Runs) != 1 || second.NextCursor != "" ||
		second.Runs[0].SessionID != wsID(40) || second.Runs[0].Egress != "not_kept" ||
		second.Runs[0].SignIn != "not_kept" {
		t.Fatalf("the second page answered %d %s", code, body)
	}

	c.mu.Lock()
	if len(c.pages) != 2 || c.pages[0].application != wsID(7) || c.pages[0].limit != 2 ||
		!c.pages[0].after.At.IsZero() || c.pages[1].after.ID != wsID(41) ||
		!c.pages[1].after.At.Equal(now.Add(time.Minute)) {
		t.Errorf("the pages asked %+v", c.pages)
	}
	c.mu.Unlock()

	// WITH NO LIMIT, A PAGE IS FIFTY.
	if code, all, body := runsOf(t, a, g, wsID(30), ""); code != http.StatusOK || len(all.Runs) != 3 {
		t.Errorf("a page with no limit answered %d %s", code, body)
	}

	c.mu.Lock()
	if last := c.pages[len(c.pages)-1]; last.limit != 50 {
		t.Errorf("a page with no limit asked for %d", last.limit)
	}
	asked := len(c.pages)
	c.mu.Unlock()

	// ANOTHER CONTEXT'S CURSOR, ONE BILLET DID NOT GIVE, AND A LIMIT OUT OF RANGE ARE REFUSED UNREAD.
	for _, q := range []string{"cursor=" + url.QueryEscape(first.NextCursor), "cursor=bm90IGEgY3Vyc29y",
		"limit=0", "limit=201", "limit=two"} {
		id := wsID(34)
		if q != "cursor="+url.QueryEscape(first.NextCursor) {
			id = wsID(30)
		}

		if code, _, body := runsOf(t, a, g, id, q); code != http.StatusBadRequest ||
			codeOf(t, body) != api.CodeBadRequest {
			t.Errorf("%s of context %s answered %d %s", q, id, code, body)
		}
	}

	// ANOTHER APPLICATION'S CONTEXT, AND A KEY WITHOUT THE CONTEXTS' SCOPE, READ NO RUNS.
	if code, _, body := runsOf(t, a, g, wsID(31), ""); code != http.StatusNotFound ||
		codeOf(t, body) != api.CodeNotFound {
		t.Errorf("another application's context's runs answered %d %s", code, body)
	}

	viewer := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserSessions)
	if code, _, body := runsOf(t, a, viewer, wsID(30), ""); code != http.StatusForbidden {
		t.Errorf("a key without browser:contexts answered %d %s", code, body)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.pages) != asked {
		t.Errorf("a refused request read runs: %+v", c.pages[asked:])
	}
}

// A CONTEXT'S READ SHOWS ITS LAST ADDRESS, ITS SAVER'S (#1565): the session that wrote its READY
// version and the address measured of it; a context with none says nothing of one.
func TestAContextsReadShowsItsLastAddress(t *testing.T) {
	t.Parallel()

	c := newRunsContexts()
	a := contextsAPI(t, c)
	g := keyGrant(t, wsID(7), wsID(8), webauth.ScopeBrowserContexts)

	for id, want := range map[string]*api.BrowserContextEgressResponse{
		wsID(30): {SessionID: wsID(40), State: "measured", Address: "203.0.113.9", MeasuredAt: now.UTC().Format(time.RFC3339)},
		wsID(34): nil,
	} {
		code, body := send(t, a, g, http.MethodGet, "/api/v1/browser/contexts/{id}", "/api/v1/browser/contexts/"+id, "")

		var got api.BrowserContextResponse
		if err := json.Unmarshal(body, &got); code != http.StatusOK || err != nil {
			t.Fatalf("context %s answered %d %s", id, code, body)
		}

		switch {
		case want == nil && got.LastEgress != nil:
			t.Errorf("context %s with no READY version has a last address: %+v", id, got.LastEgress)
		case want != nil && (got.LastEgress == nil || *got.LastEgress != *want):
			t.Errorf("context %s's last address is %+v, want %+v", id, got.LastEgress, want)
		}
	}
}
