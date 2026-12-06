package node

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// agentTaskProvider is a backend that gives a workspace's guest its owner's task: OpenAgentTask
// records what it was asked and hands back one end of a pipe.
type agentTaskProvider struct {
	*agentStartProvider

	tasks []nodeapi.AgentTask
}

func (p *agentTaskProvider) OpenAgentTask(_ context.Context, instance, prompt, mode string, interrupt bool) (
	io.ReadWriteCloser, error,
) {
	p.opened = append(p.opened, instance)
	p.tasks = append(p.tasks, nodeapi.AgentTask{Prompt: prompt, Mode: mode, Interrupt: interrupt})

	near, far := net.Pipe()
	_ = far.Close()

	return near, nil
}

// AN OWNER'S TASK REACHES A WORKSPACE THIS NODE RUNS WHOLE, ASKED ONCE (#1623), through its
// backend's task, never its start; an open that carries no task, and a backend that gives none,
// are refused in billet's words, the backend never asked.
func TestAnAgentTaskStreamCarriesItsTaskWhole(t *testing.T) {
	t.Parallel()

	compute := aWorkspaceCompute()
	task := &nodeapi.AgentTask{Prompt: "Fix the flaky test.\nThen say why.", Mode: "auto", Interrupt: true}

	for name, tc := range map[string]struct {
		task     *nodeapi.AgentTask
		noTasker bool
		want     string
	}{
		"a task":             {task: task},
		"no task":            {want: nodeapi.StreamNotPermitted},
		"no backend asks it": {task: task, noTasker: true, want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeProvider{kind: config.ProviderFirecracker}
			starter := &agentStartProvider{fakeProvider: fake}
			tp := &agentTaskProvider{agentStartProvider: starter}

			var p provider.Provider = tp
			if tc.noTasker {
				p = starter
			}

			a, host := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}},
				host, &fakeJIT{setID: 7}, p, nil)

			stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceAgentTask,
				Compute: compute, Task: tc.task})

			if tc.want != "" {
				if got := refusalCode(t, err); got != tc.want {
					t.Fatalf("refused %s, want %s", got, tc.want)
				}

				if len(starter.opened) != 0 || len(starter.restarts) != 0 {
					t.Fatalf("a task refused here asked the backend %v", starter.opened)
				}

				return
			}

			if err != nil {
				t.Fatalf("a workspace's agent's task was refused: %v", err)
			}

			defer stream.Close()

			if len(tp.tasks) != 1 || tp.tasks[0] != *task || len(starter.restarts) != 0 ||
				starter.opened[0] != provider.InstanceName(compute) {
				t.Fatalf("the backend was given %v (starts %v), want the task whole, once", tp.tasks, starter.restarts)
			}

			// THE PLANE ONLY READS.
			if _, err := stream.Write([]byte("task auto start 1\nx")); !errors.Is(err, errReadOnly) {
				t.Fatalf("the plane could write to the guest: %v", err)
			}
		})
	}
}

// A TASK'S PROMPT IS RENDERED NOWHERE: its String names its size, never its words.
func TestAnAgentTaskNeverRendersItsPrompt(t *testing.T) {
	t.Parallel()

	task := nodeapi.AgentTask{Prompt: "the owner's secret plan", Mode: "auto"}
	if got := task.String(); got == "" || strings.Contains(got, "secret") {
		t.Errorf("a task renders as %q", got)
	}
}
