package guestcheckout

import (
	"bufio"
	"io"
	"reflect"
	"strings"
	"testing"
)

// askTask writes request whole, with the newline a node adds after it, and reads the answer.
func askTask(t *testing.T, srv *Server, request []byte) Report {
	t.Helper()

	conn, done := serve(t, t.Context(), srv)
	defer conn.Close()

	// A WRITE THE SERVER LEAVES UNREAD ENDS WITH THE CONNECTION, which the test closes.
	go func() {
		if _, err := conn.Write(append(request, '\n')); err != nil {
			return
		}
	}()

	rep, err := ReadReport(bufio.NewReader(conn))
	if err != nil {
		t.Fatalf("read the answer to a task: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("the server: %v", err)
	}

	return rep
}

// A TASK REACHES ITS STARTER WHOLE (#1623): its prompt byte for byte, newlines and all, its mode,
// and whether it interrupts; and is answered as its starter judges it, WhyWorking among the
// reasons an answer may give.
func TestATaskReachesItsStarterWhole(t *testing.T) {
	t.Parallel()

	prompt := "Fix the flaky test.\n\tThen say what it was."

	for _, interrupt := range []bool{false, true} {
		starter := &fakeStarter{}
		req, err := TaskRequest(Task{Prompt: prompt, Mode: "acceptEdits", Interrupt: interrupt})
		if err != nil {
			t.Fatal(err)
		}

		rep := askTask(t, &Server{Checkout: &fakeCheckout{}, Starter: starter}, req)
		if rep.State != Accepted {
			t.Fatalf("a task answered %+v, want accepted", rep)
		}

		starter.mu.Lock()
		got, restarts := starter.tasks, starter.restarts
		starter.mu.Unlock()

		if len(got) != 1 || got[0] == nil || !reflect.DeepEqual(*got[0],
			Task{Prompt: prompt, Mode: "acceptEdits", Interrupt: interrupt}) || restarts[0] != interrupt {
			t.Errorf("the starter was asked %+v (restart %v), want the task whole, interrupt %t", got, restarts, interrupt)
		}
	}

	working, err := TaskRequest(Task{Prompt: "Fix it.", Mode: "auto"})
	if err != nil {
		t.Fatal(err)
	}

	if rep := askTask(t, &Server{Checkout: &fakeCheckout{}, Starter: &fakeStarter{why: WhyWorking}},
		working); rep.State != Unsettled || rep.Why != WhyWorking {
		t.Errorf("a task of a working agent answered %+v, want unsettled for working", rep)
	}
}

// A TASK THAT IS NOT ONE IS ANSWERED AS A REQUEST NOT KNOWN, and its starter never asked: a mode
// outside the set, a length that is not its prompt's (one short of it, the newline not where it
// says), a prompt that is blank or holds a control character, a prompt past its bound. A prompt
// cut short by an asker that gave up asks nothing either.
func TestATaskThatIsNotOneAsksNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		request string
		// cut ends the asker's side after its request, which the guest reads to its end.
		cut bool
	}{
		"the agent's default":          {request: "task default start 7\nFix it.\n"},
		"no mode":                      {request: "task  start 7\nFix it.\n"},
		"neither start nor interrupt":  {request: "task auto now 7\nFix it.\n"},
		"a length short of its prompt": {request: "task auto start 6\nFix it.\n"},
		"a length of nothing":          {request: "task auto start 0\n"},
		"a length with a sign":         {request: "task auto start +7\nFix it.\n"},
		"a blank prompt":               {request: "task auto start 3\n   \n"},
		"a control character":          {request: "task auto start 6\nFix\x1bit\n"},
		"a prompt past its bound":      {request: "task auto start 8193\n" + strings.Repeat("x", 8193) + "\n"},
		"a prompt cut short":           {request: "task auto start 70\nFix it.", cut: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			starter := &fakeStarter{}

			conn, done := serve(t, t.Context(), &Server{Checkout: &fakeCheckout{}, Starter: starter})
			defer conn.Close()

			go func() {
				if _, err := io.WriteString(conn, tc.request); err != nil {
					return
				}

				if tc.cut {
					_ = conn.Close()
				}
			}()

			rep, err := ReadReport(bufio.NewReader(conn))

			// ANSWERED, unless its asker cut it short and is gone.
			if !tc.cut && (err != nil || rep.State != Unread || rep.Why != WhyRequest) {
				t.Errorf("answered %+v (%v), want unread for the request", rep, err)
			}

			_ = conn.Close()
			<-done

			if got := starter.asked(); len(got) != 0 {
				t.Errorf("the starter was asked %v", got)
			}
		})
	}
}

// A TASK'S LINE IS SHORT ENOUGH FOR A GUEST THAT PREDATES IT TO ANSWER, at its longest: such a
// guest answers any line past maxRequest by dropping the connection, which its asker cannot read.
func TestATasksLineFitsAnOlderGuestsBound(t *testing.T) {
	t.Parallel()

	req, err := TaskRequest(Task{Prompt: strings.Repeat("x", MaxTaskPrompt), Mode: "bypassPermissions",
		Interrupt: true})
	if err != nil {
		t.Fatal(err)
	}

	line, _, _ := strings.Cut(string(req), "\n")
	if len(line) > maxRequest || !strings.HasPrefix(line, RequestTask+" ") {
		t.Errorf("a task's line is %q, %d bytes, past an older guest's %d", line, len(line), maxRequest)
	}

	for _, bad := range []Task{{Prompt: "", Mode: "auto"}, {Prompt: "x", Mode: "default"},
		{Prompt: strings.Repeat("x", MaxTaskPrompt+1), Mode: "auto"}, {Prompt: "a\x00b", Mode: "auto"}} {
		if _, err := TaskRequest(bad); err == nil {
			t.Errorf("TaskRequest(%q in %q) made a request", bad.Prompt[:min(len(bad.Prompt), 8)], bad.Mode)
		}
	}
}
