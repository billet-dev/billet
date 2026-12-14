package guest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestcheckout"
)

// working runs an attempt whose session is up and whose hooks last recorded event.
func working(t *testing.T, ow *owned, event string) {
	t.Helper()

	a := ow.begin(t, "")
	withEvents(t, ow.c, "populated 1\n")

	state := map[string]string{"UserPromptSubmit": "working", "Notification": "waiting", "Stop": "finished"}[event]
	if err := writeAgentState(ow.c.state, state, a, hook(event, conversation), time.Now()); err != nil {
		t.Fatal(err)
	}
}

// AN OWNER'S TASK IS NEVER GIVEN OVER WHAT ITS AGENT SAYS IT IS WORKING ON, UNLESS INTERRUPTED
// (#1623): refused working, admitted waiting or finished, admitted working when it interrupts; a
// task that is not one is could-not-tell. An admitted task is a restart: its session ended first.
func TestAnOwnersTaskWaitsForItsAgentUnlessItInterrupts(t *testing.T) {
	t.Parallel()

	task := func(interrupt bool) *guestcheckout.Task {
		return &guestcheckout.Task{Prompt: "Fix the flaky test.", Mode: "acceptEdits", Interrupt: interrupt}
	}

	for name, c := range map[string]struct {
		event string
		task  *guestcheckout.Task
		why   string
	}{
		"working":                {event: "UserPromptSubmit", task: task(false), why: guestcheckout.WhyWorking},
		"working, interrupted":   {event: "UserPromptSubmit", task: task(true)},
		"waiting":                {event: "Notification", task: task(false)},
		"finished":               {event: "Stop", task: task(false)},
		"a mode it may not run":  {event: "Stop", task: &guestcheckout.Task{Prompt: "Fix it.", Mode: "default"}, why: guestcheckout.WhyAgent},
		"a prompt it may not be": {event: "Stop", task: &guestcheckout.Task{Prompt: "  ", Mode: "auto"}, why: guestcheckout.WhyAgent},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ow := newOwned(t)
			working(t, ow, c.event)

			a := ow.o.Admit(t.Context(), guestcheckout.StartAsk{Restart: c.task.Interrupt, Task: c.task})

			if c.why != "" {
				if a.Why != c.why || a.Start != nil {
					t.Fatalf("admitted %+v, want refused %s", a, c.why)
				}

				if _, err := os.Stat(ow.o.task); err == nil {
					t.Error("a refused task left its prompt")
				}

				return
			}

			if a.Why != "" || a.Start == nil {
				t.Fatalf("admitted %+v, want a start", a)
			}

			// CARRIED OUT: its prompt left, root's, and its ticket an owner's restart naming the task.
			// WHAT BECAME OF ITS START IS THE FAKES' TO SAY; what it left before is asserted below.
			if err := a.Start(t.Context()); err != nil {
				t.Logf("the start: %v", err)
			}

			raw, err := os.ReadFile(ow.o.task)
			if err != nil || string(raw) != c.task.Prompt {
				t.Fatalf("the task left %q (%v), want its prompt", raw, err)
			}

			r, err := readRestart(ow.o.settle.ticket, ow.c.rootOnly)
			if err != nil || !r.Owner || !r.Task || r.Mode != c.task.Mode || !r.Stop {
				t.Fatalf("its ticket is %+v (%v), want an owner's task in %s ending its session", r, err, c.task.Mode)
			}

			if ow.reloads != 1 {
				t.Errorf("the task asked %d reloads, want 1", ow.reloads)
			}
		})
	}
}

