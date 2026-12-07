package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// HeadChanges is what a repository's default branch says of a golden built at a commit
// (#1588): its head now, and the files that changed from that commit to it.
type HeadChanges struct {
	// RepositoryID and Repository are the repository the read's token was minted for.
	RepositoryID int64
	Repository   string
	// NotModified is GitHub's answer that the head is the one whose tag was given: nothing
	// else is read.
	NotModified bool
	// Head is the default branch's whole commit, and ETag GitHub's tag for that answer, which
	// the next read sends.
	Head, ETag string
	// Compared says the golden's commit was compared with Head, which it is unless the two
	// are the same commit or no commit was given.
	Compared bool
	// Files are the paths changed from the golden's commit to Head, a renamed file by both its
	// names, complete only when Truncated is false.
	Files []string
	// Truncated is a comparison that cannot say every file that changed: GitHub listed as many
	// as it lists (maxCompareFiles), or its answer is past what billet reads, or the head is
	// not ahead of the golden's commit, whose side of the history a comparison never lists.
	Truncated bool
	// TruncatedWhy says which of those it was, in billet's words.
	TruncatedWhy string
}

// ErrRepositoryMoved is a repository whose name now names another repository than the one
// asked by its id: renamed or transferred. An answer, and one a poll does not ask again.
var ErrRepositoryMoved = errors.New("github: the repository's name now names another repository")

// maxCompareFiles is how many files GitHub lists in one comparison, with nothing saying it
// stopped there, and none on a later page (measured 2026-12-07 on golang/go's
// go1.21.0...go1.22.0: 300 files, page 2 listing none).
const maxCompareFiles = 300

// maxCompareResponse bounds a comparison's answer: 300 files with their patches answered 0.98
// MB at one commit a page (measured 2026-12-07); an answer past this lists more than billet
// reads, and says the golden is stale as a truncated list does.
const maxCompareResponse = 16 << 20

// ChangesSince reads repository's default branch through a build token it mints for the read
// and revokes after it, by the repository's id, which must be repositoryID: its head, asked
// on etag (empty asks plainly), and, once it is not base, the files changed from base to it.
//
// THREE ANSWERS, NEVER TWO: GitHub's 304 is NotModified; a head and a comparison GitHub
// answered whole are what changed, Truncated where they cannot be all of it; anything else is
// could-not-tell (Undecided), a 404 included, never a repository with nothing changed.
func (w WorkspaceTokens) ChangesSince(ctx context.Context, repository string, repositoryID int64,
	base, etag string,
) (HeadChanges, error) {
	if w.workspaceTokensState == nil {
		return HeadChanges{}, errNoWorkspacesApp
	}

	if _, _, err := w.inScope(repository); err != nil {
		return HeadChanges{}, err
	}

	if base != "" && !commitSHA.MatchString(base) {
		return HeadChanges{}, fmt.Errorf("github: a golden's commit is forty hexadecimal digits, not %s",
			boundedText(base))
	}

	tok, err := w.MintBuildToken(ctx, repository)
	if err != nil {
		return HeadChanges{}, err
	}

	defer func() {
		//nolint:errcheck // a revocation not confirmed lives out its hour in this process alone
		w.Revoke(context.WithoutCancel(ctx), tok)
	}()

	if tok.RepositoryID != repositoryID {
		return HeadChanges{}, fmt.Errorf("%w: %s is repository %d now, and its golden is %d's", ErrRepositoryMoved,
			boundedText(repository), tok.RepositoryID, repositoryID)
	}

	// EVERY READ BY THE ID THE TOKEN WAS MINTED FOR, never the name.
	prefix := fmt.Sprintf("%s/repositories/%d", w.base, tok.RepositoryID)
	out := HeadChanges{RepositoryID: tok.RepositoryID, Repository: tok.Repository}

	out.Head, out.ETag, out.NotModified, err = w.conditionalHead(ctx, tok, prefix, etag)
	if err != nil || out.NotModified || base == "" || base == out.Head {
		if err != nil {
			return HeadChanges{}, err
		}

		return answeredChanges(ctx, out)
	}

	out.Compared = true

	if err := w.compare(ctx, tok, prefix, base, &out); err != nil {
		return HeadChanges{}, err
	}

	return answeredChanges(ctx, out)
}

// answeredChanges is changes as ChangesSince's answer, or the caller's own error once it gave
// up.
func answeredChanges(ctx context.Context, changes HeadChanges) (HeadChanges, error) {
	if err := ctx.Err(); err != nil {
		return HeadChanges{}, err
	}

	return changes, nil
}

