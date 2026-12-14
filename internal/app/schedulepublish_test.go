package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/schedulectl"
	"github.com/billet-dev/billet/internal/workspace"
)

// publishPlane answers one publish stream with answer, or refuses it with refused, recording
// the open it was asked.
type publishPlane struct {
	answer  string
	stream  io.ReadWriteCloser
	refused error
	opened  []nodeapi.StreamOpen
	nodes   []string
	// given is how long each open had left of its context.
	given []time.Duration
}

func (p *publishPlane) OpenNodeStream(ctx context.Context, node string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	p.opened, p.nodes = append(p.opened, open), append(p.nodes, node)

	if deadline, ok := ctx.Deadline(); ok {
		p.given = append(p.given, time.Until(deadline))
	} else {
		p.given = append(p.given, 0)
	}

	if p.refused != nil {
		return nil, p.refused
	}

	if p.stream != nil {
		return p.stream, nil
	}

	return struct {
		io.Reader
		io.Writer
		io.Closer
	}{strings.NewReader(p.answer), io.Discard, io.NopCloser(nil)}, nil
}

// publishComputes is the ledger's one compute.
type publishComputes struct{}

func (publishComputes) WorkspaceCompute(_ context.Context, id string) (workspace.Compute, error) {
	return workspace.Compute{ID: id, Node: "fc-1"}, nil
}

// A RUN'S PUBLISH IS ASKED OF ITS WORKSPACE'S CURRENT COMPUTE ON ITS NODE, AS A PUBLISH STREAM
// NAMING THE BRANCH AND WHETHER IT IS PUSHED, AND THE GUEST'S ANSWER READ IN THE RUN'S WORDS
// (#1321): its commit, a refusal that says what the checkout is, or could-not-tell.
func TestARunsPublishIsAskedOfItsWorkspacesGuest(t *testing.T) {
	t.Parallel()

	head := strings.Repeat("ab", 20)
	answer := func(p guestcheckout.Publish) string {
		raw, err := guestcheckout.EncodePublish(p)
		if err != nil {
			t.Fatal(err)
		}

		return string(raw)
	}

	ws := workspace.Workspace{ID: "ws-1", State: workspace.StateRunning, CurrentCompute: "cmp-1"}

	for _, tc := range []struct {
		name   string
		answer string
		push   bool
		want   schedulectl.PublishAnswer
	}{
		{name: "a head", answer: answer(guestcheckout.Publish{State: guestcheckout.PublishHead, Head: head}),
			want: schedulectl.PublishAnswer{Told: true, Head: head}},
		{name: "a push", push: true, answer: answer(guestcheckout.Publish{State: guestcheckout.PublishPushed, Head: head}),
			want: schedulectl.PublishAnswer{Told: true, Head: head}},
		{name: "rejected", push: true, answer: answer(guestcheckout.Publish{State: guestcheckout.PublishRefused,
			Why: guestcheckout.PublishRejected}), want: schedulectl.PublishAnswer{Told: true, Refused: schedule.PublishRejected}},
		{name: "laid out to send it elsewhere", push: true, answer: answer(guestcheckout.Publish{
			State: guestcheckout.PublishRefused, Why: guestcheckout.PublishLayout}),
			want: schedulectl.PublishAnswer{Told: true, Refused: schedule.PublishLayout}},
		{name: "a credential GitHub refused", push: true, answer: answer(guestcheckout.Publish{
			State: guestcheckout.PublishRefused, Why: guestcheckout.PublishAuth}),
			want: schedulectl.PublishAnswer{Told: true, Refused: schedule.PublishAuth}},
		{name: "GitHub's own rule", push: true, answer: answer(guestcheckout.Publish{
			State: guestcheckout.PublishRefused, Why: guestcheckout.PublishRemoteRefused}),
			want: schedulectl.PublishAnswer{Told: true, Refused: schedule.PublishRemoteRefused}},
		{name: "its git failing, which may have landed", push: true, answer: answer(guestcheckout.Publish{
			State: guestcheckout.PublishRefused, Why: guestcheckout.PublishGit})},
		{name: "no checkout mounted", answer: answer(guestcheckout.Publish{State: guestcheckout.PublishRefused,
			Why: guestcheckout.PublishNoCheckout})},
		{name: "a guest that does not take it", answer: answer(guestcheckout.Publish{State: guestcheckout.PublishRefused,
			Why: guestcheckout.PublishRequest}), want: schedulectl.PublishAnswer{Told: true,
			Refused: schedule.PublishGoldenTooOld}},
		{name: "the network", push: true, answer: answer(guestcheckout.Publish{State: guestcheckout.PublishRefused,
			Why: guestcheckout.PublishNetwork})},
		{name: "a push under way", push: true, answer: answer(guestcheckout.Publish{State: guestcheckout.PublishRefused,
			Why: guestcheckout.PublishBusy})},
		{name: "a branch that moved", answer: answer(guestcheckout.Publish{State: guestcheckout.PublishRefused,
			Why: guestcheckout.PublishNotBranch})},
		{name: "a report, an older guest's answer", answer: `{"state":"unread","why":"request"}` + "\n"},
		{name: "nothing", answer: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			plane := &publishPlane{answer: tc.answer}
			s := schedulePublishes{computes: publishComputes{}, plane: plane}

			ask := s.Head
			if tc.push {
				ask = s.Push
			}

			if got := ask(t.Context(), ws, "billet/fix"); got != tc.want {
				t.Errorf("the publish answered %+v, want %+v", got, tc.want)
			}

			want := nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePublish, Compute: "cmp-1", Branch: "billet/fix",
				Push: tc.push}
			if len(plane.opened) != 1 || plane.opened[0] != want || plane.nodes[0] != "fc-1" {
				t.Errorf("the plane was asked %+v on %q, want %+v on fc-1", plane.opened, plane.nodes, want)
			}
		})
	}
}

