package node

import (
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// A START ITS PROVIDER REFUSED FOR A GOLDEN TOO OLD FOR ITS TASK SAYS SO (#1321), so the plane says
// to build the golden again. Its checkout is answered as one nothing started on only where it was
// fresh before this attempt and its instance is proved gone: the fork was refused while held,
// before its guest mounted it, but an earlier attempt of the same compute may have released a
// guest that wrote to it, which is kept as any failed start's is. A start refused for anything
// else says nothing of its golden.
func TestAStartRefusedForAGoldenTooOldSaysSo(t *testing.T) {
	t.Parallel()

	tooOld := provider.GoldenTooOld(12, fmt.Errorf("firecracker: billet-x: %w: build it again",
		provider.ErrGoldenTooOld))

	for name, c := range map[string]struct {
		err              error
		writtenBefore    bool
		instanceLeft     bool
		said             bool
		nothing, stopped bool
	}{
		"its golden too old, its checkout fresh":   {err: tooOld, said: true, nothing: true},
		"its golden too old, its checkout written": {err: tooOld, writtenBefore: true, said: true, stopped: true},
		"its golden too old, its instance left":    {err: tooOld, instanceLeft: true, said: true},
		"anything else, its checkout written": {err: errors.New("the restore was refused"), writtenBefore: true,
			stopped: true},
	} {
		cmd := aLaunch()
		cmd.Name, cmd.AgentConversation = "nightly-20261207-0900", taskConversation
		cmd.AgentPrompt, cmd.AgentPermissionMode = "Fix it.", nodeapi.AgentAuto

		var live map[string]*provider.Instance
		if c.instanceLeft {
			instance := provider.InstanceName(cmd.Compute)
			live = map[string]*provider.Instance{instance: {ID: instance, Name: instance}}
		}

		r, host := homesRunner(t, live, nil)
		host.launchErr, host.held = c.err, c.writtenBefore

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
		if res.OK || res.Workspace == nil || res.Workspace.GoldenTooOld != c.said ||
			res.Workspace.NothingStarted != c.nothing || res.Workspace.Stopped != c.stopped {
			t.Errorf("%s: a refused start answered %+v (%s), want golden too old %t, nothing started %t, stopped %t",
				name, res.Workspace, res.Error, c.said, c.nothing, c.stopped)
		}

		// AND THE REVISION ITS FORK PROVED, which the plane records on the golden (#1321).
		if want := map[bool]int{true: 12, false: 0}[c.said]; res.Workspace != nil && res.Workspace.GoldenRevision != want {
			t.Errorf("%s: the refused start says revision %d, want %d", name, res.Workspace.GoldenRevision, want)
		}
	}
}
