package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
)

// A pull request's comment, written through a target's comments App (#519). Every request
// names the repository by GitHub's id, never by a name that can be renamed and given to
// another; a session's token reaches that one repository and may write pull requests and
// nothing else, and is revoked when the session closes, a revocation GitHub did not confirm
// asked again until the token expires.
//
// NOT YET MEASURED (#519), so held to fakes until it is: that a token holding only
// `pull_requests: write` may create, edit and list a pull request's issue comments, GitHub's
// limit on a comment's size, and the 422 it answers a body too long with.

var (
	// ErrCommentRefused is GitHub refusing a comment's body itself (a 422 naming the body): a
	// verdict on that body, which sending it again unchanged will not change.
	ErrCommentRefused = errors.New("github: GitHub refused the comment's body")
	// ErrNoSuchPullRequest is a 404 for a pull request's comments, or a 403 that is no throttle
	// (a locked conversation, a permission the App does not hold): the installation does not reach
	// it now. GitHub answers a repository outside its selection and one that does not exist alike.
	ErrNoSuchPullRequest = errors.New("github: the comments App's installation does not reach the pull request")
)

// commentToken is what a session is minted: one repository, pull_requests write, and nothing else.
var commentToken = map[string]string{"pull_requests": "write"}

// maxCommentPages bounds how many pages of a pull request's comments are read for billet's own:
// a pull request past them is could-not-tell, never "none there".
const maxCommentPages = 10

// CommentsApp is a target's comments App: it writes billet's one comment on a pull request.
type CommentsApp struct {
	tokens WorkspaceTokens
	appID  int64
	// pending is every token a session minted that GitHub did not confirm revoked, asked again
	// at every session and every Settle until it is or it expires.
	pending *pendingRevocations
}

type pendingRevocations struct {
	mu     sync.Mutex
	tokens []RepositoryToken
}

// NewCommentsAppAt is a target's comments App on the REST API at base; empty is the real
// GitHub. It holds key and reads nothing until it is asked.
func NewCommentsAppAt(base string, target Target, appID, installationID int64, key AppKey) CommentsApp {
	return CommentsApp{tokens: NewWorkspaceTokensAt(base, target, appID, installationID, key), appID: appID,
		pending: &pendingRevocations{}}
}

// Settle asks again every revocation GitHub did not confirm, dropping a token once it is
// confirmed or has expired.
func (c CommentsApp) Settle(ctx context.Context) {
	if c.pending == nil {
		return
	}

	c.pending.mu.Lock()
	tokens := c.pending.tokens
	c.pending.tokens = nil
	c.pending.mu.Unlock()

	for _, tok := range tokens {
		c.revoke(ctx, tok)
	}
}

// revoke ends tok, keeping it to ask again where GitHub did not confirm it and it has not expired.
func (c CommentsApp) revoke(ctx context.Context, tok RepositoryToken) {
	revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.tokens.request)
	defer cancel()

	if err := c.tokens.Revoke(revoke, tok); err == nil || !c.tokens.now().Before(tok.ExpiresAt()) {
		return
	}

	c.pending.mu.Lock()
	c.pending.tokens = append(c.pending.tokens, tok)
	c.pending.mu.Unlock()
}

// CommentSession is one repository's comments, written with one token for it.
type CommentSession struct {
	app  CommentsApp
	tok  RepositoryToken
	base string
}

// Open reads the repository by its id, its name whatever GitHub says now, holds it inside the
// target, and mints the session's token for it alone. Revocations still owed are asked first.
func (c CommentsApp) Open(ctx context.Context, repositoryID int64) (*CommentSession, error) {
	if c.tokens.workspaceTokensState == nil {
		return nil, errors.New("github: no comments App")
	}
	if repositoryID <= 0 {
		return nil, errors.New("github: a pull request's comments are written by its repository's id")
	}

	c.Settle(ctx)

	repo, err := c.tokens.readRepositoryByID(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, _, err := c.tokens.inScope(repo.FullName); err != nil {
		return nil, err
	}

	tok, err := c.tokens.mint(ctx, repositoryID, repo.FullName, commentToken)
	if err != nil {
		// A REFUSED MINT'S TOKENS ARE OWED THEIR REVOCATION TOO, whatever grant they carry.
		if unrevoked, ok := errors.AsType[*UnrevokedTokens](err); ok {
			for _, t := range unrevoked.Tokens {
				c.revoke(ctx, t)
			}
		}

		return nil, err
	}

	return &CommentSession{app: c, tok: tok, base: fmt.Sprintf("%s/repositories/%d", c.tokens.base, repositoryID)}, nil
}

// Close revokes the session's token, asking again later where GitHub did not confirm it.
func (s *CommentSession) Close(ctx context.Context) { s.app.revoke(ctx, s.tok) }

// FoundComment is billet's comment on a pull request as GitHub holds it.
type FoundComment struct {
	ID   int64
	Body string
}

// Find is the one comment on pull request number this App wrote that opens with marker, and
// whether there is one. Two, an entry of this App's that cannot be told apart (no id or no
// body), a list that is not one, or more comments than are read, are could-not-tell, never "none".
func (s *CommentSession) Find(ctx context.Context, number int64, marker string) (FoundComment, bool, error) {
	if number <= 0 || marker == "" {
		return FoundComment{}, false, errors.New("github: billet's comment is found on a pull request by its marker")
	}

	var (
		found FoundComment
		seen  bool
	)

	for page := 1; page <= maxCommentPages; page++ {
		query := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		status, body, err := getWith(ctx, s.app.tokens.client, s.tok, fmt.Sprintf("%s/issues/%d/comments?%s", s.base,
			number, query.Encode()), "list the pull request's comments")
		if err != nil {
			return FoundComment{}, false, err
		}

		switch status {
		case http.StatusOK:
		case http.StatusNotFound:
			return FoundComment{}, false, ErrNoSuchPullRequest
		default:
			return FoundComment{}, false, unshownRead("list the pull request's comments", status, body)
		}

		// A LIST, AND NOTHING THAT SAYS TWO THINGS: `null` decodes to no comments, which would
		// read as none and create a second.
		if repeatsAKey(body) || !bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
			return FoundComment{}, false, fmt.Errorf("%w: the pull request's comments were not one list", errNoAnswer)
		}

		var comments []commentRecord
		if err := json.Unmarshal(body, &comments); err != nil {
			return FoundComment{}, false, fmt.Errorf("%w: the pull request's comments were not a list", errNoAnswer)
		}
		for _, cm := range comments {
			switch {
			case cm.App == nil || cm.App.ID == nil:
				// NO APP SAYS IT WROTE IT: a person's, never billet's.
				continue
			case *cm.App.ID != s.app.appID:
				continue
			case cm.ID == nil || *cm.ID <= 0 || cm.Body == nil:
				return FoundComment{}, false, fmt.Errorf("%w: a comment this App wrote could not be read", errNoAnswer)
			case !strings.HasPrefix(*cm.Body, marker):
				continue
			case seen:
				return FoundComment{}, false, fmt.Errorf("%w: the pull request holds two of billet's comments", errNoAnswer)
			}
			found, seen = FoundComment{ID: *cm.ID, Body: *cm.Body}, true
		}
		if len(comments) < 100 {
			return found, seen, nil
		}
	}

	return FoundComment{}, false, fmt.Errorf("%w: the pull request has more comments than are read for billet's own",
		errNoAnswer)
}