// A NODE OR A GOLDEN TOO OLD TO PUBLISH IS SAID FOR GOOD; ANY OTHER REFUSAL OF THE STREAM IS
// COULD-NOT-TELL; AND A WORKSPACE NOT RUNNING IS ASKED NOTHING.
func TestAPublishsStreamRefusalsAreReadByTheirCodes(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "ws-1", State: workspace.StateRunning, CurrentCompute: "cmp-1"}

	for refused, want := range map[error]schedulectl.PublishAnswer{
		fmt.Errorf("node fc-1: %w: old", nodeplane.ErrChannelTooOld): {Told: true, Refused: schedule.PublishNodeTooOld},
		fmt.Errorf("node fc-1: %w", nodeplane.ErrStreamUnknownKind):  {Told: true, Refused: schedule.PublishNodeTooOld},
		fmt.Errorf("node fc-1: %w", nodeplane.ErrStreamGoldenTooOld): {Told: true, Refused: schedule.PublishGoldenTooOld},
		fmt.Errorf("node fc-1: %w", nodeplane.ErrStreamUnavailable):  {},
		fmt.Errorf("node fc-1: %w", nodeplane.ErrStreamNoListener):   {},
		fmt.Errorf("node fc-1: %w", nodeplane.ErrStreamNotRunning):   {},
		fmt.Errorf("node fc-1: %w", nodeplane.ErrStreamNotFound):     {},
		fmt.Errorf("node fc-1: %w", nodeplane.ErrStreamNotPermitted): {},
	} {
		plane := &publishPlane{refused: refused}

		if got := (schedulePublishes{computes: publishComputes{}, plane: plane}).Push(t.Context(), ws,
			"billet/fix"); got != want {
			t.Errorf("a stream refused %v answered %+v, want %+v", refused, got, want)
		}
	}

	stopped, uncomputed := ws, ws
	stopped.State, uncomputed.CurrentCompute = workspace.StateSuspended, ""

	for name, w := range map[string]workspace.Workspace{"suspended": stopped, "on no compute": uncomputed} {
		plane := &publishPlane{}

		if got := (schedulePublishes{computes: publishComputes{}, plane: plane}).Push(t.Context(), w,
			"billet/fix"); got != (schedulectl.PublishAnswer{}) || len(plane.opened) != 0 {
			t.Errorf("a workspace %s answered %+v after %d opens", name, got, len(plane.opened))
		}
	}
}

