package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

// EVERY WORKSPACE'S AGENT STARTS ON A CONVERSATION OF BILLET'S (#1037): a new one, its
// own, unless a create resumes one; and a resumed one is held by one open workspace of
// its owner's at a time, freed only by a workspace whose computes are all proved gone.
func TestAConversationIsHeldByOneOpenWorkspaceOfItsOwner(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	holder, _ := runningWorkspace(t, a, g, "holder")
	other, _ := createWorkspace(t, a, g, "other")

	if workspace.CheckConversation(holder.Conversation) != nil || holder.ConversationResumed ||
		holder.Conversation == other.Conversation {
		t.Fatalf("two creates recorded conversations %q and %q (resumed %t); want two of billet's, begun",
			holder.Conversation, other.Conversation, holder.ConversationResumed)
	}

	// ITS ROOM BACK, by its compute's refusal: the host holds four.
	if err := a.MarkComputeRefused(ctx, other.CurrentCompute, 0, "refused", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	resume := func(name string, owner int64) (workspace.Workspace, error) {
		ws, _, err := a.CreateWorkspace(ctx, CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: owner, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: name, GoldenID: g.ID, CreatedBy: "test",
			Conversation: holder.Conversation, ConversationResumed: true, ResumeHome: "cephfs",
		})

		return ws, err
	}

	// HELD WHILE IT RUNS, AND WHILE IT IS BEING DESTROYED: its agent may still be on it.
	if _, err := resume("early", 583231); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("a resume of a conversation a running workspace holds answered %v, want ErrConversationHeld", err)
	}

	if err := a.RequestWorkspace(ctx, holder.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	if err := a.BeginDestroy(ctx, holder.ID, wsOf(t, a, holder.ID).Epoch); err != nil {
		t.Fatalf("BeginDestroy: %v", err)
	}

	if _, err := resume("destroying", 583231); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("a resume of a conversation a destroying workspace holds answered %v", err)
	}

	// AND IN EVERY OTHER OPEN STATE, its VMM or its checkout still there: the index and
	// the check alike.
	for _, s := range []workspace.State{workspace.StateNeedsRecovery, workspace.StateSuspended,
		workspace.StateCreating, workspace.StateSuspending, workspace.StateResuming} {
		setState(t, a, holder.ID, s)

		if _, err := resume("held-"+strings.ReplaceAll(string(s), "_", "-"), 583231); !errors.Is(err, ErrConversationHeld) {
			t.Fatalf("a resume of a conversation a %s workspace holds answered %v", s, err)
		}
	}

	// ANOTHER PERSON'S HOLD IS NOTHING TO THEM, and nothing of theirs is told.
	if latest, kept, err := a.ConversationHolders(ctx, 1002, holder.Conversation); err != nil || latest != nil ||
		kept != nil {
		t.Fatalf("another person's lookup of the conversation found %v and %v, %v", latest, kept, err)
	}

	if _, err := resume("theirs", 1002); err != nil {
		t.Fatalf("another person's resume of an id one of octocat's holds: %v", err)
	}

	// FREED ONCE ITS WORKSPACE IS DESTROYED: every compute of it proved gone.
	setState(t, a, holder.ID, workspace.StateDestroyed)

	resumed, err := resume("resumed", 583231)
	if err != nil {
		t.Fatalf("a resume of a conversation whose workspace is destroyed: %v", err)
	}

	if resumed.Conversation != holder.Conversation || !resumed.ConversationResumed {
		t.Fatalf("the resume recorded %q (resumed %t)", resumed.Conversation, resumed.ConversationResumed)
	}

	if _, err := resume("twice", 583231); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("a second resume while the first holds answered %v", err)
	}

	// FREED BY A FAILED WORKSPACE TOO: one that never ran, every compute proved gone.
	setState(t, a, resumed.ID, workspace.StateFailed)

	if _, err := resume("after-failed", 583231); err != nil {
		t.Fatalf("a resume of a conversation whose workspace failed: %v", err)
	}

	// THE NEWEST, the owner's alone, and the newest that kept it in a home: none did here.
	latest, kept, err := a.ConversationHolders(ctx, 583231, holder.Conversation)
	if err != nil || latest == nil || latest.Name != "after-failed" || kept != nil {
		t.Fatalf("octocat's holders of the conversation: %v, kept %v, %v", latest, kept, err)
	}

	if err := a.SetConversationHome(ctx, holder.ID, "efs"); err != nil {
		t.Fatal(err)
	}

	if _, kept, err := a.ConversationHolders(ctx, 583231, holder.Conversation); err != nil || kept == nil ||
		kept.ID != holder.ID || kept.ConversationHome != "efs" {
		t.Fatalf("the holder that kept it in a home is %v, %v; want %s on efs", kept, err, holder.ID)
	}
}

