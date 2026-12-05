package app

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/schedulectl"
	"github.com/junioryono/billet/internal/workspace"
)

// publishPlane answers one publish stream with answer, or refuses it with refused, recording
// the open it was asked.
type publishPlane struct {
	answer  string
	refused error
	opened  []nodeapi.StreamOpen
	nodes   []string
}

func (p *publishPlane) OpenNodeStream(_ context.Context, node string, open nodeapi.StreamOpen) (io.ReadWriteCloser,
	error,
) {
	p.opened, p.nodes = append(p.opened, open), append(p.nodes, node)

	if p.refused != nil {
		return nil, p.refused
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
		{name: "its git failing", push: true, answer: answer(guestcheckout.Publish{
			State: guestcheckout.PublishRefused, Why: guestcheckout.PublishGit}),
			want: schedulectl.PublishAnswer{Told: true, Refused: schedule.PublishGit}},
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
