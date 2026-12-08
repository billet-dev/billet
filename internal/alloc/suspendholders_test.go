package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// heldBy is holders a guest named, the first at pid.
func heldBy(pid int) workspace.Holders {
	return workspace.Holders{Named: []workspace.Holder{{PID: pid, User: "runner", Command: "vim", Path: "/home/x"}}}
}

// atHoldersWire registers wsHost again at the wire a suspend ending its holders is sent at.
func atHoldersWire(t *testing.T, a *Allocator) {
	t.Helper()

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = SuspendHoldersWireVersion, SuspendHoldersWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	if _, err := a.RegisterNode(t.Context(), reg); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
}

// A SUSPEND ITS OWNER ASKED TO END THE HOLDERS OF ITS HOME (#514 (d)) is taken only on a host at the
// wire that carries it; while outstanding it is asked again only the same way; and it goes with its
// request, so a plain suspend asked after it is plain.
func TestASuspendEndingItsHoldersIsTakenOnlyWhereTheWireCarriesIt(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "holders")

	// BELOW THE WIRE: refused before it is recorded.
	if err := a.RequestSuspend(ctx, ws.ID, "octocat", true); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a suspend ending its holders on a host below wire %d = %v, want refused",
			SuspendHoldersWireVersion, err)
	}

	if got := wsOf(t, a, ws.ID); got.Request != workspace.RequestNone || got.RequestEndHolders {
		t.Fatalf("a refused suspend left request %q, ending its holders %t", got.Request, got.RequestEndHolders)
	}

	atHoldersWire(t, a)

	if err := a.RequestSuspend(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("a suspend ending its holders at the wire = %v", err)
	}

	before := wsOf(t, a, ws.ID)
	if before.Request != workspace.RequestSuspend || !before.RequestEndHolders {
		t.Fatalf("the recorded request is %q, ending its holders %t", before.Request, before.RequestEndHolders)
	}

	// OUTSTANDING, ASKED AGAIN THE SAME WAY IS THE SAME ACT, AND OTHERWISE REFUSED.
	if err := a.RequestSuspend(ctx, ws.ID, "hubot", true); err != nil {
		t.Errorf("the same suspend asked again = %v", err)
	}

	for _, ask := range []func() error{
		func() error { return a.RequestSuspend(ctx, ws.ID, "hubot", false) },
		func() error { return a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "hubot") },
	} {
		if err := ask(); !errors.Is(err, ErrWorkspaceRefused) || !strings.Contains(err.Error(), "ends the holders") {
			t.Errorf("a plain suspend asked while one ending its holders is outstanding = %v, want refused", err)
		}
	}

	if after := wsOf(t, a, ws.ID); after.Epoch != before.Epoch || !after.RequestEndHolders {
		t.Errorf("asking again moved the record: epoch %d to %d, ending its holders %t", before.Epoch, after.Epoch,
			after.RequestEndHolders)
	}

	// ONLY A SUSPEND ENDS HOLDERS.
	if err := a.requestWorkspace(ctx, ws.ID, workspace.RequestDestroy, "octocat", false, true); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Errorf("a destroy ending its holders = %v, want refused", err)
	}

	// ITS REFUSAL'S HOLDERS ARE RECORDED, AND THE FLAG GOES WITH THE REQUEST.
	gen, err := a.BeginSuspend(ctx, ws.ID, before.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	held := heldBy(41)
	if err := a.AbortSuspendHeld(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch, gen.ID, true, "refused", &held); err != nil {
		t.Fatalf("AbortSuspendHeld: %v", err)
	}

	aborted := wsOf(t, a, ws.ID)
	if aborted.State != workspace.StateRunning || aborted.Request != workspace.RequestNone || aborted.RequestEndHolders ||
		aborted.SuspendHolders == nil || aborted.SuspendHolders.Named[0].PID != 41 {
		t.Fatalf("an aborted suspend left %s, request %q, ending its holders %t, holders %+v", aborted.State,
			aborted.Request, aborted.RequestEndHolders, aborted.SuspendHolders)
	}

	if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("a plain suspend after one ending its holders = %v", err)
	}

	if plain := wsOf(t, a, ws.ID); plain.RequestEndHolders {
		t.Errorf("a plain suspend asked after one ending its holders records ending them")
	}
}

