package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A pull request's comment, written through a target's comments App (#519). Every request
// names the repository by GitHub's id, never by a name that can be renamed and given to
// another; a session's token reaches that one repository and may write pull requests and
// nothing else, and is revoked when the session closes, a revocation GitHub did not confirm
// asked again until the token expires.
//
// MEASURED 2026-12-14 on the test organization (docs/reference/records/pull-request-comments.md): a
// token holding only `pull_requests: write` creates, edits and lists a pull request's issue comments,
// each naming the App; a body of 262,144 characters is accepted and one of 262,145 refused with a 422
// that refusesBody reads.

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

// maxCommentsRead bounds how many of a pull request's comments are read for billet's own: a pull
// request past them is could-not-tell, never "none there".
const maxCommentsRead = 1000

// commentPageSizes are the page sizes a list is read in, each tried in turn where a page is larger
// than a read takes, within maxCommentsRead whatever the size.
var commentPageSizes = []int{100, 30, 10}

// settleBound is how long one Settle asks GitHub again, across every token it holds.
const settleBound = 30 * time.Second

// CommentsApp is a target's comments App: it writes billet's one comment on a pull request.
type CommentsApp struct {
	tokens WorkspaceTokens
	appID  int64
	// pending is every token a session minted that GitHub did not confirm revoked, asked again
	// at every Settle until it is or it expires.
	pending *pendingRevocations
	// settle bounds one Settle: settleBound, but for a test.
	settle time.Duration
}

type pendingRevocations struct {
	mu     sync.Mutex
	tokens []RepositoryToken
}

// NewCommentsAppAt is a target's comments App on the REST API at base; empty is the real
// GitHub. It holds key and reads nothing until it is asked.
func NewCommentsAppAt(base string, target Target, appID, installationID int64, key AppKey) CommentsApp {
	return CommentsApp{tokens: NewWorkspaceTokensAt(base, target, appID, installationID, key), appID: appID,
		pending: &pendingRevocations{}, settle: settleBound}
}

// NewCommentsAppFromBroker is a target's comments App whose key a token broker holds (ADR-025's
// amendment, #2149): its reads go through the broker's read token at base (empty is the real
// GitHub), and a comment's token is the broker's.
func NewCommentsAppFromBroker(base string, target Target, appID, installationID int64,
	broker SecondAppBroker,
) CommentsApp {
	return CommentsApp{tokens: NewWorkspaceTokensFromBroker(base, target, appID, installationID, broker),
		appID: appID, pending: &pendingRevocations{}, settle: settleBound}
}

// Settle asks again every revocation GitHub did not confirm, within settleBound and ctx: a token
// expired is dropped before anything is asked, one confirmed is dropped, and every other one, asked
// or not, is kept for the next Settle. It never holds a stop longer than its bound.
func (c CommentsApp) Settle(ctx context.Context) {
	if c.pending == nil {
		return
	}

	c.pending.mu.Lock()
	tokens := c.pending.tokens
	c.pending.tokens = nil
	c.pending.mu.Unlock()

	bounded, cancel := context.WithTimeout(ctx, c.settle)
	defer cancel()

	// THOSE NOT ASKED GO AHEAD OF THOSE THAT FAILED, so one slow revocation never holds every pass.
	var unasked, failed []RepositoryToken
	for _, tok := range tokens {
		switch {
		case !c.tokens.now().Before(tok.ExpiresAt()):
		case bounded.Err() != nil:
			unasked = append(unasked, tok)
		case c.tokens.Revoke(bounded, tok) != nil:
			failed = append(failed, tok)
		}
	}

	c.owe(append(unasked, failed...)...)
}

// owe keeps tokens whose revocation GitHub did not confirm, and has not expired, for the next Settle.
func (c CommentsApp) owe(tokens ...RepositoryToken) {
	if len(tokens) == 0 {
		return
	}

	c.pending.mu.Lock()
	c.pending.tokens = append(c.pending.tokens, tokens...)
	c.pending.mu.Unlock()
}

// revoke ends tok once, on a context of its own bounded by one request, keeping it for the next
// Settle where GitHub did not confirm it.
func (c CommentsApp) revoke(ctx context.Context, tok RepositoryToken) {
	revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.tokens.request)
	defer cancel()

	if err := c.tokens.Revoke(revoke, tok); err != nil && c.tokens.now().Before(tok.ExpiresAt()) {
		c.owe(tok)
	}
}