// THE INDEX REFUSES WHAT THE CHECK COULD MISS: a second open row of one owner's on one
// conversation, however it is written (migration 109).
func TestTheLedgerRefusesTwoOpenWorkspacesOnOneConversation(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	first, _ := createWorkspace(t, a, g, "first")
	second, _ := createWorkspace(t, a, g, "second")

	// EVERY OPEN STATE IS IN THE INDEX, written behind the allocator's own check.
	for _, s := range []workspace.State{workspace.StateCreating, workspace.StateRunning, workspace.StateSuspending,
		workspace.StateSuspended, workspace.StateResuming, workspace.StateDestroying, workspace.StateNeedsRecovery} {
		setState(t, a, first.ID, s)

		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE workspaces SET conversation = $1 WHERE id = $2`, first.Conversation,
				second.ID)

			return err
		}); err == nil {
			t.Fatalf("the ledger took a second open workspace of one owner on one conversation, the first %s", s)
		}
	}

	setState(t, a, first.ID, workspace.StateDestroyed)

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspaces SET conversation = $1 WHERE id = $2`, first.Conversation,
			second.ID)

		return err
	}); err != nil {
		t.Fatalf("the ledger refused a conversation whose other workspace is destroyed: %v", err)
	}
}

// A REMOVAL FORGETS THE BRANCH CLAIMED BEFORE, in the transaction accepting it, guarded or
// not, but a discard lifting a guarded removal keeps the claim that removal's read recorded
// (#1037).
func TestARemovalForgetsTheBranchClaimedBefore(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	plain, _ := runningWorkspace(t, a, g, "plain")
	lifted, _ := runningWorkspace(t, a, g, "lifted")

	for _, id := range []string{plain.ID, lifted.ID} {
		if err := a.SetCheckoutBranch(ctx, id, "feature/a"); err != nil {
			t.Fatal(err)
		}
	}

	if err := a.RequestRemoval(ctx, plain.ID, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	if got := wsOf(t, a, plain.ID).CheckoutBranch; got != "" {
		t.Fatalf("a discard kept the branch claimed before, %q", got)
	}

	if err := a.RequestRemoval(ctx, lifted.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval guarded: %v", err)
	}

	if got := wsOf(t, a, lifted.ID).CheckoutBranch; got != "" {
		t.Fatalf("a guarded removal kept the branch claimed before it, %q", got)
	}

	// WHAT THE GUARDED REMOVAL'S READ CLAIMED, recorded once the removal is.
	if err := a.SetCheckoutBranch(ctx, lifted.ID, "feature/a"); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestRemoval(ctx, lifted.ID, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval lifting the guard: %v", err)
	}

	if got := wsOf(t, a, lifted.ID).CheckoutBranch; got != "feature/a" {
		t.Fatalf("a discard lifting a guarded removal forgot that removal's claim, %q", got)
	}

	// A RESUME NAMES THE HOME IT IS KEPT IN.
	if _, _, err := a.CreateWorkspace(ctx, CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "homeless", GoldenID: g.ID, CreatedBy: "test",
		Conversation: "0f8a3a3e-5c1d-4b7e-9a51-2e6b0c4d9f10", ConversationResumed: true,
	}); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "names the home") {
		t.Fatalf("a resume naming no home answered %v", err)
	}
}

