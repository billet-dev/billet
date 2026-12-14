package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A TERMINAL'S PREFLIGHT ANSWERS THE ATTACH'S OWN DECISION AND OPENS NOTHING: a proved owner's yes,
// each of GitHub's noes, no node wire, another person and a workspace not running, each answered as
// Open answers it, with no stream opened and no binding held.
func TestATerminalsPreflightAnswersTheAttachsDecision(t *testing.T) {
	t.Parallel()

	streams := &attachStreams{}
	a, bindings := anAttach(attachProver{}, streams)
	if refused := a.Check(t.Context(), theOwner(t), previewWS); refused != nil {
		t.Errorf("a proved owner's preflight was refused: %+v", refused)
	}
	bindings.mu.Lock()
	held := len(bindings.bound)
	bindings.mu.Unlock()
	if len(streams.opens) != 0 || held != 0 {
		t.Errorf("a preflight opened %d streams and holds %d bindings; want none", len(streams.opens), held)
	}

	for name, prover := range map[string]attachProver{
		"GitHub refused": {fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved,
			github.ErrNoWriteAccess)},
		"GitHub could not tell": {fmt.Errorf("%w: %w: %w", alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved,
			errors.New("GitHub did not answer"))},
	} {
		a, _ := anAttach(prover, &attachStreams{})
		_, opened := a.Open(t.Context(), theOwner(t), previewWS)
		if checked := a.Check(t.Context(), theOwner(t), previewWS); checked == nil || opened == nil ||
			*checked != *opened {
			t.Errorf("%s: the preflight answered %+v and the open %+v; want the same refusal", name, checked, opened)
		}
	}

	noWire, _ := anAttach(attachProver{}, &attachStreams{})
	noWire.plane, noWire.bindings = nil, nil
	if refused := noWire.Check(t.Context(), theOwner(t), previewWS); refused != refuseAttachNoWire {
		t.Errorf("no node wire: the preflight answered %+v; want not offered", refused)
	}

	other := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "mallory",
		SubjectID: "2002"}, webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
	if refused := a.Check(t.Context(), other, previewWS); refused == nil || refused.Status != http.StatusNotFound {
		t.Errorf("another person's preflight answered %+v; want 404", refused)
	}

	suspended := aRunningPreviewWorkspace()
	suspended.State = workspace.StateSuspended
	a.ops = api.NewWorkspaceOps(attachWorkspaces{ws: suspended})
	if refused := a.Check(t.Context(), theOwner(t), previewWS); refused == nil || refused.Status != http.StatusConflict {
		t.Errorf("a suspended workspace's preflight answered %+v; want 409", refused)
	}
}

// THE PREFLIGHT IS THE EDGE'S ATTACH'S, wired before the edge is built, and one asked of an edge
// whose attach was never built is not offered.
func TestTheWorkspacesTerminalPreflightIsTheEdgesAttach(t *testing.T) {
	t.Parallel()

	if refused := (&edgeWorkspaces{}).Check(t.Context(), theOwner(t), previewWS); refused != refuseTerminalUnbuilt {
		t.Errorf("an unbuilt attach's preflight answered %+v; want not offered", refused)
	}

	body := bodyOfFunc(t, "edge.go", "func serveEdge(")
	set := strings.Index(body, "workspaces.terminal = attach")
	built := strings.Index(body, "edge.New(")
	if set < 0 || built < 0 || built < set {
		t.Errorf("serveEdge sets the preflight's attach at %d and builds the edge at %d; want it set first", set, built)
	}
	if !strings.Contains(bodyOfFunc(t, "edge.go", "func edgeOptions("), "api.WithWorkspaceTerminals(workspaces)") {
		t.Error("edgeOptions does not hand the API the workspaces' preflight")
	}
}

// movingWorkspaces answers its first read with the workspace as it was and every later one with moved,
// as a workspace that moved while its owner was proved.
type movingWorkspaces struct {
	attachWorkspaces

	reads *int
	moved workspace.Workspace
}

func (w movingWorkspaces) Get(context.Context, string) (workspace.Workspace, error) {
	*w.reads++
	if *w.reads > 1 {
		return w.moved, nil
	}

	return w.ws, nil
}

