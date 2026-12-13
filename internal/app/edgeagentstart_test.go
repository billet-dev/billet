package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/mcp"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// AN OWNER'S START OF AN AGENT IS ASKED OF ITS WORKSPACE'S RUNNING GUEST, THROUGH THE NODE THAT
// RUNS IT, ONCE (#1462), as a restart only when asked: the guest's acceptance answers the identity
// it is carried out under, and every other answer, a relay's refusal among them, is a refusal in
// billet's words from a closed set, never the guest's.
func TestAnOwnersStartIsAskedOfItsGuestThroughItsNode(t *testing.T) {
	t.Parallel()

	running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	computes := checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}
	request := strings.Repeat("5e", 16)

	unsettled := func(why string) string { return `{"state":"unsettled","why":"` + why + `"}` + "\n" }

	const conversation = "0c9e6a52-4b1f-4e8d-9a3c-7f2d1e5b8a60"

	for name, tc := range map[string]struct {
		ws           workspace.Workspace
		restart      bool
		conversation string
		plane        *agentPlane
		want         *api.Refusal
		opens        int
		took         time.Duration
	}{
		"accepted": {ws: running, plane: &agentPlane{answer: `{"state":"accepted","request":"` + request + `"}` + "\n"}, opens: 1},
		// A NEW CONVERSATION (#1526): its id in the open, and an older node or golden said in its own words.
		"a new conversation": {ws: running, restart: true, conversation: conversation,
			plane: &agentPlane{answer: `{"state":"accepted","request":"` + request + `"}` + "\n"}, opens: 1},
		"a new conversation on an older node": {ws: running, conversation: conversation,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrChannelTooOld)}, want: refuseConversationNodeTooOld,
			opens: 1},
		"a new conversation on an older golden": {ws: running, conversation: conversation,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamGoldenTooOld)},
			want:  refuseConversationGuestTooOld, opens: 1},
		"a restart":  {ws: running, restart: true, plane: &agentPlane{answer: `{"state":"accepted","request":"` + request + `"}` + "\n"}, opens: 1},
		"starting":   {ws: running, plane: &agentPlane{answer: unsettled("starting")}, want: refuseAgentStarting, opens: 1},
		"settling":   {ws: running, plane: &agentPlane{answer: unsettled("settling")}, want: refuseAgentSettling, opens: 1},
		"restarting": {ws: running, plane: &agentPlane{answer: unsettled("restarting")}, want: refuseAgentRestarting, opens: 1},
		"running":    {ws: running, plane: &agentPlane{answer: unsettled("running")}, want: refuseAgentRunning, opens: 1},
		"no agent":   {ws: running, plane: &agentPlane{answer: unsettled("no_agent")}, want: refuseAgentNone, opens: 1},
		"untold":     {ws: running, plane: &agentPlane{answer: unsettled("agent")}, want: refuseAgentUntold, opens: 1},
		"a guest that predates it": {ws: running, plane: &agentPlane{answer: `{"state":"unread","why":"request"}` + "\n"},
			want: refuseAgentGuestTooOld, opens: 1},
		"an answer of another request": {ws: running, plane: &agentPlane{answer: `{"state":"saved"}` + "\n"},
			want: refuseAgentUntold, opens: 1},
		"malformed": {ws: running, plane: &agentPlane{answer: `{"state":"accepted"}` + "\n"},
			want: refuseAgentUnreached, opens: 1},
		"silent": {ws: running, plane: &agentPlane{silent: true}, want: refuseAgentUnreached, opens: 1,
			took: agentStartWait},
		"no listener in the guest": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNoListener)}, want: refuseAgentNoService,
			opens: 1},
		"an older node": {ws: running, plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrChannelTooOld)},
			want: refuseAgentNodeTooOld, opens: 1},
		"a node that does not know the kind": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamUnknownKind)}, want: refuseAgentNodeTooOld,
			opens: 1},
		"a workspace not proved running yet": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNotRunning)},
			want:  refuseAgentNotYetRunning, opens: 1},
		"an open the node could not carry": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamUnavailable)}, want: refuseAgentUnreached,
			opens: 1},
		"a node that runs no such workspace": {ws: running,
			plane: &agentPlane{err: fmt.Errorf("x: %w", nodeplane.ErrStreamNotFound)}, want: refuseAgentNotRunning,
			opens: 1},
		"suspended": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateSuspended, CurrentCompute: "c1"},
			plane: &agentPlane{}, want: refuseAgentNotRunning},
		"a compute the ledger cannot read": {ws: workspace.Workspace{ID: running.ID, State: workspace.StateRunning,
			CurrentCompute: "gone"}, plane: &agentPlane{}, want: refuseAttachUnread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var forgot []string

				s := &agentStarter{computes: computes, plane: tc.plane,
					forget: func(compute string) { forgot = append(forgot, compute) }}

				begun := time.Now()
				got, err := s.start(t.Context(), tc.ws, tc.restart, tc.conversation)

				// A GUEST THAT NEVER ANSWERS IS LET GO AT THE ASK'S OWN BOUND, past the guest's own.
				if took := time.Since(begun); took != tc.took {
					t.Errorf("the ask took %v, want %v", took, tc.took)
				}

				if tc.want != nil {
					if refused, ok := errors.AsType[*api.Refusal](err); !ok || refused != tc.want || got != "" {
						t.Fatalf("answered %q, %v; want %v", got, err, tc.want)
					}

					// A START WHOSE ANSWER WAS LOST DROPS WHAT WAS KEPT FROM BEFORE IT, as an accepted one
					// does; a start refused keeps it.
					if lost := tc.want == refuseAgentUnreached; lost != (len(forgot) == 1 && forgot[0] == "c1") ||
						!lost && len(forgot) != 0 {
						t.Errorf("a start refused as %q dropped the agent's state kept for %v", tc.want.Message, forgot)
					}
				} else {
					if err != nil || got != request {
						t.Fatalf("answered %q, %v; want %s", got, err, request)
					}

					if len(forgot) != 1 || forgot[0] != "c1" {
						t.Errorf("an accepted start dropped the agent's state kept for %v, want c1", forgot)
					}
				}

				if got := tc.plane.opened(); got != tc.opens {
					t.Fatalf("opened %d streams, want %d", got, tc.opens)
				}

				kind := nodeapi.StreamWorkspaceAgentStart
				if tc.restart {
					kind = nodeapi.StreamWorkspaceAgentRestart
				}

				if tc.opens > 0 && (tc.plane.nodes[0] != "node-7" || tc.plane.opens[0] != (nodeapi.StreamOpen{
					Kind: kind, Compute: "c1", Conversation: tc.conversation})) {
					t.Errorf("opened %+v on %s, want %s of c1 on node-7", tc.plane.opens[0], tc.plane.nodes[0], kind)
				}

				synctest.Wait()
			})
		})
	}
}

