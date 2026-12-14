package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const commentMarker = "<!-- billet:pull-request-comment v1 -->"

// commentsStore is a pull request's comments as a fake GitHub keeps them.
type commentsStore struct {
	mu sync.Mutex
	// comments in the order they were made; app is who wrote each, zero a person.
	comments []fakeComment
	next     int64
	posts    int
	patches  []int64
	// listRaw, when set, is answered to a list instead; listStatus, when set, answers every list; and a page of
	// bigAt comments asked is answered past a read's bound.
	listRaw    string
	listStatus int
	listEmpty  bool
	bigAt      int
	sizes      []string
	// writeStatus and writeBody, when set, answer every create and edit.
	writeStatus int
	writeBody   string
	writeHeader http.Header
	// answerID, when set, is the comment a write's answer names.
	answerID int64
	// foreignAnswer makes a write's answer name another App.
	foreignAnswer bool
}

type fakeComment struct {
	id   int64
	app  int64
	body string
}

func (s *commentsStore) handle(t *testing.T, mux *http.ServeMux) {
	t.Helper()

	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Error(err)
		}
	}
	record := func(c fakeComment) map[string]any {
		app, id := c.app, c.id
		if s.foreignAnswer {
			app = 99
		}
		if s.answerID != 0 {
			id = s.answerID
		}

		return map[string]any{"id": id, "body": c.body, "performed_via_github_app": map[string]any{"id": app}}
	}
	body := func(r *http.Request) string {
		var in struct{ Body string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}

		return in.Body
	}
	authorised := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+mintedTok || r.PathValue("id") != strconv.Itoa(fakeRepoID) {
			w.WriteHeader(http.StatusUnauthorized)

			return false
		}

		return true
	}
	refused := func(w http.ResponseWriter) bool {
		if s.writeStatus == 0 {
			return false
		}
		for k, v := range s.writeHeader {
			w.Header()[k] = v
		}
		w.WriteHeader(s.writeStatus)
		if _, err := w.Write([]byte(s.writeBody)); err != nil {
			t.Error(err)
		}

		return true
	}

	mux.HandleFunc("POST /repositories/{id}/issues/{number}/comments", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !authorised(w, r) {
			return
		}
		s.posts++
		if refused(w) {
			return
		}
		s.next++
		c := fakeComment{id: 1000 + s.next, app: 7, body: body(r)}
		s.comments = append(s.comments, c)
		reply(w, http.StatusCreated, record(c))
	})
	mux.HandleFunc("PATCH /repositories/{id}/issues/comments/{comment}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !authorised(w, r) {
			return
		}
		id, _ := strconv.ParseInt(r.PathValue("comment"), 10, 64) //nolint:errcheck // a bad id matches nothing.
		s.patches = append(s.patches, id)
		if refused(w) {
			return
		}
		for i := range s.comments {
			if s.comments[i].id == id {
				s.comments[i].body = body(r)
				reply(w, http.StatusOK, record(s.comments[i]))

				return
			}
		}
		reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	})
	mux.HandleFunc("GET /repositories/{id}/issues/{number}/comments", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !authorised(w, r) {
			return
		}
		s.sizes = append(s.sizes, r.URL.Query().Get("per_page"))
		if s.listStatus != 0 {
			w.WriteHeader(s.listStatus)
			if s.listEmpty {
				return
			}
			if _, err := w.Write([]byte(`{"message":"Resource not accessible by integration"}`)); err != nil {
				t.Error(err)
			}

			return
		}
		if s.bigAt != 0 && r.URL.Query().Get("per_page") == strconv.Itoa(s.bigAt) {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte(`[{"body":"` + strings.Repeat("x", 2<<20) + `"}]`)); err != nil {
				t.Error(err)
			}

			return
		}
		if s.listRaw != "" {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte(s.listRaw)); err != nil {
				t.Error(err)
			}

			return
		}
		list := []any{}
		for _, c := range s.comments {
			entry := map[string]any{"id": c.id, "body": c.body}
			if c.app != 0 {
				entry["performed_via_github_app"] = map[string]any{"id": c.app}
			}
			list = append(list, entry)
		}
		reply(w, http.StatusOK, list)
	})
}

// commentsFake is a comments App (id 7) against a fake GitHub holding store's comments.
func commentsFake(t *testing.T, store *commentsStore) (*workspacesFake, CommentsApp) {
	t.Helper()

	f := newWorkspacesFake(t)
	f.minted = func(repoID int64) map[string]any {
		return map[string]any{
			"token": mintedTok, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			"permissions":          map[string]any{"pull_requests": "write", "metadata": "read"},
			"repository_selection": "selected",
			"repositories":         []any{map[string]any{"id": repoID, "full_name": "acme/widgets"}},
		}
	}

	mux := http.NewServeMux()
	mux.Handle("/", f.handler())
	store.handle(t, mux)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return f, NewCommentsAppAt(srv.URL, OrganizationTarget("acme"), 7, 42, testAppKey())
}