// A GUEST THAT NEVER ANSWERS IS COULD-NOT-TELL WITHIN THE ASK'S BOUND: the stream is closed
// under it, so the controller's publish never waits on the guest past it.
func TestAPublishAGuestNeverAnswersEndsWithItsBound(t *testing.T) {
	t.Parallel()

	near, far := net.Pipe()
	t.Cleanup(func() { _ = far.Close() })

	ws := workspace.Workspace{ID: "ws-1", State: workspace.StateRunning, CurrentCompute: "cmp-1"}
	plane := &publishPlane{stream: near}
	s := schedulePublishes{computes: publishComputes{}, plane: plane}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	got := make(chan schedulectl.PublishAnswer, 1)

	go func() { got <- s.Push(ctx, ws, "billet/fix") }()

	select {
	case a := <-got:
		if a != (schedulectl.PublishAnswer{}) || len(plane.opened) != 1 {
			t.Errorf("a guest that never answered was read as %+v after %d opens", a, len(plane.opened))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a publish waited on a guest that never answers past its bound")
	}
}

// THE PLANE'S READ OF A PUBLISH IS BOUNDED BY ITSELF, past the guest's own bound, whatever its
// caller's context: what holds a run's publish to its attempt.
func TestThePlanesReadOfAPublishIsBounded(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: "ws-1", State: workspace.StateRunning, CurrentCompute: "cmp-1"}
	plane := &publishPlane{answer: ""}

	_ = (schedulePublishes{computes: publishComputes{}, plane: plane}).Push(t.Context(), ws, "billet/fix")

	want := guestcheckout.PublishAnswerBound + 5*time.Second
	if len(plane.given) != 1 || plane.given[0] > want || plane.given[0] < want-5*time.Second {
		t.Errorf("the plane's read was given %v, want about %s", plane.given, want)
	}
}

// pullsAccess answers GitHub's reads and opens as it is given, recording what it was asked.
type pullsAccess struct {
	state   github.BranchState
	err     error
	opened  github.OpenedPullRequest
	reqs    []github.WorkspaceRequest
	asks    []github.PullRequestAsk
	reads   []string
	commit  string
	commits github.RunCommits
}

func (p *pullsAccess) CommitOf(_ context.Context, repository string, repositoryID int64, ref string,
) (string, error) {
	p.reads = append(p.reads, fmt.Sprintf("%s %d at %q", repository, repositoryID, ref))

	return p.commit, p.err
}

func (p *pullsAccess) RunCommitsOf(_ context.Context, repository string, repositoryID int64, start, branch string,
) (github.RunCommits, error) {
	p.reads = append(p.reads, fmt.Sprintf("%s %d %s...%s", repository, repositoryID, start, branch))

	return p.commits, p.err
}

func (p *pullsAccess) BranchState(_ context.Context, repository string, repositoryID int64, branch string,
) (github.BranchState, error) {
	p.reads = append(p.reads, fmt.Sprintf("%s %d %s", repository, repositoryID, branch))

	return p.state, p.err
}

func (p *pullsAccess) OpenPullRequest(_ context.Context, req github.WorkspaceRequest, ask github.PullRequestAsk,
) (github.OpenedPullRequest, error) {
	p.reqs, p.asks = append(p.reqs, req), append(p.asks, ask)

	return p.opened, p.err
}

// WHAT GITHUB SAYS OF A RUN'S BRANCH IS CARRIED WHOLE INTO THE CONTROLLER'S WORDS, AND ANYTHING
// IT COULD NOT ANSWER IS UNKNOWN (#1321).
func TestGitHubsWordOnARunsBranchIsCarriedWhole(t *testing.T) {
	t.Parallel()

	head := strings.Repeat("ab", 20)

	for _, tc := range []struct {
		state github.BranchState
		err   error
		want  schedulectl.PullRequest
	}{
		{state: github.BranchState{Pushed: true, Head: head, PRNumber: 7, PRURL: "https://github.com/acme/api/pull/7",
			PROpen: true, DefaultBranch: "main"}, want: schedulectl.PullRequest{Pushed: schedule.Pushed, Head: head,
			Number: 7, URL: "https://github.com/acme/api/pull/7", Open: true, DefaultBranch: "main"}},
		{state: github.BranchState{DefaultBranch: "trunk"},
			want: schedulectl.PullRequest{Pushed: schedule.NotPushed, DefaultBranch: "trunk"}},
		{err: errors.New("GitHub answered 502"), state: github.BranchState{Pushed: true, Head: head},
			want: schedulectl.PullRequest{Pushed: schedule.Unknown}},
	} {
		access := &pullsAccess{state: tc.state, err: tc.err}

		if got := (schedulePulls{access: access}).Find(t.Context(), "acme/api", 42, "billet/fix"); got != tc.want {
			t.Errorf("GitHub's %+v (%v) was carried as %+v, want %+v", tc.state, tc.err, got, tc.want)
		}

		if len(access.reads) != 1 || access.reads[0] != "acme/api 42 billet/fix" {
			t.Errorf("GitHub was asked %q", access.reads)
		}
	}
}