// ownerProverOf answers every proof with err, recording what it was asked for.
type ownerProverOf struct {
	err  error
	what []string
}

func (p *ownerProverOf) ProveOwner(_ context.Context, _ workspace.Workspace, what string) error {
	p.what = append(p.what, what)

	return p.err
}

// AN OWNER'S START PROVES THE OWNER AGAIN BEFORE ITS GUEST IS ASKED, as a terminal's open does, in
// an agent's start's words: GitHub's no to the owner is forbidden, said as the owner's to a
// collaborator; GitHub not answering is could-not-tell; an owner never recorded by GitHub's ids has
// no agent started; and a control plane with no wire says so, asking GitHub nothing.
func TestAnOwnersStartProvesTheOwnerFirst(t *testing.T) {
	t.Parallel()

	ws := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
	noWrite := fmt.Errorf("%w: %w", workspacectl.ErrNotProved, github.ErrNoWriteAccess)
	_, a, _ := controllerOver(t)

	for name, tc := range map[string]struct {
		proof  error
		shared bool
		noWire bool
		want   *api.Refusal
	}{
		"proved":                       {},
		"no proof offered":             {proof: workspacectl.ErrNoWriteProof, want: refuseAgentNoProof},
		"the owner may not write":      {proof: noWrite, want: refuseAttachNotProved},
		"the owner, to a collaborator": {proof: noWrite, shared: true, want: refuseAgentOwnerNotProved},
		"GitHub did not answer":        {proof: errors.New("timeout"), want: refuseAttachUnproved},
		"an owner never recorded":      {proof: fmt.Errorf("x: %w", alloc.ErrWorkspaceRefused), want: refuseAgentUnrecorded},
		"no wire":                      {noWire: true, want: refuseAgentNoWire},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prover := &ownerProverOf{err: tc.proof}

			e := &edgeWorkspaces{a: a}
			if !tc.noWire {
				e.agentStart = func(context.Context, workspace.Workspace, bool, string) (string, error) { return "r", nil }
			}

			err := e.proveAgentStart(t.Context(), prover, ws, tc.shared)

			if tc.want == nil {
				if err != nil {
					t.Fatalf("answered %v; want the owner proved", err)
				}
			} else if refused, ok := errors.AsType[*api.Refusal](err); !ok || refused != tc.want {
				t.Fatalf("answered %v; want %v", err, tc.want)
			}

			wantAsked := 1
			if tc.noWire {
				wantAsked = 0
			}

			if len(prover.what) != wantAsked || wantAsked == 1 && prover.what[0] != "start the agent of" {
				t.Errorf("the owner was proved for %v, want %d times, to start the agent of", prover.what, wantAsked)
			}

			// AND ITS START ASKS THE GUEST, or says there is no wire.
			got, err := e.StartAgent(t.Context(), ws, false, false)
			if tc.noWire && !errors.Is(err, refuseAgentNoWire) || !tc.noWire && (err != nil || got != "r") {
				t.Errorf("the start answered %q, %v", got, err)
			}
		})
	}
}