func open(t *testing.T, c CommentsApp) *CommentSession {
	t.Helper()

	s, err := c.Open(t.Context(), fakeRepoID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	return s
}

// A SESSION'S TOKEN REACHES ITS ONE REPOSITORY AND MAY WRITE PULL REQUESTS ALONE, and is revoked when it closes.
func TestASessionsTokenIsItsOwnAndRevoked(t *testing.T) {
	t.Parallel()

	store := &commentsStore{}
	f, c := commentsFake(t, store)
	s := open(t, c)

	id, err := s.Create(t.Context(), 31, commentMarker+"\nhello")
	if err != nil || id != 1001 || store.posts != 1 {
		t.Fatalf("Create = %d, %v with %d creates; want comment 1001", id, err, store.posts)
	}
	s.Close(t.Context())

	f.mu.Lock()
	asked, revoked := f.asked, slicesClone(f.revokedBearers)
	f.mu.Unlock()
	if got, err := json.Marshal(asked["permissions"]); err != nil || string(got) != `{"pull_requests":"write"}` {
		t.Errorf("the token was minted with %s (%v), want pull_requests write alone", got, err)
	}
	if got, err := json.Marshal(asked["repository_ids"]); err != nil || string(got) != "["+strconv.Itoa(fakeRepoID)+"]" {
		t.Errorf("the token was minted for %s (%v), want the one repository", got, err)
	}
	if len(revoked) != 1 || revoked[0] != mintedTok {
		t.Errorf("the token was revoked %q, want once", revoked)
	}
}

// A REVOCATION GITHUB DID NOT CONFIRM IS ASKED AGAIN at the next Settle, and dropped once it is confirmed.
func TestARevocationNotConfirmedIsAskedAgain(t *testing.T) {
	t.Parallel()

	f, c := commentsFake(t, &commentsStore{})
	f.revokeStatus = http.StatusBadGateway
	open(t, c).Close(t.Context())

	f.revokeStatus = http.StatusNoContent
	c.Settle(t.Context())
	c.Settle(t.Context())

	f.mu.Lock()
	revoked := slicesClone(f.revokedBearers)
	f.mu.Unlock()
	if len(revoked) != 2 {
		t.Errorf("the token's revocation was asked %d times, want twice: refused, then confirmed once", len(revoked))
	}
}

// BILLET'S OWN COMMENT IS FOUND BY THIS APP AND ITS MARKER ALONE, never a person's or another App's; and what
// cannot be told (two of them, a list that is not one, an entry of this App's that cannot be read) is an error,
// never "none".
func TestBilletsCommentIsFoundOrCouldNotTell(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		store *commentsStore
		want  int64
		err   bool
	}{
		"none": {store: &commentsStore{comments: []fakeComment{
			{id: 1, app: 0, body: commentMarker + "\na person's"},
			{id: 2, app: 99, body: commentMarker + "\nanother App's"},
			{id: 3, app: 7, body: "this App's, without the marker"},
		}}},
		"one":                {store: &commentsStore{comments: []fakeComment{{id: 4, app: 7, body: commentMarker}}}, want: 4},
		"two":                {store: &commentsStore{comments: []fakeComment{{id: 5, app: 7, body: commentMarker}, {id: 6, app: 7, body: commentMarker}}}, err: true},
		"null":               {store: &commentsStore{listRaw: `null`}, err: true},
		"not a list":         {store: &commentsStore{listRaw: `{"id": 4}`}, err: true},
		"no id":              {store: &commentsStore{listRaw: `[{"body":"` + commentMarker + `","performed_via_github_app":{"id":7}}]`}, err: true},
		"no body":            {store: &commentsStore{listRaw: `[{"id":4,"performed_via_github_app":{"id":7}}]`}, err: true},
		"a field twice":      {store: &commentsStore{listRaw: `[{"id":4,"id":5,"body":"x"}]`}, err: true},
		"a person's, no app": {store: &commentsStore{listRaw: `[{"id":4,"body":"` + commentMarker + `"}]`}},
		"an App with no id":  {store: &commentsStore{listRaw: `[{"id":4,"body":"` + commentMarker + `","performed_via_github_app":{}}]`}, err: true},
		"a null entry":       {store: &commentsStore{listRaw: `[null]`}, err: true},
	} {
		_, c := commentsFake(t, tc.store)
		found, ok, err := open(t, c).Find(t.Context(), 31, commentMarker)
		switch {
		case tc.err && (err == nil || !errors.Is(err, errNoAnswer)):
			t.Errorf("%s: Find = %+v, %v, %v; want could-not-tell", name, found, ok, err)
		case !tc.err && (err != nil || ok != (tc.want != 0) || found.ID != tc.want):
			t.Errorf("%s: Find = %+v, %v, %v; want %d", name, found, ok, err, tc.want)
		}
	}
}

