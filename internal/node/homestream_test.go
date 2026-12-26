package node

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestagentstate"
	"github.com/billet-dev/billet/internal/guesthome"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A HOME'S STREAM ASKS A WORKSPACE HERE THE HOME'S ONE REQUEST (#1158), on the agent's state port
// as a setup's does, and the plane reads the guest's answer alone.
func TestAHomeStreamAsksAWorkspaceHereItsOneRequest(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", workspace.IDLength)
	line := `{"state":"reconnected","at":"2026-12-23T15:02:54Z"}` + "\n"

	a, host := newAllocatorWithHost(t)
	p := &agentGuestProvider{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker}, line: line,
		request: guestagentstate.RequestHome, asked: make(chan string, 1)}
	r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{compute: workspace.KindWorkspace}}, host,
		&fakeJIT{setID: 7}, p, nil)

	stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceHome, Compute: compute})
	if err != nil {
		t.Fatalf("OpenStream = %v", err)
	}
	defer stream.Close()

	select {
	case req := <-p.asked:
		if req != "home\n" {
			t.Errorf("the guest was asked %q, want the home's request", req)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the node never asked the guest")
	}

	got, err := guesthome.ReadAnswer(stream)
	if err != nil || got.State != guesthome.StateReconnected {
		t.Errorf("the plane read %+v, %v", got, err)
	}
}
