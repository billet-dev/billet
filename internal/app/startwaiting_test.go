package app

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// resumeRefused is a running workspace suspended through ctl and asked to resume, its host answering
// every resume not attempted.
func resumeRefused(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, wire *scriptedWire,
) workspace.Workspace {
	t.Helper()

	ctx := t.Context()
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)

	if err := ctl.Suspend(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s (%v), want suspended", got.State, err)
	}

	wire.mu.Lock()
	wire.unattempted = true
	wire.mu.Unlock()

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	return ws
}

// A RESUME ITS HOST KEEPS NOT ATTEMPTING IS ASKED AGAIN LESS AND LESS OFTEN, never more than five
// minutes apart, and a new node process is asked at once (#1687's follow-up): a host that cannot take
// it is not asked every pass for ever.
func TestAResumeNotAttemptedIsAskedAgainLessOften(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	keys := &countingGenerationKeys{}
	ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now), workspacectl.WithGenerationKeys(keys))
	resumeRefused(t, ctl, a, wire)

	// A HELD PASS PREPARES NOTHING FOR THE RESUME IT HOLDS: its generation key is asked once an ask,
	// never on a pass that sends none.
	pass := func() int {
		t.Helper()

		before, keysBefore := wire.count(nodeapi.CommandWorkspaceResume), keys.resumes()

		if err := ctl.Pass(context.WithoutCancel(t.Context())); err != nil {
			t.Logf("the pass reported: %v", err)
		}

		after := wire.count(nodeapi.CommandWorkspaceResume)
		if asked := keys.resumes() - keysBefore; asked != after-before {
			t.Errorf("a pass that sent %d resumes asked %d generation keys, want one for each", after-before, asked)
		}

		return after
	}

	if n := pass(); n != 1 {
		t.Fatalf("the first pass asked %d resumes, want 1", n)
	}

	// EVERY PASS WITHIN ITS WAIT ASKS NOTHING; the first past it asks once, and the wait doubles.
	for i, wait := range []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second} {
		clock.advance(wait - time.Second)

		if n := pass(); n != i+1 {
			t.Fatalf("a pass %s into a %s wait asked %d resumes, want %d", wait-time.Second, wait, n, i+1)
		}

		clock.advance(time.Second)

		if n := pass(); n != i+2 {
			t.Fatalf("a pass at the end of a %s wait asked %d resumes, want %d", wait, n, i+2)
		}
	}

	// NEVER MORE THAN FIVE MINUTES APART, and five apart once it has waited long.
	for range 12 {
		clock.advance(5 * time.Minute)
		pass()
	}

	before := wire.count(nodeapi.CommandWorkspaceResume)

	clock.advance(5*time.Minute - time.Second)

	if n := pass(); n != before {
		t.Errorf("a resume asked again before five minutes passed: %d, want %d", n, before)
	}

	clock.advance(time.Second)

	if n := pass(); n != before+1 {
		t.Errorf("a resume five minutes after its last ask asked %d, want %d", n, before+1)
	}

	// A NEW NODE PROCESS IS ASKED AT ONCE: what the last one answered is not its.
	wire.mu.Lock()
	wire.incarnation = "inc-restarted"
	wire.mu.Unlock()

	if n := pass(); n != before+2 {
		t.Errorf("a resume asked of a new node process at once: %d, want %d", n, before+2)
	}
}

// A START THAT IS NOT A RESUME IS ASKED AGAIN EVERY PASS, as before (#1687's follow-up): a create, a
// fork, a build and a browser session each have a window of their own to start in, or none.
func TestAStartThatIsNoResumeIsAskedAgainEveryPass(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	clock := newTestClock()
	ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
	wire.unattempted = true

	if _, _, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img@g1", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	}); err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	passes(t, ctl, 4)

	if n := wire.count(nodeapi.CommandGoldenBuild); n != 4 {
		t.Errorf("four passes asked %d builds, want one each", n)
	}
}

