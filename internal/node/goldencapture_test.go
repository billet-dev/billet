package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// capturingHost is a launching host whose captures answer components.
type capturingHost struct {
	*launchingHost

	components *[]string
	revision   int
	err        error
}

func (h *capturingHost) Capture(_ context.Context, _, _, scope string) (provider.SnapshotEvidence, error) {
	return provider.SnapshotEvidence{Deployment: "dep", Builder: "b", Scope: scope, Disk: "golden@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		Components: h.components, BarrierRevision: h.revision}, h.err
}

// A CAPTURE'S ANSWER NAMES WHAT ITS GENERATION CARRIES (#1230), as its backend read it, beside
// its evidence; one whose backend could not tell names nothing.
func TestACapturesAnswerNamesWhatItsGenerationCarries(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Snapshot: "gold-1", Scope: "acme/web"}

	for name, components := range map[string]*[]string{
		"carried": {"claude-code", "codex"},
		"unknown": nil,
	} {
		host := &capturingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}, components: components}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, cmd, false)
		if !res.OK || res.Workspace == nil || res.Workspace.Evidence == nil {
			t.Fatalf("%s: a capture answered %+v (%s)", name, res.Workspace, res.Error)
		}

		got := res.Workspace.GoldenComponents
		switch {
		case components == nil && got != nil:
			t.Errorf("%s: a capture whose backend could not tell named %v", name, *got)
		case components != nil && (got == nil || !slices.Equal(*got, *components)):
			t.Errorf("%s: a capture named %v, want %v", name, got, *components)
		}
	}
}

// A CAPTURE VISIBLE BUT NOT YET DURABLE NAMES WHAT ITS GENERATION CARRIES TOO (#1230): its
// evidence is recorded once, whatever the answer's OK says, so components left off it would
// leave its golden recording none for good.
func TestACaptureNotYetDurableNamesWhatItsGenerationCarries(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Snapshot: "gold-1", Scope: "acme/web"}
	carried := []string{"codex"}

	host := &capturingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
		kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}, components: &carried,
		err: provider.ErrGoldenNotDurable}
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, cmd, false)
	if res.Workspace == nil || res.Workspace.Evidence == nil {
		t.Fatalf("a capture visible but not durable answered %+v (%s), want its evidence", res.Workspace, res.Error)
	}

	if got := res.Workspace.GoldenComponents; got == nil || !slices.Equal(*got, carried) {
		t.Errorf("a capture visible but not durable named %v, want %v", got, carried)
	}
}

// A CAPTURE'S ANSWER SAYS THE REVISION ITS GOLDEN'S FORKS PROVE (#1321), as its backend read it
// from the builder's guest; one whose backend could not tell says none.
func TestACapturesAnswerSaysItsGoldensRevision(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Snapshot: "gold-1", Scope: "acme/web"}

	for name, revision := range map[string]int{"said": 13, "could not tell": 0} {
		host := &capturingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}, revision: revision}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, cmd, false)
		if !res.OK || res.Workspace == nil || res.Workspace.GoldenRevision != revision {
			t.Errorf("%s: a capture answered %+v (%s), want revision %d", name, res.Workspace, res.Error, revision)
		}
	}
}

// A CAPTURE THAT CAN NEVER BE MADE IS SAID SO (#1434): a backend answering that an earlier
// capture paused its guest and published nothing sets CaptureUnwound beside the refusal, and
// carries no evidence; any other failure, and a capture that published, never says it.
func TestACaptureThatCanNeverBeMadeIsSaidSo(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Snapshot: "gold-1", Scope: "acme/web"}

	for name, c := range map[string]struct {
		err     error
		unwound bool
	}{
		"unwound":   {err: fmt.Errorf("firecracker: %w: b", provider.ErrCaptureUnwound), unwound: true},
		"another":   {err: errors.New("firecracker: the hold did not answer")},
		"published": {},
	} {
		host := &capturingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}, err: c.err}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenCapture, cmd, false)
		if res.Workspace == nil || res.Workspace.CaptureUnwound != c.unwound || res.OK != (c.err == nil) ||
			(c.err != nil && res.Workspace.Evidence != nil) {
			t.Errorf("%s: a capture answered %+v (%s), want unwound %v", name, res.Workspace, res.Error, c.unwound)
		}
	}
}