// Edit replaces the body of the comment id, which GitHub's answer must name as this App's, by id.
func (s *CommentSession) Edit(ctx context.Context, id int64, body string) error {
	if id <= 0 {
		return errors.New("github: a comment is edited by its id")
	}

	got, err := s.send(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", s.base, id), body, "edit the comment")
	if err != nil {
		return err
	}
	if got != id {
		return fmt.Errorf("%w: the answer to an edit named another comment", errNoAnswer)
	}

	return nil
}

// Create writes body as a new comment on pull request number and answers its id.
func (s *CommentSession) Create(ctx context.Context, number int64, body string) (int64, error) {
	if number <= 0 {
		return 0, errors.New("github: a comment is created on a pull request by its number")
	}

	return s.send(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", s.base, number), body, "create the comment")
}

// send creates or edits a comment with body and answers its id, as GitHub's answer names it.
func (s *CommentSession) send(ctx context.Context, method, endpoint, body, operation string) (int64, error) {
	sent, err := json.Marshal(struct {
		Body string `json:"body"`
	}{body})
	if err != nil {
		return 0, err
	}

	status, header, answer, err := exchange(ctx, s.app.tokens.client, s.app.tokens.request, method, endpoint,
		s.tok.Bearer(), sent)
	if err != nil {
		return 0, fmt.Errorf("github: %s: %w", operation, err)
	}
	if carries(answer, s.tok.Bearer()) {
		return 0, fmt.Errorf("%w: the answer to %s carried its credential", errNoAnswer, operation)
	}

	switch {
	case status == http.StatusOK && method == http.MethodPatch, status == http.StatusCreated && method == http.MethodPost:
		return s.ownComment(answer, operation)
	case throttled(status, header, answer):
		return 0, fmt.Errorf("github: %s: %w", operation, unshownAPIError(status, header, answer,
			"the answer to a comment's write is not shown"))
	case status == http.StatusUnprocessableEntity && refusesBody(answer):
		return 0, fmt.Errorf("%w: %s: HTTP %d", ErrCommentRefused, operation, status)
	case status == http.StatusNotFound, status == http.StatusForbidden:
		return 0, fmt.Errorf("%w: %s: HTTP %d", ErrNoSuchPullRequest, operation, status)
	default:
		return 0, fmt.Errorf("github: %s: %w", operation, unshownAPIError(status, header, answer,
			"the answer to a comment's write is not shown"))
	}
}

// throttled reports a throttle by its status, its headers or its message, as every other read classifies one.
func throttled(status int, header http.Header, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return false
	}

	return unshownAPIError(status, header, body, "").RateLimited
}

// refusesBody reports a 422 whose errors name the body field: GitHub's refusal of what was said,
// not of where. Anything else a 422 says decides nothing about the body.
func refusesBody(answer []byte) bool {
	var out struct {
		Errors []struct {
			Field string `json:"field"`
		} `json:"errors"`
	}
	if json.Unmarshal(answer, &out) != nil {
		return false
	}
	for _, e := range out.Errors {
		if e.Field == "body" {
			return true
		}
	}

	return false
}

// ownComment is the id of the comment an answer names, which must be this App's.
func (s *CommentSession) ownComment(answer []byte, operation string) (int64, error) {
	if repeatsAKey(answer) {
		return 0, fmt.Errorf("%w: the answer to %s names a field twice", errNoAnswer, operation)
	}

	var out commentRecord
	if err := json.Unmarshal(answer, &out); err != nil || out.ID == nil || *out.ID <= 0 {
		return 0, fmt.Errorf("%w: the answer to %s named no comment", errNoAnswer, operation)
	}
	if out.App == nil || out.App.ID == nil || *out.App.ID != s.app.appID {
		return 0, fmt.Errorf("%w: the answer to %s named a comment this App did not write", errNoAnswer, operation)
	}

	return *out.ID, nil
}

// commentRecord is what is read of a comment.
type commentRecord struct {
	ID   *int64  `json:"id"`
	Body *string `json:"body"`
	App  *struct {
		ID *int64 `json:"id"`
	} `json:"performed_via_github_app"`
}