// A SUSPENSION'S HOLDERS ARE RECORDED AS THE GUEST'S WORDS (#514 (d)): those it ended once, by the first
// answer naming them; the last refusal's forgotten by the next abort and by a suspension carried out;
// and none past their bounds.
func TestASuspensionsHoldersAreRecordedOnceAndForgottenWhenTheyNoLongerSay(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a)
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "holders")

	suspend := func() workspace.Generation {
		t.Helper()

		if err := a.RequestWorkspace(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
			t.Fatalf("RequestWorkspace: %v", err)
		}

		gen, err := a.BeginSuspend(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch)
		if err != nil {
			t.Fatalf("BeginSuspend: %v", err)
		}

		return gen
	}

	held := heldBy(41)
	first := suspend()

	if err := a.AbortSuspendHeld(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch, first.ID, true, "refused", &held); err != nil {
		t.Fatalf("AbortSuspendHeld: %v", err)
	}

	// AN ABORT NAMING NONE FORGETS THE LAST.
	second := suspend()
	if err := a.AbortSuspend(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch, second.ID, true, "the scratch"); err != nil {
		t.Fatalf("AbortSuspend: %v", err)
	}

	if got := wsOf(t, a, ws.ID).SuspendHolders; got != nil {
		t.Errorf("an abort naming no holders left the last refusal's %+v", *got)
	}

	// HOLDERS PAST THEIR BOUNDS ARE RECORDED AS NONE.
	third := suspend()
	tooMany := workspace.Holders{Named: make([]workspace.Holder, workspace.MaxHolders+1)}

	if err := a.AbortSuspendHeld(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch, third.ID, true, "refused", &tooMany); err != nil {
		t.Fatalf("AbortSuspendHeld: %v", err)
	}

	if got := wsOf(t, a, ws.ID).SuspendHolders; got != nil {
		t.Errorf("holders past their bounds were recorded: %+v", *got)
	}

	if err := a.AbortSuspendHeld(ctx, ws.ID, wsOf(t, a, ws.ID).Epoch, third.ID, true, "refused", &held); err != nil {
		t.Fatalf("AbortSuspendHeld: %v", err)
	}

	// ENDED, RECORDED ONCE; AND A SUSPENSION CARRIED OUT FORGETS THE LAST REFUSAL'S.
	fourth := suspend()

	if err := a.RecordGenerationEnded(ctx, fourth.ID, heldBy(42)); err != nil {
		t.Fatalf("RecordGenerationEnded: %v", err)
	}

	if err := a.RecordGenerationEnded(ctx, fourth.ID, heldBy(43)); err != nil {
		t.Fatalf("RecordGenerationEnded again: %v", err)
	}

	if err := a.RecordGenerationEnded(ctx, fourth.ID, tooMany); !errors.Is(err, ErrEvidenceRefused) {
		t.Errorf("ended holders past their bounds = %v, want refused", err)
	}

	if err := a.CompleteGeneration(ctx, fourth.ID, workspace.GenerationEvidence{
		Workspace: ws.ID, Generation: fourth.ID, Source: c.ID, Fingerprint: wsFingerprint, Record: "r", State: "s",
		Memory: "m", SystemSnap: "sys@g", VolumeSnap: "vol@g",
	}); err != nil {
		t.Fatalf("CompleteGeneration: %v", err)
	}

	gen, err := a.Generation(ctx, fourth.ID)
	if err != nil || gen.Ended == nil || gen.Ended.Named[0].PID != 42 {
		t.Errorf("the generation records it ended %+v (%v), want the first answer's", gen.Ended, err)
	}

	done := wsOf(t, a, ws.ID)
	if done.SuspendHolders != nil {
		t.Errorf("a suspension carried out left the last refusal's holders %+v", *done.SuspendHolders)
	}

	if done.SuspendEnded == nil || done.SuspendEnded.Named[0].PID != 42 {
		t.Errorf("a suspension carried out shows it ended %+v, want its generation's", done.SuspendEnded)
	}
}
