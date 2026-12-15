package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/cli"
)

// `billet ws agent task` (#1623): a workspace's owner gives its running agent a task, asked as its
// conversation's next turn, the agent's session ended and its conversation resumed with it. Its
// guest refuses it while the agent says it is working, unless --interrupt ends what it is doing,
// and carries it out after it accepts it, so the command follows the workspace's agent as a start
// is followed. An agent that crashes while on the task comes back on its conversation and is not
// told to go on: its owner gives the task again, or says to go on.

const taskUsage = "billet ws agent task <workspace> (--prompt TASK | --prompt-file FILE) [--permission-mode MODE] " +
	"[--interrupt]"

// agentTask is `billet ws agent task`.
func agentTask(ctx context.Context, env cli.Env, args []string) error {
	// A WORKSPACE IS NAMED BY ITS HEXADECIMAL ID, so neither word is ever one.
	if len(args) > 0 && (args[0] == "confirm" || args[0] == "discard") {
		return decideTask(ctx, env, args[0], args[1:])
	}

	fs := cli.NewFlagSet("billet ws agent task", env.Stdout)
	c := addCommon(fs)
	task := scheduleFlags{
		prompt:     fs.String("prompt", "", "the task its agent is asked next, at most 8 KiB"),
		promptFile: fs.String("prompt-file", "", "a file holding the task, `-` for standard input"),
	}
	mode := fs.String("permission-mode", "", "auto, acceptEdits or bypassPermissions; absent, auto, which runs "+
		"what Claude Code judges safe and asks nobody")
	interrupt := fs.Bool("interrupt", false, "end what the agent is working on to give it this task")
	timeout := fs.Duration("timeout", agentFollowFor, "how long to follow the task's start before saying it is "+
		"still under way")

	id, err := oneID(fs, args, taskUsage)
	if err != nil {
		return err
	}

	// A TASK GIVEN EMPTY, as an unset variable gives it, is a mistake, never an agent asked nothing.
	for _, name := range []string{"prompt", "prompt-file"} {
		if given(fs)[name] && fs.Lookup(name).Value.String() == "" {
			return fmt.Errorf("--%s names a task, and it was given empty", name)
		}
	}

	prompt, prompted, err := task.promptText(env.Stdin)

	switch {
	case err != nil:
		return err
	case !prompted:
		return errors.New("usage: " + taskUsage)
	case prompt == "":
		return errors.New("--prompt-file named an empty task")
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var answer apiwire.GiveTaskResponse

	if err := cl.do(ctx, http.MethodPost, "/api/v1/workspaces/"+id+"/agent/task",
		apiwire.GiveTaskRequest{Prompt: prompt, PermissionMode: apiwire.SettableMode(*mode), Interrupt: *interrupt}, &answer); err != nil {
		return err
	}

	// AN ANSWER FOR ANOTHER WORKSPACE, ANOTHER ASK, OR WITHOUT ITS START'S IDENTITY, is not this one's;
	// one naming no mode was asked auto.
	asked := *mode
	if asked == "" {
		asked = "auto"
	}

	if answer.Workspace != id || answer.Interrupt != *interrupt || string(answer.PermissionMode) != asked ||
		!startRequestRe.MatchString(answer.Request) {
		return fmt.Errorf("the control plane's answer to the task (workspace %q, mode %q, interrupt %t) is not this ask; "+
			"whether it was given is not known", answer.Workspace, answer.PermissionMode, answer.Interrupt)
	}

	if !*c.asJSON {
		_, _ = fmt.Fprintf(env.Stdout, "%s's guest accepted the task for its agent, in %s; following it.\n", id,
			answer.PermissionMode)
	}

	outcome, agent, err := followAgent(ctx, cl, id, answer.Request, *timeout, "task")
	if err != nil {
		return err
	}

	return taskEnded(env.Stdout, id, answer, outcome, agent, *c.asJSON)
}

// taskEnded says what became of the task's start, as JSON or in words, and fails for anything but
// a start that stayed up.
func taskEnded(out io.Writer, id string, answer apiwire.GiveTaskResponse, outcome apiwire.AgentStartOutcome, agent *apiwire.AgentState,
	asJSON bool,
) error {
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")

		if err := enc.Encode(struct {
			apiwire.GiveTaskResponse
			Outcome apiwire.AgentStartOutcome `json:"outcome"`
			Agent   *apiwire.AgentState       `json:"agent,omitempty"`
		}{answer, outcome, agent}); err != nil {
			return err
		}
	} else {
		_, _ = fmt.Fprintln(out, startWords(outcome))

		if agent != nil {
			_, _ = fmt.Fprintln(out, "Its agent: "+describeAgent(*agent))
		}

		if outcome == apiwire.AgentStartStarted {
			_, _ = fmt.Fprintln(out, "If its agent crashes while on the task, it comes back on its conversation "+
				"and is not told to go on: give the task again, or tell it to go on.")
		}
	}

	switch outcome {
	case apiwire.AgentStartStarted:
		return nil
	case apiwire.AgentStartStarting:
		return fmt.Errorf("whether workspace %s's agent started on its task was not said in time; `billet ws show "+
			"%s` says what becomes of it", id, id)
	case apiwire.AgentStartUnknown:
		return fmt.Errorf("whether workspace %s's agent started on its task could not be told", id)
	default:
		return fmt.Errorf("workspace %s's agent was not started on its task: %s", id, startWords(outcome))
	}
}