// THE EDGE'S OWNER'S START IS PROVED THROUGH THE WORKSPACE CONTROLLER'S REQUESTS, AND ITS ACCEPTED
// START DROPS WHAT THE AGENT READER KEPT, where a unit test cannot reach the call.
func TestTheEdgesAgentStartIsWired(t *testing.T) {
	t.Parallel()

	if body := bodyOfFunc(t, "edgeagentstart.go", "func (e *edgeWorkspaces) ProveAgentStart("); !strings.Contains(body,
		"return e.proveAgentStart(ctx, e.req, ws, shared)") {
		t.Errorf("ProveAgentStart does not prove the owner through the workspace controller's requests:\n%s", body)
	}

	// THE START AND THE TASK (#1623) ARE ONE STARTER'S, which drops what the reader kept.
	if body := bodyOfFunc(t, "edge.go", "func serveEdge("); !strings.Contains(body,
		"starter := &agentStarter{computes: a, plane: plane, forget: agents.forget}") ||
		!strings.Contains(body, "workspaces.agentStart, workspaces.agentTask = starter.start, starter.task") ||
		!strings.Contains(body, "workspaces.agent = agents.read") {
		t.Errorf("serveEdge does not give the start and the task the reader whose kept answers they drop:\n%s", body)
	}

	// MCP'S CALL, ITS ASK AMONG IT, FITS WITHIN WHAT THE EDGE WAITS TO WRITE AN ANSWER, with room for
	// the answer's own writing.
	if agentStartWait >= mcp.StartCallFor || mcp.StartCallFor+10*time.Second > edgeWriteTimeout {
		t.Errorf("an ask's %v and MCP's call's %v do not fit the edge's write timeout of %v", agentStartWait,
			mcp.StartCallFor, edgeWriteTimeout)
	}
}

