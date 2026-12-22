package nodeplane

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A LOST ROOT'S DISCARD IS HANDED ONLY TO A PROCESS THAT KNOWS IT (#2336), though its caller named no wire.
func TestALostRootsDiscardIsHandedOnlyToAProcessAtItsWire(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		version int
		handed  bool
	}{{nodeapi.VersionLostRootDiscard - 1, false}, {nodeapi.VersionLostRootDiscard, true}} {
		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
			WithCommandTimeout(5*time.Second))
		p.SetPollWindowForTest(50 * time.Millisecond)

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = tc.version, nodeapi.MinVersion, "inc"
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatal(err)
		}

		answered := make(chan string, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandLostRootDiscard, nodeapi.WorkspaceCommand{
				Compute: strings.Repeat("b", 32), Store: "ceph:fsid/pool"}, WorkspaceDispatch{Provider: config.ProviderFirecracker})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res.Error
		}()

		waitForQueued(t, p, "n1")

		cmd, took, err := p.Poll(t.Context(), "n1", "inc")
		if err != nil || took != tc.handed {
			t.Fatalf("a process at wire %d was handed it: %t (%v), want %t", tc.version, took, err, tc.handed)
		}

		if tc.handed {
			if err := p.Result("n1", "inc", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
				t.Fatal(err)
			}
		}

		want := ""
		if !tc.handed {
			want = "this command needs " + strconv.Itoa(nodeapi.VersionLostRootDiscard)
		}

		if got := <-answered; (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("at wire %d its caller was told %q, want %q", tc.version, got, want)
		}
	}
}
