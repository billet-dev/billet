package github

import (
	"encoding/json"
	"errors"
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
	// comments in the order they were made; app is who wrote each.
	comments []fakeComment
	next     int64
	posts    int
	patches  []int64
	bearers  []string
	// postStatus, when set, answers every create.
	postStatus int
	// foreignAnswer makes a write's answer name another App.
	foreignAnswer bool
}

type fakeComment struct {
	id   int64
	app  int64
	body string
}

func (s *commentsStore) record(c fakeComment) map[string]any {
	app := c.app
	if s.foreignAnswer {
		app = 99
	}

	return map[string]any{"id": c.id, "body": c.body, "performed_via_github_app": map[string]any{"id": app}}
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
	body := func(r *http.Request) string {
		var in struct{ Body string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}

		return in.Body
	}
	authorised := func(w http.ResponseWriter, r *http.Request) bool {
		s.bearers = append(s.bearers, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+mintedTok || r.PathValue("id") != strconv.Itoa(fakeRepoID) {
			w.WriteHeader(http.StatusForbidden)

			return false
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
		if s.postStatus != 0 {
			reply(w, s.postStatus, map[string]any{"message": "Validation Failed"})

			return
		}
		s.next++
		c := fakeComment{id: 1000 + s.next, app: 7, body: body(r)}
		s.comments = append(s.comments, c)
		reply(w, http.StatusCreated, s.record(c))
	})
	mux.HandleFunc("PATCH /repositories/{id}/issues/comments/{comment}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !authorised(w, r) {
			return
		}
		id, _ := strconv.ParseInt(r.PathValue("comment"), 10, 64) //nolint:errcheck // a bad id matches nothing.
		s.patches = append(s.patches, id)
		for i := range s.comments {
			if s.comments[i].id == id {
				s.comments[i].body = body(r)
				reply(w, http.StatusOK, s.record(s.comments[i]))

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
		list := []any{}
		for _, c := range s.comments {
			list = append(list, map[string]any{"id": c.id, "body": c.body,
				"performed_via_github_app": map[string]any{"id": c.app}})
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

func commentAsk(id int64) CommentAsk {
	return CommentAsk{RepositoryID: fakeRepoID, Number: 31, Marker: commentMarker, Body: commentMarker + "\nhello",
		CommentID: id}
}

// A PULL REQUEST'S FIRST COMMENT IS CREATED with a token for its one repository that may write pull requests
// and nothing else, revoked once the write is answered.
func TestAFirstCommentIsCreatedWithATokenOfItsOwn(t *testing.T) {
	t.Parallel()

	store := &commentsStore{}
	f, c := commentsFake(t, store)

	id, err := c.WriteComment(t.Context(), commentAsk(0))
	if err != nil || id != 1001 {
		t.Fatalf("WriteComment = %d, %v; want comment 1001", id, err)
	}
	if store.posts != 1 || len(store.patches) != 0 || store.comments[0].body != commentMarker+"\nhello" {
		t.Errorf("%d creates and %v edits, holding %+v; want one create", store.posts, store.patches, store.comments)
	}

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

// A COMMENT IS NEVER WRITTEN TWICE: a recorded one is edited; a recorded one gone, or one never recorded, is
// found first among this App's own comments opening with the marker, and edited; another App's comment, and
// this App's without the marker, are never taken for it.
func TestACommentIsEditedWhereverItIsFound(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		held     []fakeComment
		recorded int64
		edited   []int64
	}{
		"recorded": {held: []fakeComment{{id: 500, app: 7, body: commentMarker + "\nold"}}, recorded: 500,
			edited: []int64{500}},
		"recorded and gone, found again": {held: []fakeComment{
			{id: 501, app: 99, body: commentMarker + "\nanother App's"},
			{id: 502, app: 7, body: "this App's, without the marker"},
			{id: 503, app: 7, body: commentMarker + "\nold"},
		}, recorded: 400, edited: []int64{400, 503}},
		"never recorded": {held: []fakeComment{{id: 504, app: 7, body: commentMarker + "\nold"}}, edited: []int64{504}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := &commentsStore{comments: tc.held}
			_, c := commentsFake(t, store)

			id, err := c.WriteComment(t.Context(), commentAsk(tc.recorded))
			want := tc.edited[len(tc.edited)-1]
			if err != nil || id != want {
				t.Fatalf("WriteComment = %d, %v; want %d", id, err, want)
			}
			if store.posts != 0 || len(store.patches) != len(tc.edited) || store.patches[len(store.patches)-1] != want {
				t.Errorf("%d creates and edits %v; want edits %v and no create", store.posts, store.patches, tc.edited)
			}
			for _, cm := range store.comments {
				if cm.id != want && strings.HasSuffix(cm.body, "hello") {
					t.Errorf("comment %d was written over", cm.id)
				}
			}
		})
	}
}

// WHAT CANNOT BE TOLD WRITES NOTHING: two of this App's comments with the marker, an answer naming another
// App's comment, or a refusal of the body, each without a create, and the token still revoked.
func TestACommentNotToldWritesNothing(t *testing.T) {
	t.Parallel()

	two := &commentsStore{comments: []fakeComment{{id: 1, app: 7, body: commentMarker}, {id: 2, app: 7, body: commentMarker}}}
	f, c := commentsFake(t, two)
	if _, err := c.WriteComment(t.Context(), commentAsk(0)); !errors.Is(err, errNoAnswer) || two.posts != 0 ||
		len(two.patches) != 0 {
		t.Errorf("two of billet's comments: %v, %d creates, edits %v", err, two.posts, two.patches)
	}
	f.mu.Lock()
	revoked := len(f.revokedBearers)
	f.mu.Unlock()
	if revoked != 1 {
		t.Errorf("the token was revoked %d times after a write not made, want once", revoked)
	}

	foreign := &commentsStore{foreignAnswer: true}
	_, c = commentsFake(t, foreign)
	if _, err := c.WriteComment(t.Context(), commentAsk(0)); !errors.Is(err, errNoAnswer) {
		t.Errorf("an answer naming another App's comment: %v", err)
	}

	refused := &commentsStore{postStatus: http.StatusUnprocessableEntity}
	_, c = commentsFake(t, refused)
	if _, err := c.WriteComment(t.Context(), commentAsk(0)); !errors.Is(err, ErrCommentRefused) {
		t.Errorf("a 422: %v, want a refusal of the comment", err)
	}

	missing := &commentsStore{postStatus: http.StatusNotFound}
	_, c = commentsFake(t, missing)
	if _, err := c.WriteComment(t.Context(), commentAsk(0)); !errors.Is(err, ErrNoSuchPullRequest) {
		t.Errorf("a 404 to the create: %v, want no such pull request", err)
	}
}

// NOTHING IS MINTED FOR A COMMENT BILLET MAY NOT WRITE: a body without its marker, a repository by no id, or
// one GitHub says is outside the target.
func TestNothingIsMintedForACommentBilletMayNotWrite(t *testing.T) {
	t.Parallel()

	for name, ask := range map[string]CommentAsk{
		"no marker":       {RepositoryID: fakeRepoID, Number: 31, Marker: commentMarker, Body: "hello"},
		"no repository":   {Number: 31, Marker: commentMarker, Body: commentMarker},
		"no pull request": {RepositoryID: fakeRepoID, Marker: commentMarker, Body: commentMarker},
	} {
		f, c := commentsFake(t, &commentsStore{})
		if _, err := c.WriteComment(t.Context(), ask); err == nil || f.workspaceMints.Load() != 0 {
			t.Errorf("%s: %v with %d mints", name, err, f.workspaceMints.Load())
		}
	}

	f, c := commentsFake(t, &commentsStore{})
	f.repo["full_name"] = "elsewhere/widgets"
	if _, err := c.WriteComment(t.Context(), commentAsk(0)); !errors.Is(err, ErrOutsideTarget) || f.workspaceMints.Load() != 0 {
		t.Errorf("a repository outside the target: %v with %d mints", err, f.workspaceMints.Load())
	}
}
