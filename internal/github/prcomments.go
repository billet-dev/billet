package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// A pull request's comment, written through a target's comments App (#519). Every request
// names the repository by GitHub's id, never by a name that can be renamed and given to
// another; the token each write is made with reaches that one repository and may write
// pull requests and nothing else, and is revoked as soon as the write is answered.
//
// NOT YET MEASURED (#519), so held to fakes until it is: that a token holding only
// `pull_requests: write` may create, edit and list a pull request's issue comments, and
// GitHub's limit on a comment's size.

var (
	// ErrCommentRefused is GitHub refusing a comment for what it is or where it goes (422, or
	// a 403 that is no throttle: a body too large, a conversation locked): a verdict on that
	// body, which asking again unchanged will not change.
	ErrCommentRefused = errors.New("github: GitHub refused the comment")
	// ErrNoSuchPullRequest is a 404 for a pull request's comments: the installation does not
	// reach the repository, or it has no such pull request. GitHub answers both alike.
	ErrNoSuchPullRequest = errors.New("github: no such pull request reached by the comments App's installation " +
		"(GitHub answers 404 both for one outside its selection and for one that does not exist)")
)

// commentToken is what a comment is written with: one repository, pull_requests write, and
// nothing else.
var commentToken = map[string]string{"pull_requests": "write"}

// maxCommentPages bounds how many pages of a pull request's comments are read for billet's own:
// a pull request past them is could-not-tell, never "none there".
const maxCommentPages = 10

// CommentsApp is a target's comments App: it writes billet's one comment on a pull request.
type CommentsApp struct {
	tokens WorkspaceTokens
	appID  int64
}

// NewCommentsAppAt is a target's comments App on the REST API at base; empty is the real
// GitHub. It holds key and reads nothing until it is asked.
func NewCommentsAppAt(base string, target Target, appID, installationID int64, key AppKey) CommentsApp {
	return CommentsApp{tokens: NewWorkspaceTokensAt(base, target, appID, installationID, key), appID: appID}
}

// CommentAsk is billet's comment on one pull request: its body, which opens with marker, and the
// id of the comment billet recorded writing there, zero when it recorded none.
type CommentAsk struct {
	RepositoryID int64
	Number       int
	Body, Marker string
	CommentID    int64
}

// WriteComment writes ask's body as billet's comment on its pull request and answers the
// comment's id. A comment recorded is edited; one recorded and gone, or none recorded, is
// first looked for among the comments this App wrote there that open with the marker, so a
// comment created and never recorded is edited rather than written a second time; only a pull
// request holding none is commented on anew.
func (c CommentsApp) WriteComment(ctx context.Context, ask CommentAsk) (int64, error) {
	if c.tokens.workspaceTokensState == nil {
		return 0, errors.New("github: no comments App")
	}
	if ask.RepositoryID <= 0 || ask.Number <= 0 || ask.Marker == "" || !strings.HasPrefix(ask.Body, ask.Marker) {
		return 0, errors.New("github: a comment is written on a pull request by its repository's id and number, " +
			"its body opening with its marker")
	}

	// THE REPOSITORY BY ITS ID, its name now read from GitHub, held inside the target.
	repo, err := c.tokens.readRepositoryByID(ctx, ask.RepositoryID)
	if err != nil {
		return 0, err
	}
	if _, _, err := c.tokens.inScope(repo.FullName); err != nil {
		return 0, err
	}

	tok, err := c.tokens.mint(ctx, ask.RepositoryID, repo.FullName, commentToken)
	if err != nil {
		return 0, err
	}

	// REVOKED WHATEVER THE WRITE ANSWERED, under a context of its own.
	defer func() {
		revoke, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.tokens.request)
		defer cancel()

		_ = c.tokens.Revoke(revoke, tok) //nolint:errcheck // an hour's token it could not revoke expires.
	}()

	repoBase := fmt.Sprintf("%s/repositories/%d", c.tokens.base, ask.RepositoryID)

	if ask.CommentID > 0 {
		id, err := c.send(ctx, tok, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", repoBase, ask.CommentID),
			ask.Body, "edit the comment")
		if !errors.Is(err, errCommentGone) {
			return id, err
		}
	}

	found, err := c.findOwn(ctx, tok, repoBase, ask)
	if err != nil {
		return 0, err
	}
	if found > 0 {
		id, err := c.send(ctx, tok, http.MethodPatch, fmt.Sprintf("%s/issues/comments/%d", repoBase, found), ask.Body,
			"edit the comment")
		if errors.Is(err, errCommentGone) {
			return 0, fmt.Errorf("%w: the comment found was gone when it was edited", errNoAnswer)
		}

		return id, err
	}

	id, err := c.send(ctx, tok, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", repoBase, ask.Number), ask.Body,
		"create the comment")
	if errors.Is(err, errCommentGone) {
		return 0, ErrNoSuchPullRequest
	}

	return id, err
}