// bodyOfFunc is the body of the function whose declaration begins with decl in file, up to the
// first closing brace at the start of a line.
func bodyOfFunc(t *testing.T, file, decl string) string {
	t.Helper()

	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	_, body, found := strings.Cut(string(raw), "\n"+decl)
	if !found {
		t.Fatalf("%s has no %q", file, decl)
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	return body
}

// A START ITS GUEST ACCEPTED IS NEVER SHOWN AS WHAT THE AGENT DID BEFORE IT: the answer kept for a
// compute answers every read within its freshness, until the accepted start drops it, and the
// next read asks the guest again.
func TestAnAcceptedStartIsReadAfresh(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
		plane := &agentPlane{answer: `{"session":"up","state":"none"}` + "\n"}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		r.read(t.Context(), running)
		r.read(t.Context(), running)

		if got := plane.opened(); got != 1 {
			t.Fatalf("two reads within the freshness asked %d times, want once", got)
		}

		r.forget("c1")
		r.read(t.Context(), running)

		if got := plane.opened(); got != 2 {
			t.Fatalf("a read after the start was accepted asked %d times in all, want twice", got)
		}

		synctest.Wait()
	})
}

// A READ IN FLIGHT AS A START IS ACCEPTED KEEPS NOTHING FOR ANYONE AFTER: its own readers are
// answered, a reader after the start is not joined to it, and the read after it ends asks the guest
// afresh.
func TestAReadInFlightAsAStartIsAcceptedKeepsNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		running := workspace.Workspace{ID: strings.Repeat("a", 32), State: workspace.StateRunning, CurrentCompute: "c1"}
		release := make(chan struct{})
		plane := &agentPlane{answer: `{"session":"down","state":"none"}` + "\n", release: release}
		r := newAgentReader(checkoutComputesOf{"c1": {ID: "c1", Node: "node-7"}}, plane)

		before := make(chan api.AgentState, 1)

		go func() { before <- r.read(t.Context(), running) }()

		synctest.Wait()
		r.forget("c1")

		if got := r.read(t.Context(), running); got.Read != apiwire.AgentUnknown || got.Why != apiwire.AgentWhyBusy {
			t.Fatalf("a read joined to one from before the start answered %+v, want busy", got)
		}

		close(release)

		if got := <-before; got.Read != apiwire.AgentRead || got.Session != "down" {
			t.Fatalf("the read's own reader was answered %+v", got)
		}

		synctest.Wait()

		plane.mu.Lock()
		plane.answer = `{"session":"up","state":"none"}` + "\n"
		plane.mu.Unlock()

		if got := r.read(t.Context(), running); got.Session != "up" || plane.opened() != 2 {
			t.Fatalf("the read after it answered %+v after %d asks, want the guest asked afresh", got, plane.opened())
		}

		synctest.Wait()
	})
}

// AN OWNER'S START OF ITS AGENT AND ITS TASK ARE RECORDED AS ITS WORKSPACE'S USE BEFORE ITS GUEST IS
// ASKED (#1682), which a suspension asked again for its agent gives way to.
func TestAnOwnersActOnItsAgentIsRecordedAsItsUse(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)

	usedWhenAsked := func() string {
		got, err := a.Workspace(t.Context(), ws.ID)
		if err != nil {
			t.Fatalf("read the workspace: %v", err)
		}

		return got.LastActivityAt
	}

	before := usedWhenAsked()

	var seen []string

	e := &edgeWorkspaces{a: a, now: func() time.Time { return at },
		agentStart: func(context.Context, workspace.Workspace, bool, string) (string, error) {
			seen = append(seen, usedWhenAsked())

			return "r", nil
		},
		agentTask: func(context.Context, workspace.Workspace, api.Task) (string, error) {
			seen = append(seen, usedWhenAsked())
			at = at.Add(time.Hour)

			return "t", nil
		},
	}

	if _, err := e.StartAgent(t.Context(), ws, false, false); err != nil {
		t.Fatalf("StartAgent: %v", err)
	}

	at = at.Add(time.Hour)

	if _, err := e.GiveTask(t.Context(), ws, api.Task{Prompt: "Fix it.", Mode: schedule.PermissionAuto}); err != nil {
		t.Fatalf("GiveTask: %v", err)
	}

	if len(seen) != 2 || seen[0] == before || seen[1] == seen[0] {
		t.Errorf("the workspace was used at %q when its guest was asked, after %q, want a new use before each",
			seen, before)
	}
}