// AN EDIT'S ANSWER MUST NAME THE COMMENT EDITED, as this App's.
func TestAnEditsAnswerNamesTheCommentEdited(t *testing.T) {
	t.Parallel()

	store := &commentsStore{comments: []fakeComment{{id: 4, app: 7, body: commentMarker}}}
	_, c := commentsFake(t, store)
	if err := open(t, c).Edit(t.Context(), 4, commentMarker+"\nnew"); err != nil || store.comments[0].body != commentMarker+"\nnew" {
		t.Fatalf("Edit = %v, holding %+v", err, store.comments)
	}

	for name, s := range map[string]*commentsStore{
		"another id":    {comments: []fakeComment{{id: 4, app: 7, body: commentMarker}}, answerID: 5},
		"another App's": {comments: []fakeComment{{id: 4, app: 7, body: commentMarker}}, foreignAnswer: true},
	} {
		_, c := commentsFake(t, s)
		if err := open(t, c).Edit(t.Context(), 4, commentMarker); !errors.Is(err, errNoAnswer) {
			t.Errorf("%s: Edit = %v, want could-not-tell", name, err)
		}
	}
}

// GITHUB'S REFUSALS ARE TOLD APART: a 422 naming the body is a verdict on it; a throttle is a throttle, whatever
// its status; a 403 or a 404 is a pull request not reached; any other 422 says nothing of the body.
func TestACommentsRefusalsAreToldApart(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status   int
		body     string
		header   http.Header
		refused  bool
		notReach bool
	}{
		"a body too long, as GitHub answered it on 2026-12-14": {status: 422, body: `{"message":"Validation Failed",` +
			`"errors":[{"resource":"IssueComment","code":"unprocessable","field":"data",` +
			`"message":"Body is too long (maximum is 65536 characters)"}]}`, refused: true},
		"too long, no field": {status: 422, body: `{"errors":[{"resource":"IssueComment","message":"Body is too long"}]}`},
		"too long, another field": {status: 422, body: `{"errors":[{"resource":"IssueComment","field":"title",` +
			`"message":"Body is too long"}]}`},
		"another IssueComment 422": {status: 422, body: `{"message":"Validation Failed","errors":[{"resource":"IssueComment",` +
			`"field":"data","message":"Something else"}]}`},
		"a body too long": {status: 422, body: `{"message":"Validation Failed","errors":[{"field":"body","code":"custom"}]}`,
			refused: true},
		"another 422":              {status: 422, body: `{"message":"Validation Failed","errors":[{"field":"issue"}]}`},
		"locked":                   {status: 403, body: `{"message":"Unable to create comment because issue is locked."}`, notReach: true},
		"a secondary limit":        {status: 403, body: `{"message":"You have exceeded a secondary rate limit."}`},
		"a primary limit":          {status: 403, body: `{"message":"API rate limit exceeded"}`, header: http.Header{"X-Ratelimit-Remaining": {"0"}}},
		"no such pull request":     {status: 404, body: `{"message":"Not Found"}`, notReach: true},
		"a 422 that is a throttle": {status: 422, body: `{"message":"API rate limit exceeded","errors":[{"field":"body"}]}`},
		"a bodyless 404":           {status: 404, notReach: true},
	} {
		_, c := commentsFake(t, &commentsStore{writeStatus: tc.status, writeBody: tc.body, writeHeader: tc.header})
		_, err := open(t, c).Create(t.Context(), 31, commentMarker)
		if err == nil || errors.Is(err, ErrCommentRefused) != tc.refused || errors.Is(err, ErrNoSuchPullRequest) != tc.notReach {
			t.Errorf("%s: %v; want refused %v, not reached %v", name, err, tc.refused, tc.notReach)
		}
	}
}

// NOTHING IS MINTED FOR A REPOSITORY BILLET MAY NOT WRITE: one by no id, or one GitHub says is outside the target.
func TestNothingIsMintedOutsideTheTarget(t *testing.T) {
	t.Parallel()

	f, c := commentsFake(t, &commentsStore{})
	if _, err := c.Open(t.Context(), 0); err == nil || f.workspaceMints.Load() != 0 {
		t.Errorf("no repository: %v with %d mints", err, f.workspaceMints.Load())
	}

	f.repo["full_name"] = "elsewhere/widgets"
	if _, err := c.Open(t.Context(), fakeRepoID); !errors.Is(err, ErrOutsideTarget) || f.workspaceMints.Load() != 0 {
		t.Errorf("a repository outside the target: %v with %d mints", err, f.workspaceMints.Load())
	}
}