// errCommentGone is a 404 to a write: the comment edited, or the pull request created on, is not there.
var errCommentGone = errors.New("github: not found")

// send creates or edits a comment with body and answers its id, as GitHub's answer names it.
func (c CommentsApp) send(ctx context.Context, tok RepositoryToken, method, endpoint, body, operation string,
) (int64, error) {
	sent, err := json.Marshal(struct {
		Body string `json:"body"`
	}{body})
	if err != nil {
		return 0, err
	}

	status, header, answer, err := exchange(ctx, c.tokens.client, c.tokens.request, method, endpoint, tok.Bearer(), sent)
	if err != nil {
		return 0, fmt.Errorf("github: %s: %w", operation, err)
	}
	if carries(answer, tok.Bearer()) {
		return 0, fmt.Errorf("%w: the answer to %s carried its credential", errNoAnswer, operation)
	}

	switch {
	case status == http.StatusOK && method == http.MethodPatch, status == http.StatusCreated && method == http.MethodPost:
		return c.ownComment(answer, operation)
	case status == http.StatusNotFound:
		return 0, errCommentGone
	case status == http.StatusUnprocessableEntity,
		status == http.StatusForbidden && !throttledBy(header) && saysWhy(answer):
		return 0, fmt.Errorf("%w: %s: HTTP %d", ErrCommentRefused, operation, status)
	default:
		return 0, fmt.Errorf("github: %s: %w", operation, unshownAPIError(status, header, answer,
			"the answer to a comment's write is not shown"))
	}
}

// ownComment is the id of the comment an answer names, which must be this App's.
func (c CommentsApp) ownComment(answer []byte, operation string) (int64, error) {
	if repeatsAKey(answer) {
		return 0, fmt.Errorf("%w: the answer to %s names a field twice", errNoAnswer, operation)
	}

	var out commentRecord
	if err := json.Unmarshal(answer, &out); err != nil || out.ID == nil || *out.ID <= 0 {
		return 0, fmt.Errorf("%w: the answer to %s named no comment", errNoAnswer, operation)
	}
	if !out.byApp(c.appID) {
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

func (r commentRecord) byApp(appID int64) bool {
	return r.App != nil && r.App.ID != nil && *r.App.ID == appID
}

// findOwn is the comment on ask's pull request this App wrote that opens with ask's marker, or
// zero for none. A pull request with more comments than maxCommentPages pages is could-not-tell,
// and so is one holding two.
func (c CommentsApp) findOwn(ctx context.Context, tok RepositoryToken, repoBase string, ask CommentAsk) (int64, error) {
	var found int64

	for page := 1; page <= maxCommentPages; page++ {
		query := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		status, body, err := getWith(ctx, c.tokens.client, tok, fmt.Sprintf("%s/issues/%d/comments?%s", repoBase,
			ask.Number, query.Encode()), "list the pull request's comments")
		if err != nil {
			return 0, err
		}

		switch status {
		case http.StatusOK:
		case http.StatusNotFound:
			return 0, ErrNoSuchPullRequest
		default:
			return 0, unshownRead("list the pull request's comments", status, body)
		}
		if repeatsAKey(body) {
			return 0, fmt.Errorf("%w: the pull request's comments name a field twice", errNoAnswer)
		}

		var comments []commentRecord
		if err := json.Unmarshal(body, &comments); err != nil {
			return 0, fmt.Errorf("%w: the pull request's comments were not a list", errNoAnswer)
		}
		for _, cm := range comments {
			if cm.ID == nil || cm.Body == nil || !cm.byApp(c.appID) || !strings.HasPrefix(*cm.Body, ask.Marker) {
				continue
			}
			if found > 0 {
				return 0, fmt.Errorf("%w: the pull request holds two of billet's comments", errNoAnswer)
			}
			found = *cm.ID
		}
		if len(comments) < 100 {
			return found, nil
		}
	}

	return 0, fmt.Errorf("%w: the pull request has more comments than are read for billet's own", errNoAnswer)
}