// AN OWNER'S TASK IS ITS CONVERSATION'S NEXT TURN, IN ITS MODE, AND ITS ATTEMPT'S ALONE (#1623):
// the start a task's ticket asks resumes its conversation with the task's prompt file as its last
// argument, and no other ticket's does.
func TestAnOwnersTaskIsItsConversationsNextTurn(t *testing.T) {
	t.Parallel()

	ow := newOwned(t)
	a := ow.begin(t, "")
	cfg := agentStartConfig{attempt: ow.c.attempt, state: ow.c.state, conversation: conversation, billet: "/billet",
		claude: "/claude", name: "w"}
	request := strings.Repeat("ab", 16)

	if err := writeRootRecord(ow.o.settle.ticket, agentRestart{Attempt: a.id, Request: request, Owner: true,
		Task: true, Mode: "bypassPermissions"}); err != nil {
		t.Fatal(err)
	}

	got, _, err := restartOf(cfg, ow.o.settle.ticket, ow.c.rootOnly)
	if err != nil || got.turn != ownerTaskFile || got.permissionMode != "bypassPermissions" || !got.resume ||
		got.prompt != "" || got.continued {
		t.Fatalf("a task's start is %+v (%v), want a resume asking the task in its mode", got, err)
	}

	cmd := got.command()
	if i := slices.Index(cmd, "--prompt"); i < 0 || i+1 >= len(cmd) || cmd[i+1] != ownerTaskFile ||
		!slices.Contains(cmd, "--resume") || !slices.Contains(cmd, "bypassPermissions") {
		t.Errorf("a task's command is %q, want its prompt file on a resume in its mode", cmd)
	}

	// AN OWNER'S START WITHOUT A TASK ASKS NOTHING.
	if err := writeRootRecord(ow.o.settle.ticket, agentRestart{Attempt: a.id, Request: request,
		Owner: true}); err != nil {
		t.Fatal(err)
	}

	if got, _, err := restartOf(cfg, ow.o.settle.ticket, ow.c.rootOnly); err != nil || got.turn != "" ||
		slices.Contains(got.command(), "--prompt") {
		t.Errorf("an owner's start without a task is %+v (%v), want no turn", got, err)
	}

	// A TASK ONLY AN OWNER'S, IN A MODE OF THE SET, AND A MODE ONLY A TASK'S.
	for name, r := range map[string]agentRestart{
		"a settle's task":     {Attempt: a.id, Request: request, Settle: true, Task: true, Mode: "auto"},
		"the agent's default": {Attempt: a.id, Request: request, Owner: true, Task: true, Mode: "default"},
		"a task with no mode": {Attempt: a.id, Request: request, Owner: true, Task: true},
		"a mode with no task": {Attempt: a.id, Request: request, Owner: true, Mode: "auto"},
	} {
		if err := writeRootRecord(ow.o.settle.ticket, r); err != nil {
			t.Fatal(err)
		}

		if _, err := readRestart(ow.o.settle.ticket, ow.c.rootOnly); err == nil {
			t.Errorf("%s was read as a ticket", name)
		}
	}
}

// A TASK ON A SCHEDULED RUN'S WORKSPACE LATCHES ITS RUN FINISHED BEFORE ANYTHING IS ASKED (#1623):
// the run is over, since the plane gives no task while one holds it, and no later start of the
// agent is told to go on, with the run's prompt or with the task. A plain workspace's task latches
// nothing.
func TestATaskOnAScheduledRunsWorkspaceLatchesItsFinish(t *testing.T) {
	t.Parallel()

	for name, scheduled := range map[string]bool{"a scheduled run's": true, "a plain workspace's": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ow := newOwned(t)

			if scheduled {
				raw, err := json.Marshal(agentRequest{Checkout: "/work/acme/web", Name: "nightly",
					Conversation: conversation, Prompt: "Fix it nightly.", PermissionMode: "auto"})
				if err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(ow.o.request, raw, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// WAITING, NEVER FINISHED: only the task's own latch can write it.
			working(t, ow, "Notification")

			attempt, err := readAttempt(ow.c.attempt, ow.c.rootOnly)
			if err != nil {
				t.Fatal(err)
			}

			a := ow.o.Admit(t.Context(), guestcheckout.StartAsk{Task: &guestcheckout.Task{Prompt: "Now this.",
				Mode: "auto"}})
			if a.Start == nil {
				t.Fatalf("refused %s", a.Why)
			}

			// WHAT BECAME OF ITS START IS THE FAKES' TO SAY; what it left before is asserted below.
			if err := a.Start(t.Context()); err != nil {
				t.Logf("the start: %v", err)
			}

			latched, err := latchedFinish(ow.o.finished, ow.c.rootOnly)
			if err != nil || (latched == attempt) != scheduled || !scheduled && latched != "" {
				t.Errorf("latched %q (%v), want the replaced attempt %q latched only on a scheduled run's", latched, err,
					attempt)
			}
		})
	}
}