// A CHECKOUT'S BRANCH IS RECORDED AS ITS GUEST SAID, and moves no epoch.
func TestACheckoutsBranchIsRecorded(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "branched")

	if err := a.SetCheckoutBranch(t.Context(), ws.ID, "feature/x"); err != nil {
		t.Fatalf("SetCheckoutBranch: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.CheckoutBranch != "feature/x" || got.Epoch != ws.Epoch {
		t.Fatalf("the branch recorded %q at epoch %d, want feature/x at %d", got.CheckoutBranch, got.Epoch, ws.Epoch)
	}

	if err := a.SetCheckoutBranch(t.Context(), ws.ID, ""); err != nil {
		t.Fatalf("SetCheckoutBranch none: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.CheckoutBranch != "" {
		t.Fatalf("no branch claimed recorded %q", got.CheckoutBranch)
	}
}

// setState puts a workspace in a state by hand, as the transitions to it would leave it.
func setState(t *testing.T, a *Allocator, id string, s workspace.State) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET state = $1 WHERE id = $2`, string(s), id)

		return err
	}); err != nil {
		t.Fatalf("set %s %s: %v", id, s, err)
	}
}

// AN OWNER'S NEW CONVERSATION KEEPS THE ONE ITS WORKSPACE HELD RESUMABLE (#1526): recorded in its
// place only while the workspace holds the one it was asked over and runs on the compute its start is
// asked of; the one it held is then a past one, found as its newest holder's with the home of then and
// no branch, and HELD BY IT STILL WHILE IT IS OPEN, its guest may yet run it, so a create
// resumes it only once the workspace is removed; and a put-back makes it the workspace's own again,
// its past row gone.
func TestAnOwnersNewConversationKeepsTheOneHeldResumable(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	holder, _ := runningWorkspace(t, a, g, "holder")
	held := holder.Conversation

	if err := a.SetConversationHome(ctx, holder.ID, "efs"); err != nil {
		t.Fatal(err)
	}

	if err := a.SetCheckoutBranch(ctx, holder.ID, "fix/held"); err != nil {
		t.Fatal(err)
	}

	begun, err := workspace.NewConversation()
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct{ from, to, compute string }{
		"another it was asked over": {from: begun, to: begun, compute: holder.CurrentCompute},
		"another compute":           {from: held, to: begun, compute: "another-compute"},
		"the one it holds":          {from: held, to: held, compute: holder.CurrentCompute},
	} {
		if err := a.BeginConversation(ctx, holder.ID, c.from, c.to, c.compute); !errors.Is(err, ErrConversationMoved) {
			t.Errorf("%s: BeginConversation answered %v, want ErrConversationMoved", name, err)
		}
	}

	if err := a.BeginConversation(ctx, holder.ID, held, "NOT-ONE", holder.CurrentCompute); err == nil ||
		errors.Is(err, ErrConversationMoved) {
		t.Errorf("a conversation that is no lower-case UUID answered %v, want refused for its name", err)
	}

	// ONLY WHILE IT RUNS.
	setState(t, a, holder.ID, workspace.StateSuspended)

	if err := a.BeginConversation(ctx, holder.ID, held, begun, holder.CurrentCompute); !errors.Is(err,
		ErrConversationMoved) {
		t.Errorf("a new conversation of a suspended workspace answered %v, want ErrConversationMoved", err)
	}

	setState(t, a, holder.ID, workspace.StateRunning)

	// NOT WHILE A REMOVAL IS ASKED: its stop is under way, its home's placeholder written before it.
	other, _ := runningWorkspace(t, a, g, "being-removed")
	if err := a.RequestWorkspace(ctx, other.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatal(err)
	}

	if err := a.SetHomeUnsettled(ctx, other.ID, "pending"); err != nil {
		t.Fatal(err)
	}

	if err := a.BeginConversation(ctx, other.ID, other.Conversation, begun, other.CurrentCompute); !errors.Is(err,
		ErrConversationMoved) {
		t.Errorf("a new conversation of a workspace being removed answered %v, want ErrConversationMoved", err)
	}

	if err := a.BeginConversation(ctx, holder.ID, held, begun, holder.CurrentCompute); err != nil {
		t.Fatalf("BeginConversation: %v", err)
	}

	// NO BRANCH OF ITS OWN, whatever its guest claims since.
	if err := a.SetCheckoutBranch(ctx, holder.ID, "fix/new"); err != nil {
		t.Fatal(err)
	}

	if got := wsOf(t, a, holder.ID); got.Conversation != begun || got.ConversationResumed || got.State != workspace.StateRunning {
		t.Fatalf("the workspace records %q (resumed %t, %s), want %s begun", got.Conversation, got.ConversationResumed,
			got.State, begun)
	}

	// THE ONE IT HELD, ITS NEWEST HOLDER'S, held by it no more, with the home and branch of then.
	latest, kept, err := a.ConversationHolders(ctx, holder.OwnerID, held)
	if err != nil || latest == nil || kept == nil || latest.ID != holder.ID || kept.ID != holder.ID ||
		!latest.HoldsConversation() || latest.Conversation != held || kept.ConversationHome != "efs" ||
		latest.CheckoutBranch != "" {
		t.Fatalf("the held conversation's holders are %+v and %+v (%v); want %s, holding it while open, kept on "+
			"efs, with no branch", latest, kept, err, holder.ID)
	}

	// THE NEW ONE, the workspace's own, which it holds.
	if latest, _, err := a.ConversationHolders(ctx, holder.OwnerID, begun); err != nil || latest == nil ||
		latest.ID != holder.ID || !latest.HoldsConversation() {
		t.Fatalf("the new conversation's holder is %+v (%v), want %s holding it", latest, err, holder.ID)
	}

	resume := func(name string) (workspace.Workspace, error) {
		ws, _, err := a.CreateWorkspace(ctx, CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: holder.OwnerID, OrganisationID: 9919,
			RepositoryID: 7777, Repository: "acme/test", Name: name, GoldenID: g.ID, CreatedBy: "test",
			Conversation: held, ConversationResumed: true, ResumeHome: "efs",
		})

		return ws, err
	}

	// NOT WHILE THE WORKSPACE THAT HELD IT IS OPEN: its guest may yet run it.
	if _, err := resume("early"); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("a resume of the conversation an open workspace held before beginning another answered %v, "+
			"want ErrConversationHeld", err)
	}

	// ONCE IT IS REMOVED, every compute of it proved gone.
	setState(t, a, holder.ID, workspace.StateDestroyed)

	resumed, err := resume("resumed")
	if err != nil {
		t.Fatalf("a resume of the conversation a removed workspace held before its owner began another: %v", err)
	}

	// THE CREATE IS NOW ITS NEWEST HOLDER, being the newer.
	if latest, _, err := a.ConversationHolders(ctx, holder.OwnerID, held); err != nil || latest == nil ||
		latest.ID != resumed.ID {
		t.Fatalf("after a resume, the held conversation's newest holder is %+v (%v), want %s", latest, err, resumed.ID)
	}
}

// A NEW CONVERSATION PUT BACK (#1526) IS THE WORKSPACE'S ONE NO MORE: the one it held is its own
// again, as its past row kept it (a resumed one stays resumed), and no longer among its past ones, so
// it may be switched from again; put back only while the workspace still records the new one and
// runs on the compute its start was asked of. And a stop that left its home unsettled marks its past
// conversations, which a later clean stop never erases.
func TestANewConversationPutBackRestoresTheOneHeld(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	first, _ := runningWorkspace(t, a, g, "first")
	held := first.Conversation

	setState(t, a, first.ID, workspace.StateDestroyed)

	holder := resumedRunning(t, a, g, first, "holder")

	begun, err := workspace.NewConversation()
	if err != nil {
		t.Fatal(err)
	}

	if err := a.BeginConversation(ctx, holder.ID, held, begun, holder.CurrentCompute); err != nil {
		t.Fatalf("BeginConversation: %v", err)
	}

	// NOT FROM ANOTHER COMPUTE: a replacement that took the new one up keeps it.
	if err := a.PutBackConversation(ctx, holder.ID, begun, held, "another-compute"); !errors.Is(err,
		ErrConversationMoved) {
		t.Fatalf("a put-back from another compute answered %v, want ErrConversationMoved", err)
	}

	if err := a.PutBackConversation(ctx, holder.ID, begun, held, holder.CurrentCompute); err != nil {
		t.Fatalf("PutBackConversation: %v", err)
	}

	if got := wsOf(t, a, holder.ID); got.Conversation != held || !got.ConversationResumed {
		t.Fatalf("the workspace records %q (resumed %t), want %s as the resumed one it held", got.Conversation,
			got.ConversationResumed, held)
	}

	// THE ONE IT HELD IS ITS OWN, NOT A PAST ONE: switched from again.
	again, err := workspace.NewConversation()
	if err != nil {
		t.Fatal(err)
	}

	if err := a.BeginConversation(ctx, holder.ID, held, again, holder.CurrentCompute); err != nil {
		t.Fatalf("a switch from the conversation put back: %v", err)
	}

	// THE PUT-BACK'S NEW ONE IS NOBODY'S.
	if latest, _, err := a.ConversationHolders(ctx, holder.OwnerID, begun); err != nil || latest != nil {
		t.Fatalf("the put-back conversation's holder is %+v (%v), want none", latest, err)
	}

	if err := a.PutBackConversation(ctx, holder.ID, begun, held, holder.CurrentCompute); !errors.Is(err,
		ErrConversationMoved) {
		t.Fatalf("a put-back of a conversation no longer recorded answered %v, want ErrConversationMoved", err)
	}

	// THE PLACEHOLDER A STOP IS ASKED UNDER MARKS NO PAST CONVERSATION, its clean answer settling it.
	if err := a.SetHomeUnsettled(ctx, holder.ID, "pending"); err != nil {
		t.Fatal(err)
	}

	if err := a.SetStopHomeUnsettled(ctx, holder.ID, ""); err != nil {
		t.Fatal(err)
	}

	if latest, _, err := a.ConversationHolders(ctx, holder.OwnerID, held); err != nil || latest == nil ||
		latest.HomeUnsettled != "" {
		t.Fatalf("after a stop asked and answered settled the past holder is %+v (%v), want its home settled",
			latest, err)
	}

	// A STOP THAT LEFT ITS HOME UNSETTLED MARKS ITS PAST CONVERSATION, and a later clean one keeps it.
	if err := a.SetStopHomeUnsettled(ctx, holder.ID, "unanswered"); err != nil {
		t.Fatal(err)
	}

	if err := a.SetStopHomeUnsettled(ctx, holder.ID, ""); err != nil {
		t.Fatal(err)
	}

	if latest, _, err := a.ConversationHolders(ctx, holder.OwnerID, held); err != nil || latest == nil ||
		latest.HomeUnsettled != "unanswered" {
		t.Fatalf("the past conversation's holder is %+v (%v), want its home unsettled since", latest, err)
	}
}

// resumedRunning is a running workspace of name resuming the conversation of from, removed.
func resumedRunning(t *testing.T, a *Allocator, g workspace.Golden, from workspace.Workspace, name string) workspace.Workspace {
	t.Helper()

	ctx := t.Context()

	ws, c, err := a.CreateWorkspace(ctx, CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: from.OwnerID, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: name, GoldenID: g.ID, CreatedBy: "test",
		Conversation: from.Conversation, ConversationResumed: true, ResumeHome: "efs",
	})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}

	launching, err := a.MarkComputeLaunching(ctx, c.ID, c.Epoch, wsHolder)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.MarkComputeRunning(ctx, c.ID, launching); err != nil {
		t.Fatal(err)
	}

	if err := a.FinishStart(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch, c.ID); err != nil {
		t.Fatal(err)
	}

	return wsOf(t, a, ws.ID)
}

// THE NEWEST HOLDER OF A CONVERSATION IS BY TIME, A PAST ONE AMONG THEM (#1526): a workspace that held
// it last, until it began another, is newer than one created on it before; one whose home never kept
// it is no holder that kept it; and a workspace with no conversation of its own, or no owner by
// GitHub's id, begins none.
func TestTheNewestHolderOfAConversationIsByTime(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	first, _ := runningWorkspace(t, a, g, "first")
	held := first.Conversation

	if err := a.SetConversationHome(ctx, first.ID, "efs"); err != nil {
		t.Fatal(err)
	}

	setState(t, a, first.ID, workspace.StateDestroyed)

	second := resumedRunning(t, a, g, first, "second")

	begun, err := workspace.NewConversation()
	if err != nil {
		t.Fatal(err)
	}

	if err := a.BeginConversation(ctx, second.ID, held, begun, second.CurrentCompute); err != nil {
		t.Fatalf("BeginConversation: %v", err)
	}

	// THE PAST HOLDER IS THE NEWER, though the first holds it on its row still; and its home never kept
	// it, so the one that kept it is the first.
	latest, kept, err := a.ConversationHolders(ctx, first.OwnerID, held)
	if err != nil || latest == nil || latest.ID != second.ID || kept == nil || kept.ID != first.ID {
		t.Fatalf("the holders are %+v and %+v (%v); want %s newest and %s the one that kept it", latest, kept, err,
			second.ID, first.ID)
	}
}