// BILLET'S OPEN PROVES THE RUN'S OWNER BY GITHUB'S IDS, AND EACH OF GITHUB'S ANSWERS IS READ IN
// THE CONTROLLER'S WORDS: its 201 the pull request opened, its 422s and an owner it no longer
// lets write said for good, anything else could-not-tell.
func TestBilletsOpenIsReadInTheControllersWords(t *testing.T) {
	t.Parallel()

	ask := schedulectl.OpenAsk{Repository: "acme/api", RepositoryID: 42, OwnerID: 1001, OrganisationID: 77,
		Head: "billet/fix", Base: "release", Title: "nightly: billet/fix", Body: "billet opened this"}

	for _, tc := range []struct {
		opened github.OpenedPullRequest
		err    error
		want   schedulectl.Opened
	}{
		{opened: github.OpenedPullRequest{Number: 50, URL: "https://github.com/acme/api/pull/50", Base: "release"},
			want: schedulectl.Opened{Told: true, Number: 50, URL: "https://github.com/acme/api/pull/50"}},
		{err: fmt.Errorf("open: %w", github.ErrPullRequestExists), want: schedulectl.Opened{Told: true, Exists: true}},
		{err: fmt.Errorf("open: %w", github.ErrNoCommitsBetween),
			want: schedulectl.Opened{Told: true, Refused: schedule.PublishNoCommits}},
		{err: fmt.Errorf("open: %w", github.ErrHeadIsBase),
			want: schedulectl.Opened{Told: true, Refused: schedule.PublishBaseBranch}},
		{err: fmt.Errorf("prove: %w", github.ErrNoWriteAccess),
			want: schedulectl.Opened{Told: true, Refused: schedule.PublishNoWriteAccess}},
		{err: errors.New("GitHub answered 502")},
	} {
		access := &pullsAccess{opened: tc.opened, err: tc.err}

		if got := (schedulePulls{access: access}).Open(t.Context(), ask); got != tc.want {
			t.Errorf("GitHub's %+v (%v) was read as %+v, want %+v", tc.opened, tc.err, got, tc.want)
		}

		wantReq := github.WorkspaceRequest{Repository: "acme/api", RepositoryID: 42, OrgID: 77, UserID: 1001}
		wantAsk := github.PullRequestAsk{Repository: "acme/api", RepositoryID: 42, Head: "billet/fix", Base: "release",
			Title: "nightly: billet/fix", Body: "billet opened this"}

		if len(access.reqs) != 1 || access.reqs[0] != wantReq || access.asks[0] != wantAsk {
			t.Errorf("GitHub was asked %+v for %+v, want %+v for %+v", access.asks, access.reqs, wantAsk, wantReq)
		}
	}
}

// WHAT GITHUB SAYS OF A RUN'S START AND ITS BRANCH IS CARRIED WHOLE INTO THE CONTROLLER'S WORDS, AND
// ANYTHING IT COULD NOT ANSWER IS COULD-NOT-TELL (#1425).
func TestGitHubsWordOnARunsStartAndCommitsIsCarriedWhole(t *testing.T) {
	t.Parallel()

	start := strings.Repeat("cd", 20)
	access := &pullsAccess{commit: start, commits: github.RunCommits{Status: "ahead", Listed: true,
		Commits: []github.RunCommit{{SHA: strings.Repeat("ef", 20), AuthorEmail: "a@example.com",
			CommitterEmail: "c@example.com", AuthorID: 5, CommitterID: 6}}}}
	pulls := schedulePulls{access: access}

	if got := pulls.StartOf(t.Context(), "acme/api", 42, "release"); got != (schedulectl.Start{Told: true,
		Commit: start}) {
		t.Errorf("GitHub's start was carried as %+v", got)
	}

	head := strings.Repeat("ef", 20)

	got := pulls.Compare(t.Context(), "acme/api", 42, start, head)
	if !got.Told || got.Status != "ahead" || !got.Listed || len(got.Commits) != 1 ||
		got.Commits[0] != (schedulectl.CommitBy{AuthorEmail: "a@example.com", CommitterEmail: "c@example.com",
			AuthorID: 5, CommitterID: 6}) {
		t.Errorf("GitHub's comparison was carried as %+v", got)
	}

	if want := []string{`acme/api 42 at "release"`, "acme/api 42 " + start + "..." + head}; !slices.Equal(
		access.reads, want) {
		t.Errorf("GitHub was asked %q, want %q", access.reads, want)
	}

	failing := schedulePulls{access: &pullsAccess{commit: start, commits: access.commits,
		err: errors.New("GitHub answered 502")}}

	if got := failing.StartOf(t.Context(), "acme/api", 42, ""); got.Told || got.Err == nil {
		t.Errorf("a start GitHub could not answer was carried as %+v, want could-not-tell", got)
	}

	if got := failing.Compare(t.Context(), "acme/api", 42, start, head); got.Told {
		t.Errorf("a comparison GitHub could not answer was carried as %+v, want could-not-tell", got)
	}
}