// AN OWNER'S NEW CONVERSATION IS RECORDED BEFORE ITS GUEST IS ASKED, AND KEPT ONLY WHERE THE GUEST
// ACCEPTED THE START (#1526): the guest is asked the very conversation the workspace records by then;
// a start accepted keeps it; anything else puts back the one it held, an answer lost among it, since
// the agent may still be on the one it held; and one asked over a conversation the workspace no longer
// holds records nothing and asks nothing.
func TestAnOwnersNewConversationIsRecordedBeforeItsAskAndPutBackOnARefusal(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer error
		keeps  bool
	}{
		"accepted":                   {keeps: true},
		"its answer lost":            {answer: refuseAgentUnreached},
		"anything else":              {answer: errors.New("the relay broke")},
		"refused, running":           {answer: refuseAgentRunning},
		"refused, its node too old":  {answer: refuseConversationNodeTooOld},
		"refused, its guest too old": {answer: refuseConversationGuestTooOld},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, _ := controllerOver(t)
			ws := runningWorkspace(t, ctl, a)
			held := ws.Conversation

			var asked, recordedWhenAsked string

			e := &edgeWorkspaces{a: a, now: time.Now, log: slog.New(slog.DiscardHandler),
				agentStart: func(_ context.Context, _ workspace.Workspace, restart bool, conversation string) (string,
					error,
				) {
					if !restart {
						t.Error("the start was not asked as a restart")
					}

					got, err := a.Workspace(t.Context(), ws.ID)
					if err != nil {
						t.Errorf("read the workspace: %v", err)
					}

					asked, recordedWhenAsked = conversation, got.Conversation

					if c.answer != nil {
						return "", c.answer
					}

					return "r", nil
				},
			}

			_, err := e.StartAgent(t.Context(), ws, true, true)
			if !errors.Is(err, c.answer) {
				t.Fatalf("StartAgent answered %v, want %v", err, c.answer)
			}

			if workspace.CheckConversation(asked) != nil || asked == held || recordedWhenAsked != asked {
				t.Fatalf("the guest was asked %q while the workspace recorded %q; want a new one, recorded first",
					asked, recordedWhenAsked)
			}

			got, err := a.Workspace(t.Context(), ws.ID)
			if err != nil {
				t.Fatal(err)
			}

			want := held
			if c.keeps {
				want = asked
			}

			if got.Conversation != want {
				t.Errorf("the workspace records %q afterwards, want %q", got.Conversation, want)
			}
		})
	}

	// ASKED OVER A CONVERSATION IT NO LONGER HOLDS: nothing recorded, the guest asked nothing.
	ctl, a, _ := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	stale := ws
	stale.Conversation = "0c9e6a52-4b1f-4e8d-9a3c-7f2d1e5b8a60"

	e := &edgeWorkspaces{a: a, now: time.Now,
		agentStart: func(context.Context, workspace.Workspace, bool, string) (string, error) {
			t.Error("the guest was asked over a conversation the workspace no longer holds")

			return "r", nil
		},
	}

	if _, err := e.StartAgent(t.Context(), stale, true, true); !errors.Is(err, refuseConversationMoved) {
		t.Errorf("a stale start answered %v, want refuseConversationMoved", err)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.Conversation != ws.Conversation {
		t.Errorf("the workspace records %q (%v), want %q untouched", got.Conversation, err, ws.Conversation)
	}
}

// EVERY CONVERSATION THE PLANE CHOOSES IS ONE THE GUEST'S START TAKES (#1526): workspace's grammar and
// guestcheckout's, each its own, held to one another here, so no id the ledger records is refused on
// its way to the guest.
func TestEveryNewConversationIsOneTheGuestsStartTakes(t *testing.T) {
	t.Parallel()

	for range 200 {
		id, err := workspace.NewConversation()
		if err != nil {
			t.Fatal(err)
		}

		if workspace.CheckConversation(id) != nil {
			t.Fatalf("the plane chose %q, which its own grammar refuses", id)
		}

		for _, restart := range []bool{false, true} {
			if _, err := guestcheckout.StartRequest(restart, id); err != nil {
				t.Fatalf("the guest's start refuses %q the plane chose: %v", id, err)
			}
		}
	}
}

