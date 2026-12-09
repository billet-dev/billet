package node

import (
	"context"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// fingerprintingHost answers a fingerprint for an image, and one for a golden, saying what it was
// asked.
type fingerprintingHost struct {
	*launchingHost

	images  []string
	goldens []string
	wants   []provider.SnapshotEvidence
}

func (h *fingerprintingHost) Fingerprint(_ context.Context, image string) (string, error) {
	h.images = append(h.images, image)

	return "sha256:image", nil
}

func (h *fingerprintingHost) GoldenFingerprint(_ context.Context, snapshot string, want provider.SnapshotEvidence) (
	string, error,
) {
	h.goldens, h.wants = append(h.goldens, snapshot), append(h.wants, want)

	return "sha256:golden", nil
}

// A FINGERPRINT NAMING A GOLDEN IS THE GOLDEN'S (#1781): asked of the backend by the golden's
// snapshot and evidence, never by the image beside them, which for an alias names no generation;
// one naming no golden is the image's, as before.
func TestAFingerprintNamingAGoldenIsTheGoldens(t *testing.T) {
	t.Parallel()

	evidence := &nodeapi.SnapshotEvidence{Deployment: "dep", Builder: "b", Scope: "acme/web", Disk: "golden@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m"}

	host := &fingerprintingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
		kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}}
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandNodeFingerprint, nodeapi.WorkspaceCommand{
		Image: "ubuntu-2404-x64@verified", Snapshot: "gold-1", Golden: evidence,
	}, false)
	if !res.OK || res.Workspace == nil || res.Workspace.Fingerprint != "sha256:golden" {
		t.Fatalf("a golden's fingerprint answered %+v (%s)", res.Workspace, res.Error)
	}

	if len(host.images) != 0 || len(host.goldens) != 1 || host.goldens[0] != "gold-1" ||
		host.wants[0].Fingerprint != evidence.Fingerprint || host.wants[0].Builder != evidence.Builder {
		t.Errorf("the backend was asked images %v and goldens %v with %+v; want the golden alone, with its evidence",
			host.images, host.goldens, host.wants)
	}

	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandNodeFingerprint,
		nodeapi.WorkspaceCommand{Image: "ubuntu-2404-x64@g1"}, false)
	if !res.OK || res.Workspace == nil || res.Workspace.Fingerprint != "sha256:image" ||
		len(host.images) != 1 || host.images[0] != "ubuntu-2404-x64@g1" {
		t.Errorf("an image's fingerprint answered %+v (%s), asking %v", res.Workspace, res.Error, host.images)
	}

	// A GOLDEN NAMED WITHOUT ITS EVIDENCE is refused, never fingerprinted unheld.
	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandNodeFingerprint,
		nodeapi.WorkspaceCommand{Image: "ubuntu-2404-x64@verified", Snapshot: "gold-1"}, false)
	if res.OK || len(host.goldens) != 1 {
		t.Errorf("a golden named without evidence answered %+v and asked %v", res, host.goldens)
	}
}