// A RESUME ITS HOST KEEPS NOT ATTEMPTING IS SAID ONCE IT HAS WAITED TEN MINUTES (#1687's follow-up):
// once as a warning, and on its workspace, which its show reads, and cleared by the start that runs.
func TestAResumeWaitingPastItsThresholdIsSaidOnItsWorkspace(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	clock := newTestClock()

	var logs bytes.Buffer

	ctl, a, wire, _, _ := controllerLogging(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		slog.New(slog.NewTextHandler(&logs, nil)), workspacectl.WithClock(clock.now))
	ws := resumeRefused(t, ctl, a, wire)

	// NINE MINUTES OF REFUSALS SAY NOTHING; TEN SAY IT, ONCE.
	for range 9 {
		passes(t, ctl, 1)
		clock.advance(time.Minute)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.StartWaiting != "" || strings.Contains(logs.String(), "past its threshold") {
		t.Fatalf("a resume waiting nine minutes was said: %q", got.StartWaiting)
	}

	for range 12 {
		clock.advance(time.Minute)
		passes(t, ctl, 1)
	}

	got, err = a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateResuming || !strings.Contains(got.StartWaiting, "has not taken it") ||
		strings.Contains(got.StartWaiting, "no node process") || got.StartWaitingSince == "" {
		t.Fatalf("a resume waiting past its threshold is %s, waiting %q since %q (%v); want said on its workspace",
			got.State, got.StartWaiting, got.StartWaitingSince, err)
	}

	if waiting, since := got.WaitingStart(); waiting != got.StartWaiting || since != got.StartWaitingSince {
		t.Errorf("a resuming workspace shows %q since %q, want what was recorded", waiting, since)
	}

	if n := strings.Count(logs.String(), "past its threshold"); n != 1 {
		t.Errorf("the waiting resume was warned of %d times, want once", n)
	}

	// THE START THAT RUNS CLEARS IT.
	wire.mu.Lock()
	wire.unattempted = false
	wire.mu.Unlock()

	clock.advance(5 * time.Minute)
	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateRunning ||
		got.StartWaiting != "" || got.StartWaitingSince != "" {
		t.Errorf("the resume that ran is %s, waiting %q since %q (%v); want running, waiting on nothing", got.State,
			got.StartWaiting, got.StartWaitingSince, err)
	}
}

// A WAITING RESUME'S NOTE IS ITS OWN COMPUTE'S AND SHOWN ONLY WHILE IT RESUMES (#1687's follow-up):
// a note for another compute records nothing, a workspace no longer resuming shows nothing whatever
// was recorded, the first time is kept, and its words are billet's, never its host's.
func TestAWaitingResumesNoteIsItsOwnComputesAlone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := resumeRefused(t, ctl, a, wire)

	passes(t, ctl, 1)

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateResuming {
		t.Fatalf("the workspace is %s (%v), want resuming", got.State, err)
	}

	first := time.Now().Add(-time.Hour)

	if err := a.NoteStartWaiting(ctx, ws.ID, got.CurrentCompute, "", first); err != nil {
		t.Fatalf("NoteStartWaiting: %v", err)
	}

	noted, err := a.Workspace(ctx, ws.ID)
	if err != nil || noted.StartWaiting != "its host gave no reason" {
		t.Fatalf("a note with no reason recorded %q (%v), want said so", noted.StartWaiting, err)
	}

	// A LATER NOTE FOR THE SAME RESUME KEEPS THE FIRST TIME.
	if err := a.NoteStartWaiting(ctx, ws.ID, got.CurrentCompute, "later", time.Now()); err != nil {
		t.Fatal(err)
	}

	if later, err := a.Workspace(ctx, ws.ID); err != nil || later.StartWaiting != "later" ||
		later.StartWaitingSince != noted.StartWaitingSince {
		t.Errorf("a later note recorded %q since %q, want its words since the first %q", later.StartWaiting,
			later.StartWaitingSince, noted.StartWaitingSince)
	}

	noted, err = a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	// SHOWN ONLY WHILE RESUMING.
	shown := noted
	shown.State = workspace.StateRunning

	if waiting, since := shown.WaitingStart(); waiting != "" || since != "" {
		t.Errorf("a workspace not resuming shows a waiting start %q since %q", waiting, since)
	}

	// ANOTHER COMPUTE RECORDS NOTHING.
	if err := a.NoteStartWaiting(ctx, ws.ID, "ffffffffffffffffffffffffffffffff", "another's", time.Now()); err != nil {
		t.Fatal(err)
	}

	if again, err := a.Workspace(ctx, ws.ID); err != nil || again.StartWaiting != noted.StartWaiting {
		t.Errorf("a note for another compute replaced it with %q", again.StartWaiting)
	}
}