// CommentSession is one repository's comments, written with one token for it.
type CommentSession struct {
	app  CommentsApp
	tok  RepositoryToken
	base string
}

// Open reads the repository by its id, its name whatever GitHub says now, holds it inside the
// target, and mints the session's token for it alone.
func (c CommentsApp) Open(ctx context.Context, repositoryID int64) (*CommentSession, error) {
	if c.tokens.workspaceTokensState == nil {
		return nil, errors.New("github: no comments App")
	}
	if repositoryID <= 0 {
		return nil, errors.New("github: a pull request's comments are written by its repository's id")
	}

	repo, err := c.tokens.readRepositoryByID(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, _, err := c.tokens.inScope(repo.FullName); err != nil {
		return nil, err
	}

	tok, err := c.tokens.mintFor(ctx, repositoryID, repo.FullName, PurposeComment)
	if err != nil {
		// A REFUSED MINT'S TOKENS ARE OWED THEIR REVOCATION TOO, whatever grant they carry.
		if unrevoked, ok := errors.AsType[*UnrevokedTokens](err); ok {
			c.owe(unrevoked.Tokens...)
		}

		return nil, err
	}

	return &CommentSession{app: c, tok: tok, base: fmt.Sprintf("%s/repositories/%d", c.tokens.base, repositoryID)}, nil
}

// Close revokes the session's token, asking again later where GitHub did not confirm it.
func (s CommentSession) Close(ctx context.Context) { s.app.revoke(ctx, s.tok) }

// redacted is the session as it may be shown: every method is on a value receiver, so a session
// printed by value or by pointer never reaches its token.
func (s CommentSession) redacted() string { return "github.CommentSession{" + s.tok.redacted() + "}" }

// String redacts the session's token.
func (s CommentSession) String() string { return s.redacted() }

// GoString covers %#v.
func (s CommentSession) GoString() string { return s.redacted() }

// Format makes every verb safe.
func (s CommentSession) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, s.redacted()); err != nil {
		return
	}
}

// FoundComment is billet's comment on a pull request as GitHub holds it.
type FoundComment struct {
	ID   int64
	Body string
}

// Find is the one comment on pull request number this App wrote that opens with marker, and
// whether there is one. Two, an entry that cannot be told apart (null, an App's without an id, one
// of this App's without an id or a body), a list that is not one, or more comments than are read,
// are could-not-tell, never "none". A page larger than a read takes is read again smaller.
func (s CommentSession) Find(ctx context.Context, number int64, marker string) (FoundComment, bool, error) {
	if number <= 0 || marker == "" {
		return FoundComment{}, false, errors.New("github: billet's comment is found on a pull request by its marker")
	}

	var err error
	for _, size := range commentPageSizes {
		var (
			found FoundComment
			seen  bool
		)
		found, seen, err = s.find(ctx, number, marker, size)
		if !errors.Is(err, errResponseTooLarge) {
			return found, seen, err
		}
	}

	return FoundComment{}, false, err
}