// A NEW CONVERSATION IS NEVER BEGUN UNDER A SCHEDULED RUN, ONE AT A TIME, AND ITS PUT-BACK OUTLIVES ITS
// ASK (#1526): a run's workspace is refused before anything is recorded or asked; a second while one
// is under way is refused as a start under way; and a start refused after its asker went still puts
// back the one it held, as it held it.
func TestANewConversationWaitsForARunOneAtATimeAndPutsBackPastItsAsk(t *testing.T) {
	t.Parallel()

	ctl, a, _ := controllerOver(t)
	plain := runningWorkspace(t, ctl, a)
	held := scheduledWorkspace(t, a, plain)

	asked := 0
	e := &edgeWorkspaces{a: a, now: time.Now, log: slog.New(slog.DiscardHandler),
		agentStart: func(context.Context, workspace.Workspace, bool, string) (string, error) {
			asked++

			return "r", nil
		},
	}

	if _, err := e.StartAgent(t.Context(), held, true, true); !errors.Is(err, refuseConversationScheduled) {
		t.Errorf("a new conversation on a scheduled run's workspace answered %v, want refused", err)
	}

	if got, err := a.Workspace(t.Context(), held.ID); err != nil || got.Conversation != held.Conversation || asked != 0 {
		t.Errorf("a refused new conversation recorded %q (%v) and asked %d times", got.Conversation, err, asked)
	}

	// ONE AT A TIME: the second while the first waits on its guest.
	ctl, a, _ = controllerOver(t)
	ws := runningWorkspace(t, ctl, a)
	waiting, release := make(chan struct{}), make(chan struct{})

	var began sync.Once

	one := &edgeWorkspaces{a: a, now: time.Now, log: slog.New(slog.DiscardHandler),
		agentStart: func(context.Context, workspace.Workspace, bool, string) (string, error) {
			began.Do(func() { close(waiting) })
			<-release

			return "r", nil
		},
	}

	done := make(chan error, 1)

	go func() {
		_, err := one.StartAgent(t.Context(), ws, true, true)
		done <- err
	}()

	<-waiting

	if _, err := one.StartAgent(t.Context(), ws, true, true); !errors.Is(err, refuseAgentStarting) {
		t.Errorf("a second new conversation while one is under way answered %v, want refused", err)
	}

	close(release)

	if err := <-done; err != nil {
		t.Fatalf("the first new conversation: %v", err)
	}

	// PUT BACK PAST ITS ASK, AS IT WAS HELD: the asker gone before the guest refused, the one it held a
	// resumed one.
	again, err := a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	// THE LOCK GIVEN BACK: the same workspace's next new conversation is not refused as under way.
	if _, err := one.StartAgent(t.Context(), again, true, true); errors.Is(err, refuseAgentStarting) {
		t.Fatalf("a new conversation after one ended was refused as under way: %v", err)
	}

	again, err = a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	refusing := &edgeWorkspaces{a: a, now: time.Now, log: slog.New(slog.DiscardHandler),
		agentStart: func(context.Context, workspace.Workspace, bool, string) (string, error) {
			cancel()

			return "", refuseAgentRunning
		},
	}

	if _, err := refusing.StartAgent(ctx, again, true, true); !errors.Is(err, refuseAgentRunning) {
		t.Fatalf("a refused new conversation answered %v", err)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.Conversation != again.Conversation ||
		got.ConversationResumed != again.ConversationResumed {
		t.Errorf("after a refusal past its ask the workspace records %q (resumed %t, %v), want %q as it was",
			got.Conversation, got.ConversationResumed, err, again.Conversation)
	}
}