// conditionalHead is the default branch's head commit and GitHub's tag for it, or GitHub's
// answer that it is still the one etag tagged: the sha media type answers the forty digits
// alone, tagged with them (measured 2026-12-07: ETag "<sha>", and 304 to If-None-Match). A
// 304 to an installation's token spends none of its rate limit, where a plain read spends one
// (measured 2026-12-07 on billet-testbed/ws-proof-a, TestLiveGoldenChanges): a poll of an
// unchanged head spends its token's resolution, mint and revocation, and nothing for the head.
func (w WorkspaceTokens) conditionalHead(ctx context.Context, tok RepositoryToken, prefix, etag string,
) (string, string, bool, error) {
	const operation = "read the default branch's head"

	var extra http.Header
	if etag != "" {
		extra = http.Header{"If-None-Match": {etag}}
	}

	status, header, body, err := exchangeBounded(ctx, w.client, w.request, http.MethodGet, prefix+"/commits/HEAD",
		tok.Bearer(), nil, "application/vnd.github.sha", extra, maxPolicyResponse)
	if err != nil {
		return "", "", false, fmt.Errorf("github: %s: %w", operation, err)
	}

	switch {
	case status == http.StatusNotModified && etag != "":
		return "", "", true, nil
	case status == http.StatusOK && commitSHA.Match(body):
		return string(body), boundedETag(header.Get("ETag")), false, nil
	case status == http.StatusOK:
		return "", "", false, fmt.Errorf("%w: github: %s answered no whole commit", errNoAnswer, operation)
	default:
		// THE ANSWER IS SCANNED BEFORE ANY OF IT IS KEPT, as every read with a token is.
		if len(body) > 0 && (carries(body, tok.Bearer()) || w.proof.carriesCredential(body)) {
			return "", "", false, fmt.Errorf("%w: github: %s: the answer carried the request's credential, so "+
				"it is not read", errNoAnswer, operation)
		}

		return "", "", false, unshown(operation, status, header, body)
	}
}

// boundedETag is an entity tag worth sending back: a short printable one, else none, so the
// next read asks plainly.
func boundedETag(tag string) string {
	if tag == "" || len(tag) > 128 || strings.ContainsFunc(tag, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return ""
	}

	return tag
}

// compare reads the files changed from base to changes.Head into changes.
func (w WorkspaceTokens) compare(ctx context.Context, tok RepositoryToken, prefix, base string,
	changes *HeadChanges,
) error {
	operation := "compare the golden's commit with the default branch's head"

	// ONE COMMIT A PAGE: the files are listed on the first page whatever its size, and a
	// commit's record is most of what the rest of the answer spends.
	endpoint := fmt.Sprintf("%s/compare/%s...%s?per_page=1", prefix, base, changes.Head)

	status, header, body, err := exchangeBounded(ctx, w.client, w.request, http.MethodGet, endpoint, tok.Bearer(),
		nil, "", nil, maxCompareResponse)

	switch {
	case errors.Is(err, errResponseTooLarge) && status == http.StatusOK:
		changes.Truncated = true
		changes.TruncatedWhy = fmt.Sprintf("GitHub's comparison was past the %d bytes billet reads",
			maxCompareResponse)

		return nil
	case err != nil:
		return fmt.Errorf("github: %s: %w", operation, err)
	}

	if len(body) > 0 && (carries(body, tok.Bearer()) || w.proof.carriesCredential(body)) {
		return fmt.Errorf("%w: github: %s: the answer carried the request's credential, so it is not read",
			errNoAnswer, operation)
	}

	if status != http.StatusOK {
		return unshown(operation, status, header, body)
	}

	if repeatsAKey(body) {
		return fmt.Errorf("%w: github: %s: the answer names a field twice, or is not one document", errNoAnswer,
			operation)
	}

	var doc struct {
		Status *string `json:"status"`
		Files  []*struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		} `json:"files"`
	}

	if err := json.Unmarshal(body, &doc); err != nil || doc.Status == nil || doc.Files == nil ||
		slices.Contains(doc.Files, nil) {
		return fmt.Errorf("%w: github: %s: the answer is not a comparison", errNoAnswer, operation)
	}

	switch *doc.Status {
	case "ahead", "identical":
	case "behind", "diverged":
		// A COMPARISON LISTS ONLY THE HEAD'S SIDE of the history since the two met (measured
		// 2026-12-07: go1.22.0...go1.21.0 listed 40 files, the other way 300 and more), so what
		// the golden's own side held and the head no longer does is not in it.
		changes.Truncated = true
		changes.TruncatedWhy = "the default branch's head is not ahead of the golden's commit, so a comparison " +
			"cannot list what its history no longer holds"

		return nil
	default:
		return fmt.Errorf("%w: github: %s: the comparison's status is not one billet knows", errNoAnswer, operation)
	}

	for _, f := range doc.Files {
		if f.Filename == "" {
			return fmt.Errorf("%w: github: %s: a changed file has no name", errNoAnswer, operation)
		}

		changes.Files = append(changes.Files, f.Filename)
		if f.PreviousFilename != "" {
			changes.Files = append(changes.Files, f.PreviousFilename)
		}
	}

	if len(doc.Files) >= maxCompareFiles {
		changes.Truncated = true
		changes.TruncatedWhy = fmt.Sprintf("GitHub lists at most %d changed files, and listed as many",
			maxCompareFiles)
	}

	return nil
}