// countingGenerationKeys is fixedGenerationKeys, counting the keys asked for a resume.
type countingGenerationKeys struct {
	fixedGenerationKeys

	mu     sync.Mutex
	resume int
}

func (k *countingGenerationKeys) GenerationKey(ctx context.Context, workspaceID string, create bool,
) (string, *nodeapi.Credential, error) {
	if !create {
		k.mu.Lock()
		k.resume++
		k.mu.Unlock()
	}

	return k.fixedGenerationKeys.GenerationKey(ctx, workspaceID, create)
}

func (k *countingGenerationKeys) resumes() int {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.resume
}

// A RESUME ITS DENY LIST REFUSED SAYS WHAT THE OPERATOR MUST CHANGE AT ONCE (#1470): which deny entry
// covers which storage network, the operator's own configuration, on the workspace from the first
// answer, never only after it has waited; and only from a process at the wire that says it, whose
// prefixes read as prefixes.
func TestAResumeItsDenyListRefusedSaysWhatToChangeAtOnce(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		wire   int
		denied *nodeapi.StorageDenial
		said   bool
	}{
		"at the wire":              {nodeapi.VersionStorageDenied, &nodeapi.StorageDenial{Deny: "10.20.0.0/16", Storage: "10.20.0.0/24"}, true},
		"below the wire":           {nodeapi.VersionStorageDenied - 1, &nodeapi.StorageDenial{Deny: "10.20.0.0/16", Storage: "10.20.0.0/24"}, false},
		"a deny that is no prefix": {nodeapi.VersionStorageDenied, &nodeapi.StorageDenial{Deny: "everything", Storage: "10.20.0.0/24"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newTestClock()
			ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now),
				workspacectl.WithGenerationKeys(&countingGenerationKeys{}))
			ws := resumeRefused(t, ctl, a, wire)

			wire.mu.Lock()
			wire.storageDenied = tc.denied
			wire.wires = map[string]int{ctlNode: tc.wire}
			wire.mu.Unlock()

			passes(t, ctl, 1)

			got, err := a.Workspace(t.Context(), ws.ID)
			if err != nil {
				t.Fatal(err)
			}

			waiting, _ := got.WaitingStart()
			named := strings.Contains(waiting, "deny's 10.20.0.0/16 covers 10.20.0.0/24")

			if named != tc.said {
				t.Fatalf("after one answer the workspace says it waits %q; want the denial said %t", waiting, tc.said)
			}

			if !tc.said && waiting != "" {
				t.Fatalf("a denial it may not say was said at once as %q", waiting)
			}
		})
	}
}

// A DENIAL THAT PASSED IS NEVER SAID ON (#1470): the deny list fixed, a resume then not attempted
// for a reason without words of its own is forgotten until its threshold, and said only then.
func TestAStorageDenialThatPassedIsForgottenUntilTheThreshold(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now),
		workspacectl.WithGenerationKeys(&countingGenerationKeys{}))
	ws := resumeRefused(t, ctl, a, wire)

	wire.mu.Lock()
	wire.storageDenied = &nodeapi.StorageDenial{Deny: "10.20.0.0/16", Storage: "10.20.0.0/24"}
	wire.wires = map[string]int{ctlNode: nodeapi.VersionStorageDenied}
	wire.mu.Unlock()

	passes(t, ctl, 1)

	waiting := func() string {
		t.Helper()

		got, err := a.Workspace(t.Context(), ws.ID)
		if err != nil {
			t.Fatal(err)
		}

		w, _ := got.WaitingStart()

		return w
	}

	if w := waiting(); !strings.Contains(w, "covers 10.20.0.0/24") {
		t.Fatalf("the denial was said as %q", w)
	}

	wire.mu.Lock()
	wire.storageDenied = nil
	wire.mu.Unlock()

	for range 3 {
		clock.advance(time.Minute)
		passes(t, ctl, 1)
	}

	if w := waiting(); w != "" {
		t.Fatalf("three minutes after the denial passed the workspace still says %q, want nothing", w)
	}

	// ITS ASKS BACK OFF, so the threshold is said at the first ask past it.
	for range 20 {
		clock.advance(time.Minute)
		passes(t, ctl, 1)
	}

	if w := waiting(); w == "" || strings.Contains(w, "covers") {
		t.Fatalf("past its threshold the workspace says %q, want its host not taking it", w)
	}
}
