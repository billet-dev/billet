package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// agentStartProvider is a backend that asks a workspace's guest its owner's start of its agent:
// OpenAgentStart records what it was asked and hands back one end of a pipe.
type agentStartProvider struct {
	*fakeProvider

	openErr       error
	opened        []string
	restarts      []bool
	conversations []string
}

func (p *agentStartProvider) OpenAgentStart(_ context.Context, instance string, restart bool, conversation string) (
	io.ReadWriteCloser, error,
) {
	p.opened = append(p.opened, instance)
	p.restarts = append(p.restarts, restart)
	p.conversations = append(p.conversations, conversation)

	if p.openErr != nil {
		return nil, p.openErr
	}

	near, far := net.Pipe()
	_ = far.Close()

	return near, nil
}

// AN OWNER'S START OF AN AGENT REACHES ONLY A WORKSPACE THIS NODE RUNS (#1462), through its
// backend, asked once, as a restart only for the restart's kind; the plane only reads what comes
// back; and a refusal is billet's words, never the backend's.
func TestAnAgentStartStreamReachesOnlyAWorkspaceHere(t *testing.T) {
	t.Parallel()

	compute := aWorkspaceCompute()
	golden := aJobLease

	const id = "0c9e6a52-4b1f-4e8d-9a3c-7f2d1e5b8a60"

	for name, tc := range map[string]struct {
		kind         nodeapi.StreamKind
		compute      string
		conversation string
		noStarter    bool
		openErr      error
		ledgerErr    error
		want         string
	}{
		"a ledger that cannot say": {kind: nodeapi.StreamWorkspaceAgentStart, compute: compute,
			ledgerErr: errors.New("the ledger did not answer"), want: nodeapi.StreamUnavailable},
		"a start":   {kind: nodeapi.StreamWorkspaceAgentStart, compute: compute},
		"a restart": {kind: nodeapi.StreamWorkspaceAgentRestart, compute: compute},
		// A NEW CONVERSATION (#1526), handed to the backend as the open names it.
		"a new conversation": {kind: nodeapi.StreamWorkspaceAgentRestart, compute: compute, conversation: id},
		"a golden that cannot begin one": {kind: nodeapi.StreamWorkspaceAgentStart, compute: compute, conversation: id,
			openErr: fmt.Errorf("x: %w", provider.ErrGuestCannotBeginConversation), want: nodeapi.StreamGoldenTooOld},
		"a golden build":     {kind: nodeapi.StreamWorkspaceAgentStart, compute: golden, want: nodeapi.StreamNotFound},
		"no compute":         {kind: nodeapi.StreamWorkspaceAgentStart, compute: "../x", want: nodeapi.StreamNotFound},
		"no backend asks it": {kind: nodeapi.StreamWorkspaceAgentRestart, compute: compute, noStarter: true, want: nodeapi.StreamUnavailable},
		"nothing listening": {kind: nodeapi.StreamWorkspaceAgentStart, compute: compute,
			openErr: fmt.Errorf("x: %w", provider.ErrNoGuestListener), want: nodeapi.StreamNoListener},
		"not running yet": {kind: nodeapi.StreamWorkspaceAgentStart, compute: compute,
			openErr: fmt.Errorf("x: %w", provider.ErrWorkspaceNotRunning), want: nodeapi.StreamNotRunning},
		"not a workspace": {kind: nodeapi.StreamWorkspaceAgentStart, compute: compute,
			openErr: fmt.Errorf("x: %w", provider.ErrNotWorkspace), want: nodeapi.StreamNotFound},
		"anything else": {kind: nodeapi.StreamWorkspaceAgentRestart, compute: compute,
			openErr: errors.New("/srv/jail/secret path"), want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeProvider{kind: config.ProviderFirecracker}
			sp := &agentStartProvider{fakeProvider: fake, openErr: tc.openErr}

			var p provider.Provider = sp
			if tc.noStarter {
				p = fake
			}

			a, host := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{
				compute: workspace.KindWorkspace, golden: workspace.KindGoldenBuild,
			}, err: tc.ledgerErr}, host, &fakeJIT{setID: 7}, p, nil)

			stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: tc.kind, Compute: tc.compute,
				Conversation: tc.conversation})

			if tc.want == "" {
				if err != nil {
					t.Fatalf("a workspace's agent's start was refused: %v", err)
				}

				defer stream.Close()

				restart := tc.kind == nodeapi.StreamWorkspaceAgentRestart
				if len(sp.opened) != 1 || sp.opened[0] != provider.InstanceName(compute) || sp.restarts[0] != restart ||
					sp.conversations[0] != tc.conversation {
					t.Fatalf("the backend was asked %v as restarts %v on %q, want %s once as %t on %q", sp.opened,
						sp.restarts, sp.conversations, provider.InstanceName(compute), restart, tc.conversation)
				}

				// THE PLANE ONLY READS.
				if _, err := stream.Write([]byte("restart-agent\n")); !errors.Is(err, errReadOnly) {
					t.Fatalf("the plane could write to the guest: %v", err)
				}

				return
			}

			if got := refusalCode(t, err); got != tc.want {
				t.Fatalf("refused %s, want %s", got, tc.want)
			}

			if strings.Contains(err.Error(), "/srv/jail") {
				t.Fatalf("the refusal quotes the backend: %v", err)
			}

			if (tc.compute == golden || tc.compute == "../x" || tc.ledgerErr != nil) && len(sp.opened) != 0 {
				t.Fatalf("a compute that is no workspace here was asked: %v", sp.opened)
			}
		})
	}
}