// A LIST GITHUB REFUSES IS READ AS A WRITE IS: a 403 that is no throttle is a pull request not reached.
func TestAListRefusedIsAPullRequestNotReached(t *testing.T) {
	t.Parallel()

	_, c := commentsFake(t, &commentsStore{listStatus: http.StatusForbidden})
	if _, _, err := open(t, c).Find(t.Context(), 31, commentMarker); !errors.Is(err, ErrNoSuchPullRequest) {
		t.Errorf("a list's 403 = %v, want a pull request not reached", err)
	}

	// A 404 WITH NO BODY is read by its status, never taken for an answer that carried a credential.
	_, c = commentsFake(t, &commentsStore{listStatus: http.StatusNotFound, listEmpty: true})
	if _, _, err := open(t, c).Find(t.Context(), 31, commentMarker); !errors.Is(err, ErrNoSuchPullRequest) {
		t.Errorf("a list's bodyless 404 = %v, want a pull request not reached", err)
	}
}

// A PAGE LARGER THAN A READ TAKES IS READ AGAIN SMALLER, and billet's comment found all the same.
func TestAPageTooLargeIsReadSmaller(t *testing.T) {
	t.Parallel()

	store := &commentsStore{bigAt: 100, comments: []fakeComment{{id: 4, app: 7, body: commentMarker}}}
	_, c := commentsFake(t, store)
	found, ok, err := open(t, c).Find(t.Context(), 31, commentMarker)
	if err != nil || !ok || found.ID != 4 || strings.Join(store.sizes, ",") != "100,30" {
		t.Errorf("Find = %+v, %v, %v, asking pages of %v; want 4 found in pages of 30 after one of 100", found, ok, err,
			store.sizes)
	}
}

// SETTLE DROPS AN EXPIRED TOKEN WITHOUT ASKING, and keeps every one it could not end for the next.
func TestSettleDropsWhatExpiredAndKeepsTheRest(t *testing.T) {
	t.Parallel()

	f, c := commentsFake(t, &commentsStore{})
	// THE FAKE ENDS ONLY A TOKEN IT ISSUED, as GitHub authenticates a revocation by the token it ends.
	expired := NewRepositoryToken("ghs_expired", time.Now().Add(-time.Minute), fakeRepoID, "acme/widgets")
	live := NewRepositoryToken(mintedTok, time.Now().Add(time.Hour), fakeRepoID, "acme/widgets")
	c.owe(expired, live)

	f.revokeStatus = http.StatusBadGateway
	c.Settle(t.Context())
	f.revokeStatus = http.StatusNoContent
	c.Settle(t.Context())
	c.Settle(t.Context())

	f.mu.Lock()
	revoked := slicesClone(f.revokedBearers)
	f.mu.Unlock()
	if strings.Join(revoked, ",") != mintedTok+","+mintedTok {
		t.Errorf("revocations asked %v; want the live token twice, refused then confirmed, and the expired never", revoked)
	}
}

// A SESSION NEVER RENDERS ITS TOKEN, whatever prints it.
func TestASessionRendersNoToken(t *testing.T) {
	t.Parallel()

	_, c := commentsFake(t, &commentsStore{})
	s := open(t, c)
	for _, got := range []string{fmt.Sprintf("%v %+v %#v %s", s, s, s, s), fmt.Sprint([]*CommentSession{s}), fmt.Sprint([]CommentSession{*s})} {
		if strings.Contains(got, mintedTok) {
			t.Errorf("a session rendered its token: %s", got)
		}
	}
}

// A REVOCATION SETTLE DID NOT ASK GOES AHEAD OF ONE THAT FAILED, so one slow revocation never holds every pass.
func TestSettleAsksFirstWhatItDidNotAsk(t *testing.T) {
	t.Parallel()

	f, c := commentsFake(t, &commentsStore{})
	c.settle = 200 * time.Millisecond
	slow := NewRepositoryToken(mintedTok+"_slow", time.Now().Add(time.Hour), fakeRepoID, "acme/widgets")
	fast := NewRepositoryToken(mintedTok+"_fast", time.Now().Add(time.Hour), fakeRepoID, "acme/widgets")
	f.revokeHook = func(r *http.Request, bearer string) int {
		if bearer == slow.Bearer() {
			<-r.Context().Done()
		}

		return http.StatusNoContent
	}
	c.owe(slow, fast)

	c.Settle(t.Context())
	c.Settle(t.Context())

	f.mu.Lock()
	revoked := slicesClone(f.revokedBearers)
	f.mu.Unlock()
	if len(revoked) < 2 || revoked[0] != slow.Bearer() || revoked[1] != fast.Bearer() {
		t.Errorf("revocations asked %v; want the slow token, then the fast one it left unasked first", revoked)
	}
}
