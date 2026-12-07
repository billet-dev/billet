package guestcheckout

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A TASK FOR A RUNNING WORKSPACE'S AGENT (#1623): its owner's start of the agent on its
// conversation, the task asked as the conversation's next turn, in the permission mode it names.
// It is an owner's start in every other way (start.go): judged at once, answered Accepted or
// Unsettled for a closed reason, and carried out after its answer. Unlike a start, it is refused
// while the agent says it is working on something, unless its owner interrupts that.
//
// ITS LINE IS SHORT AND ITS PROMPT FOLLOWS IT: "task <mode> <start|interrupt> <length>", then
// exactly that many bytes of prompt and a newline. A guest that predates it reads the line as
// one it does not know and answers Unread for WhyRequest, which its asker words as a golden to
// build again, and never meets a line too long to answer.

// RequestTask is a task's line's word.
const RequestTask = "task"

// The words a task's line says whether it interrupts what the agent is doing.
const (
	taskStart     = "start"
	taskInterrupt = "interrupt"
)

// MaxTaskPrompt bounds a task's prompt, as a scheduled run's is bounded (schedule.MaxPrompt).
const MaxTaskPrompt = 8 << 10

// TaskModes are the permission modes a task runs in, those a schedule is saved in
// (schedule.PermissionMode.Settable): never the agent's default, which waits for an approval.
var TaskModes = map[string]bool{"auto": true, "acceptEdits": true, "bypassPermissions": true}

// WhyWorking is a task asked, without interrupting, of an agent that says it is working (#1623).
const WhyWorking = "working"

// Task is a task its owner gives a running workspace's agent.
type Task struct {
	Prompt string
	Mode   string
	// Interrupt ends a session whose agent says it is working, as its owner's own act.
	Interrupt bool
}

// Check says t is a task a guest takes: a prompt of printable text, spaces, newlines and tabs,
// not blank, UTF-8, at most MaxTaskPrompt bytes; and a mode of TaskModes. Its words never quote
// the prompt.
func (t Task) Check() error {
	switch {
	case !TaskModes[t.Mode]:
		return errors.New("guestcheckout: a task's mode is auto, acceptEdits or bypassPermissions")
	case strings.TrimSpace(t.Prompt) == "":
		return errors.New("guestcheckout: a task's prompt is not blank")
	case len(t.Prompt) > MaxTaskPrompt:
		return fmt.Errorf("guestcheckout: a task's prompt is at most %d bytes", MaxTaskPrompt)
	case !utf8.ValidString(t.Prompt):
		return errors.New("guestcheckout: a task's prompt is UTF-8")
	}

	for _, r := range t.Prompt {
		if r != '\n' && r != '\t' && !unicode.IsPrint(r) && !unicode.Is(unicode.Zs, r) {
			return errors.New("guestcheckout: a task's prompt holds printable text, spaces, newlines and tabs")
		}
	}

	return nil
}

// TaskRequest is t's request, its line and its prompt, written whole as one write, to which the
// node's write adds the newline every request it writes ends with.
func TaskRequest(t Task) ([]byte, error) {
	if err := t.Check(); err != nil {
		return nil, err
	}

	how := taskStart
	if t.Interrupt {
		how = taskInterrupt
	}

	line := fmt.Sprintf("%s %s %s %d\n", RequestTask, t.Mode, how, len(t.Prompt))

	return append([]byte(line), t.Prompt...), nil
}

// taskLine says line is a task's: its word first. Whatever else it says is parseTask's to judge.
func taskLine(line string) bool { return strings.HasPrefix(line, RequestTask+" ") }

// parseTask reads a task's line and then its prompt from r: the line's word, a mode of TaskModes,
// start or interrupt, and the prompt's length in bytes, written as Itoa writes it; then exactly
// that many bytes, a task Check takes. Anything else is no task.
func parseTask(line string, r io.Reader) (Task, bool) {
	fields := strings.Split(line, " ")
	if len(fields) != 4 || fields[0] != RequestTask {
		return Task{}, false
	}

	n, err := strconv.Atoi(fields[3])
	if err != nil || n < 1 || n > MaxTaskPrompt || strconv.Itoa(n) != fields[3] {
		return Task{}, false
	}

	var interrupt bool

	switch fields[2] {
	case taskStart:
	case taskInterrupt:
		interrupt = true
	default:
		return Task{}, false
	}

	// THE PROMPT AND THE ONE NEWLINE ITS ASKER ENDS IT WITH, read whole: a length short of what
	// was sent is no task, and nothing of it is left unread on the connection.
	prompt := make([]byte, n+1)
	if _, err := io.ReadFull(r, prompt); err != nil || prompt[n] != '\n' {
		return Task{}, false
	}

	prompt = prompt[:n]

	t := Task{Prompt: string(prompt), Mode: fields[1], Interrupt: interrupt}
	if t.Check() != nil {
		return Task{}, false
	}

	return t, true
}
