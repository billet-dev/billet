package ws

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/workspace"
)

// `billet ws agent task confirm|discard <workspace> <task>` (#1623): a workspace's owner confirms,
// or discards, the task an MCP client asked for its agent, named by its id as `billet ws show` prints
// it, so what is confirmed is the task read and no other. A confirm on a starting workspace rides its
// first launch; one on a running workspace is its agent's next turn, followed as `billet ws agent
// task` follows one.

const decideUsage = "billet ws agent task confirm|discard <workspace> <task>"

// decideTask is `billet ws agent task confirm` and `discard`, each its own flag set, since
// only a confirm asks the agent anything.
func decideTask(ctx context.Context, env cli.Env, verb string, args []string) error {
	var (
		fs        *flag.FlagSet
		interrupt = new(bool)
		timeout   = new(time.Duration)
	)

	if verb == "confirm" {
		fs = cli.NewFlagSet("billet ws agent task confirm", env.Stdout)
		interrupt = fs.Bool("interrupt", false, "end what the agent is working on to give it the task")
		timeout = fs.Duration("timeout", agentFollowFor, "how long to follow the task's start")
	} else {
		fs = cli.NewFlagSet("billet ws agent task discard", env.Stdout)
	}

	c := addCommon(fs)

	// TWO NAMES, FLAGS BEFORE, BETWEEN OR AFTER THEM: each name taken in turn and the flags after it
	// parsed again, as ParseWithName does for one.
	if err := fs.Parse(args); err != nil {
		return err
	}

	var names []string

	for fs.NArg() > 0 && len(names) < 2 {
		names = append(names, fs.Arg(0))

		if err := fs.Parse(fs.Args()[1:]); err != nil {
			return err
		}
	}

	if fs.NArg() != 0 || len(names) != 2 || workspace.CheckID(names[0]) != nil || workspace.CheckID(names[1]) != nil {
		return errors.New("usage: " + decideUsage + ": the workspace and the task are each named by its id, 32 " +
			"lowercase hexadecimal digits (`billet ws show` prints both)")
	}

	id, taskID := names[0], names[1]

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	path := "/api/v1/workspaces/" + id + "/tasks/" + taskID + "/" + verb

	if verb == "discard" {
		var discarded apiwire.WaitingTask
		if err := cl.do(ctx, http.MethodPost, path, nil, &discarded); err != nil {
			return err
		}

		if discarded.ID != taskID || discarded.State != string(workspace.TaskDiscarded) {
			return fmt.Errorf("the control plane's answer names task %q, %s, not this discard; whether it was "+
				"discarded is not known", discarded.ID, discarded.State)
		}

		if *c.asJSON {
			return printJSON(env.Stdout, discarded)
		}

		_, _ = fmt.Fprintf(env.Stdout, "Discarded task %s of %s; its agent was asked nothing.\n", taskID, id)

		return nil
	}

	var confirmed apiwire.ConfirmTaskResponse

	if err := cl.do(ctx, http.MethodPost, path, apiwire.ConfirmTaskRequest{Interrupt: *interrupt},
		&confirmed); err != nil {
		return err
	}

	if confirmed.Workspace != id || confirmed.Task != taskID ||
		(!confirmed.Rode && !startRequestRe.MatchString(confirmed.Request)) {
		return fmt.Errorf("the control plane's answer (workspace %q, task %q) is not this confirm; whether it was "+
			"confirmed is not known", confirmed.Workspace, confirmed.Task)
	}

	if confirmed.Rode {
		if *c.asJSON {
			return printJSON(env.Stdout, confirmed)
		}

		_, _ = fmt.Fprintf(env.Stdout, "Confirmed: %s's first launch asks its agent the task, in %s; it is continued "+
			"after a crash. `billet ws show %s` says when it runs.\n", id, confirmed.PermissionMode, id)

		return nil
	}

	if !*c.asJSON {
		_, _ = fmt.Fprintf(env.Stdout, "Confirmed: %s's guest accepted the task, in %s; following it.\n", id,
			confirmed.PermissionMode)
	}

	outcome, agent, err := followAgent(ctx, cl, id, confirmed.Request, *timeout, "task")
	if err != nil {
		return err
	}

	return taskEnded(env.Stdout, id, apiwire.GiveTaskResponse{Workspace: id, Request: confirmed.Request,
		PermissionMode: confirmed.PermissionMode, Interrupt: *interrupt}, outcome, agent, *c.asJSON)
}