// find is Find reading pages of size comments.
func (s CommentSession) find(ctx context.Context, number int64, marker string, size int) (FoundComment, bool, error) {
	var (
		found FoundComment
		seen  bool
		read  int
	)

	for page := 1; ; page++ {
		query := url.Values{"per_page": {strconv.Itoa(size)}, "page": {strconv.Itoa(page)}}
		status, header, body, err := exchange(ctx, s.app.tokens.client, s.app.tokens.request, http.MethodGet,
			fmt.Sprintf("%s/issues/%d/comments?%s", s.base, number, query.Encode()), s.tok.Bearer(), nil)
		if err != nil {
			return FoundComment{}, false, fmt.Errorf("github: list the pull request's comments: %w", err)
		}
		if len(body) > 0 && carries(body, s.tok.Bearer()) {
			return FoundComment{}, false, fmt.Errorf("%w: the pull request's comments carried their credential",
				errNoAnswer)
		}
		if status != http.StatusOK {
			return FoundComment{}, false, commentError("list the pull request's comments", status, header, body)
		}

		// A LIST, AND NOTHING THAT SAYS TWO THINGS: `null` decodes to no comments, which would
		// read as none and create a second.
		if repeatsAKey(body) || !bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
			return FoundComment{}, false, fmt.Errorf("%w: the pull request's comments were not one list", errNoAnswer)
		}

		var comments []*commentRecord
		if err := json.Unmarshal(body, &comments); err != nil {
			return FoundComment{}, false, fmt.Errorf("%w: the pull request's comments were not a list", errNoAnswer)
		}
		for _, cm := range comments {
			switch {
			case cm == nil:
				return FoundComment{}, false, fmt.Errorf("%w: a comment was null", errNoAnswer)
			case cm.App == nil:
				// NO APP SAYS IT WROTE IT: a person's, never billet's.
				continue
			case cm.App.ID == nil || *cm.App.ID <= 0:
				return FoundComment{}, false, fmt.Errorf("%w: a comment's App could not be read", errNoAnswer)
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
		read += len(comments)
		if read > maxCommentsRead {
			return FoundComment{}, false, fmt.Errorf("%w: the pull request has more comments than are read for "+
				"billet's own", errNoAnswer)
		}
		if len(comments) < size {
			return found, seen, nil
		}
		if read == maxCommentsRead {
			return FoundComment{}, false, fmt.Errorf("%w: the pull request has more comments than are read for "+
				"billet's own", errNoAnswer)
		}
	}
}

// Edit replaces the body of the comment id, which GitHub's answer must name as this App's, by id.
func (s CommentSession) Edit(ctx context.Context, id int64, body string) error {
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
func (s CommentSession) Create(ctx context.Context, number int64, body string) (int64, error) {
	if number <= 0 {
		return 0, errors.New("github: a comment is created on a pull request by its number")
	}

	return s.send(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", s.base, number), body, "create the comment")
}

// send creates or edits a comment with body and answers its id, as GitHub's answer names it.
func (s CommentSession) send(ctx context.Context, method, endpoint, body, operation string) (int64, error) {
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
	if len(answer) > 0 && carries(answer, s.tok.Bearer()) {
		return 0, fmt.Errorf("%w: the answer to %s carried its credential", errNoAnswer, operation)
	}

	if status == http.StatusOK && method == http.MethodPatch || status == http.StatusCreated && method == http.MethodPost {
		return s.ownComment(answer, operation)
	}

	return 0, commentError(operation, status, header, answer)
}

// commentError is the one reading of GitHub's refusal of a comment's read or write: a throttle, by its
// headers or its message at whatever status, first, since a throttle says nothing of the body or the
// pull request; then a 422 naming the body, a verdict on it; then a 403 or a 404, a pull request not
// reached; anything else, GitHub's error. Nothing of the answer is quoted.
func commentError(operation string, status int, header http.Header, answer []byte) error {
	api := unshownAPIError(status, header, answer, "GitHub's answer about a comment is not shown")
	switch {
	case api.RateLimited || status == http.StatusTooManyRequests:
		api.RateLimited = true

		return fmt.Errorf("github: %s: %w", operation, api)
	case status == http.StatusUnprocessableEntity && refusesBody(answer):
		return fmt.Errorf("%w: %s: HTTP %d", ErrCommentRefused, operation, status)
	case status == http.StatusNotFound, status == http.StatusForbidden:
		return fmt.Errorf("%w: %s: HTTP %d", ErrNoSuchPullRequest, operation, status)
	default:
		return fmt.Errorf("github: %s: %w", operation, api)
	}
}

// refusesBody reports a 422 that refuses the comment's body itself, as GitHub answered one on
// 2026-12-14 for a body of 262,145 characters (one of 262,144 was accepted): an error of resource
// IssueComment, field "data", whose message begins "Body is too long". A 422 naming the field "body"
// is taken as one too. Anything else a 422 says decides nothing about the body.
func refusesBody(answer []byte) bool {
	var out struct {
		Errors []struct {
			Resource string `json:"resource"`
			Field    string `json:"field"`
			Message  string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(answer, &out) != nil {
		return false
	}
	for _, e := range out.Errors {
		if e.Field == "body" || e.Resource == "IssueComment" && e.Field == "data" &&
			strings.HasPrefix(e.Message, "Body is too long") {
			return true
		}
	}

	return false
}

// ownComment is the id of the comment an answer names, which must be this App's.
func (s CommentSession) ownComment(answer []byte, operation string) (int64, error) {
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