// AN OWNER'S START NAMING A NEW CONVERSATION CARRIES IT IN ITS TICKET (#1526), and the start that
// takes the ticket up begins it under its id, never resumes it: its command names the id with
// --session-id. A conversation that is not a lower-case UUID, or beside a task, is could-not-tell.
func TestAnOwnersNewConversationIsCarriedInItsTicket(t *testing.T) {
	t.Parallel()

	// A PLAIN START OF AN AGENT UP IS REFUSED RUNNING, a new conversation or not: its owner asks a restart.
	ow := newOwned(t)
	working(t, ow, "Stop")

	if a := ow.o.Admit(t.Context(), guestcheckout.StartAsk{Conversation: another}); a.Why != guestcheckout.WhyRunning {
		t.Fatalf("a plain start of an agent up was admitted %+v, want refused running", a)
	}

	{
		ow := newOwned(t)
		working(t, ow, "Stop")

		a := ow.o.Admit(t.Context(), guestcheckout.StartAsk{Restart: true, Conversation: another})
		if a.Why != "" || a.Start == nil {
			t.Fatalf("admitted %+v, want a start", a)
		}

		// WHAT BECAME OF ITS START IS THE FAKES' TO SAY; its ticket is asserted below.
		if err := a.Start(t.Context()); err != nil {
			t.Logf("the start: %v", err)
		}

		r, err := readRestart(ow.o.settle.ticket, ow.c.rootOnly)
		if err != nil || !r.Owner || r.Conversation != another || r.Task {
			t.Fatalf("its ticket is %+v (%v), want an owner's start naming %s", r, err, another)
		}

		// RECORDED AT ITS ADMISSION, before its answer, for every later start.
		var recorded agentConversation
		if err := readRootRecord(ow.o.conversation, ow.c.rootOnly, conversationMembers, &recorded); err != nil ||
			recorded.Conversation != another {
			t.Fatalf("the new conversation is recorded as %+v (%v), want %s", recorded, err, another)
		}

		cfg := agentStartConfig{attempt: ow.c.attempt, state: ow.c.state, conversation: conversation,
			billet: "/billet", claude: "/claude", name: "w"}

		got, _, err := restartOf(cfg, ow.o.settle.ticket, ow.c.rootOnly)
		if err != nil || got.conversation != another || got.resume || got.beganHere {
			t.Fatalf("the start its ticket asks is %+v (%v), want a begin of %s", got, err, another)
		}

		argv := got.argv()
		if i := slices.Index(argv, "--session-id"); i < 0 || i+1 >= len(argv) || argv[i+1] != another ||
			slices.Contains(argv, "--resume") {
			t.Errorf("the new conversation's start is %q, want it begun under %s", argv, another)
		}
	}

	for name, ask := range map[string]guestcheckout.StartAsk{
		"in capitals":   {Conversation: strings.ToUpper(another)},
		"not one":       {Conversation: "not-a-conversation"},
		"beside a task": {Conversation: another, Task: &guestcheckout.Task{Prompt: "Fix it.", Mode: "auto"}},
	} {
		ow := newOwned(t)
		working(t, ow, "Stop")

		if a := ow.o.Admit(t.Context(), ask); a.Why != guestcheckout.WhyAgent || a.Start != nil {
			t.Errorf("a new conversation %s was admitted %+v, want could-not-tell", name, a)
		}
	}
}

// AN OWNER'S NEW CONVERSATION IS RECORDED ONLY ONCE ITS START IS CARRIED OUT (#1526), its answer
// having reached its asker: nothing at its admission, nothing where it is abandoned, and the new one,
// for every later start, as the carried-out start's first act.
func TestAnOwnersNewConversationIsRecordedOnceItsStartIsCarriedOut(t *testing.T) {
	t.Parallel()

	ow := newOwned(t)
	working(t, ow, "Stop")

	a := ow.o.Admit(t.Context(), guestcheckout.StartAsk{Restart: true, Conversation: another})
	if a.Abandon == nil || a.Start == nil {
		t.Fatalf("admitted %+v, want a start", a)
	}

	if _, err := os.Lstat(ow.o.conversation); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("its admission recorded the new conversation (%v), want nothing yet", err)
	}

	a.Abandon()

	if _, err := os.Lstat(ow.o.conversation); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an abandoned start recorded the new conversation (%v)", err)
	}

	ow = newOwned(t)
	working(t, ow, "Stop")

	a = ow.o.Admit(t.Context(), guestcheckout.StartAsk{Restart: true, Conversation: another})
	if a.Start == nil {
		t.Fatalf("admitted %+v, want a start", a)
	}

	if err := a.Start(t.Context()); err != nil {
		t.Logf("the start: %v", err)
	}

	var got agentConversation
	if err := readRootRecord(ow.o.conversation, ow.c.rootOnly, conversationMembers, &got); err != nil ||
		got.Conversation != another {
		t.Errorf("a carried-out start recorded %+v (%v), want %s", got, err, another)
	}
}

// A NEW CONVERSATION THE ACCEPTED START COULD NOT RECORD IS STILL CARRIED OUT (#1526): its ticket names
// it, for the unit's start to begin and record again, rather than the start ending on the old one.
func TestAnUnrecordedNewConversationIsStillCarriedInItsTicket(t *testing.T) {
	t.Parallel()

	ow := newOwned(t)
	working(t, ow, "Stop")

	// A RECORD NO WRITE CAN PUT IN PLACE: its parent is a file.
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	ow.o.conversation = filepath.Join(parent, "agent-conversation")

	a := ow.o.Admit(t.Context(), guestcheckout.StartAsk{Restart: true, Conversation: another})
	if a.Start == nil {
		t.Fatalf("admitted %+v, want a start", a)
	}

	if err := a.Start(t.Context()); err != nil {
		t.Logf("the start: %v", err)
	}

	r, err := readRestart(ow.o.settle.ticket, ow.c.rootOnly)
	if err != nil || !r.Owner || r.Conversation != another {
		t.Fatalf("its ticket is %+v (%v), want an owner's start naming %s, carried out all the same", r, err, another)
	}
}