// A PREFLIGHT READS THE WORKSPACE AGAIN AFTER THE OWNER'S PROOF, as an open does before it hands its
// terminal over, and reads its compute as an open does before it binds: a workspace that moved meanwhile,
// and a compute that could not be read, are refused, never answered yes.
func TestATerminalsPreflightReadsAgainAfterTheProof(t *testing.T) {
	t.Parallel()

	a, _ := anAttach(attachProver{}, &attachStreams{})
	moved := aRunningPreviewWorkspace()
	moved.CurrentCompute = "elsewhere"
	reads := 0
	a.ops = api.NewWorkspaceOps(movingWorkspaces{attachWorkspaces: attachWorkspaces{ws: aRunningPreviewWorkspace()},
		reads: &reads, moved: moved})
	if refused := a.Check(t.Context(), theOwner(t), previewWS); refused != refuseAttachMoved {
		t.Errorf("a workspace that moved during the proof: the preflight answered %+v; want moved", refused)
	}

	unread, _ := anAttach(attachProver{}, &attachStreams{})
	ledger, ok := unread.computes.(*previewLedgerFake)
	if !ok {
		t.Fatalf("the computes are %T", unread.computes)
	}
	unread.computes = unreadComputes{ledger}
	if refused := unread.Check(t.Context(), theOwner(t), previewWS); refused != refuseAttachUnread {
		t.Errorf("a compute that could not be read: the preflight answered %+v; want could-not-tell", refused)
	}
}

// unreadComputes is a ledger whose computes cannot be read.
type unreadComputes struct{ *previewLedgerFake }

func (unreadComputes) WorkspaceCompute(context.Context, string) (workspace.Compute, error) {
	return workspace.Compute{}, errors.New("the ledger could not be read")
}

// duringProver runs during as it proves, then answers err: what happens while GitHub is asked.
type duringProver struct {
	during func()
	err    error
}

func (p duringProver) ProveOwner(context.Context, workspace.Workspace, string) error {
	p.during()

	return p.err
}

// switchingWorkspaces answers every read with what *now holds.
type switchingWorkspaces struct {
	attachWorkspaces

	now *workspace.Workspace
}

func (w switchingWorkspaces) Get(context.Context, string) (workspace.Workspace, error) {
	return *w.now, nil
}

// A REFUSAL LEARNT WHILE THE OWNER WAS PROVED IS SAID ONLY TO A PERSON WHO STILL SEES THE WORKSPACE, and a
// move during the proof is refused: each change made by the proof itself, so a read moved before it
// would not see it.
func TestATerminalsPreflightAsksAgainWhatTheProofChanged(t *testing.T) {
	t.Parallel()

	current := aRunningPreviewWorkspace()
	gone := aRunningPreviewWorkspace()
	gone.OwnerID = 3003
	a, _ := anAttach(attachProver{}, &attachStreams{})
	a.ops = api.NewWorkspaceOps(switchingWorkspaces{attachWorkspaces: attachWorkspaces{ws: current}, now: &current})
	a.prover = duringProver{during: func() { current = gone }, err: fmt.Errorf("%w: %w: %w",
		alloc.ErrWorkspaceRefused, workspacectl.ErrNotProved, github.ErrNoWriteAccess)}
	if refused := a.Check(t.Context(), theOwner(t), previewWS); refused == nil || refused.Status != http.StatusNotFound {
		t.Errorf("a person who stopped seeing the workspace as its owner was refused: %+v; want 404", refused)
	}

	moved := aRunningPreviewWorkspace()
	moved.CurrentCompute = "elsewhere"
	current = aRunningPreviewWorkspace()
	b, _ := anAttach(attachProver{}, &attachStreams{})
	b.ops = api.NewWorkspaceOps(switchingWorkspaces{attachWorkspaces: attachWorkspaces{ws: current}, now: &current})
	b.prover = duringProver{during: func() { current = moved }}
	if refused := b.Check(t.Context(), theOwner(t), previewWS); refused != refuseAttachMoved {
		t.Errorf("a workspace that moved during the proof: %+v; want moved", refused)
	}
}

// A NO-WIRE REFUSAL IS SAID ONLY TO A PERSON WHO STILL SEES THE WORKSPACE, read again after it.
func TestANoWirePreflightAsksAgainWhoSeesTheWorkspace(t *testing.T) {
	t.Parallel()

	reads := 0
	gone := aRunningPreviewWorkspace()
	gone.OwnerID = 3003
	a, _ := anAttach(attachProver{}, &attachStreams{})
	a.plane, a.bindings = nil, nil
	a.ops = api.NewWorkspaceOps(movingWorkspaces{attachWorkspaces: attachWorkspaces{ws: aRunningPreviewWorkspace()},
		reads: &reads, moved: gone})
	if refused := a.Check(t.Context(), theOwner(t), previewWS); refused == nil || refused.Status != http.StatusNotFound {
		t.Errorf("no node wire, and the person no longer sees it: %+v; want 404", refused)
	}
}
