package workspacectl

import (
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspace"
)

// microVMBuild is a browser golden whose builder runs on a lambda-microvm node, as its host said.
func microVMBuild(t *testing.T) (*alloc.Allocator, workspace.Golden, workspace.Compute, int64) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
	if err != nil {
		t.Fatal(err)
	}

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: netHost, Provider: config.ProviderLambdaMicroVM, VCPU: 8, Memory: 16 * config.GiB,
		BuildsGoldens: true, RunsBrowsers: true, GoldenStore: netStore, Incarnation: "one",
		WireMin: 12, WireMax: nodeapi.Version, WireVersion: nodeapi.Version,
	})
	if err != nil {
		t.Fatal(err)
	}

	g, b, err := a.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{Kind: workspace.GoldenBrowser,
		Image: netImage, VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}

	next, err := a.MarkComputeLaunching(t.Context(), b.ID, b.Epoch, "one")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.MarkComputeRunning(t.Context(), b.ID, next); err != nil {
		t.Fatal(err)
	}

	if b, err = a.WorkspaceCompute(t.Context(), b.ID); err != nil {
		t.Fatal(err)
	}

	return a, g, b, epoch
}

// A FAILED MICROVM IMAGE'S GOLDEN KEEPS WHAT ITS BUILD SAID (#2459), asked of its node before the
// builder is stopped: made text here whatever its node sent, withheld whole where it could carry a
// token, and never what the failure waits on: a node that cannot say fails the golden all the same.
func TestAFailedImagesGoldenKeepsWhatItsBuildSaid(t *testing.T) {
	t.Parallel()

	const said = "Dockerfile:3\nerror: failed to solve: exit code: 7\n"

	unfit := func(output string) nodeapi.CommandResult {
		return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{
			Hold: &nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: "build", Output: output}}}
	}

	for name, tc := range map[string]struct {
		held         nodeapi.CommandResult
		output, says string
	}{
		"said":             {unfit(said), said, "kept as its build output"},
		"raw":              {unfit("a\x1b[31mb"), "a\uFFFD[31mb", "kept as its build output"},
		"a token":          {unfit("ghp_" + strings.Repeat("A", 36)), "", "could not be read"},
		"nothing":          {unfit(""), "", "could not be read"},
		"could not answer": {nodeapi.CommandResult{Error: "no"}, "", "could not be read"},
		"another answer": {nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{
			Hold: &nodeapi.GoldenHold{State: nodeapi.HoldNotYet, Output: said}}}, "", "could not be read"},
	} {
		a, g, b, epoch := microVMBuild(t)
		w := &fingerprintWire{answer: func(kind nodeapi.CommandKind) (nodeapi.CommandResult, bool) {
			switch kind {
			case nodeapi.CommandWorkspaceFind:
				return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Found: true, Ended: true}}, true
			case nodeapi.CommandGoldenHeld:
				return tc.held, true
			default:
				return nodeapi.CommandResult{Error: "later"}, true
			}
		}}

		// THE STOP ITS HOST PUTS OFF is the next pass's, and the pass's only complaint.
		if err := holdController(t, a, epoch, nodeapi.Version, w).compute(t.Context(), b); err == nil ||
			!strings.Contains(err.Error(), "later") {
			t.Errorf("%s: the pass answered %v, want its host's refusal of the stop", name, err)
		}

		got, err := a.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatal(err)
		}

		output, _, err := a.GoldenBuildOutput(t.Context(), g.ID)
		if err != nil {
			t.Fatal(err)
		}

		if got.State != workspace.GoldenFailed || output != tc.output || !strings.Contains(got.Detail, tc.says) {
			t.Errorf("%s: the golden is %s, %q, its build saying %q; want failed, %q, saying %q", name, got.State,
				got.Detail, output, tc.says, tc.output)
		}

		var kinds []nodeapi.CommandKind

		for i := range w.asked {
			kinds = append(kinds, w.asked[i].kind)

			if w.asked[i].kind == nodeapi.CommandGoldenHeld && w.asked[i].fence.MinWire != nodeapi.VersionBuildOutput {
				t.Errorf("%s: the log was asked fenced to wire %d", name, w.asked[i].fence.MinWire)
			}
		}

		if len(kinds) != 3 || kinds[1] != nodeapi.CommandGoldenHeld || kinds[2] != nodeapi.CommandWorkspaceDestroy {
			t.Errorf("%s: its host was asked %v, want the find, the hold, then the stop", name, kinds)
		}
	}
}

// WHAT A BUILD SAID IS WITHHELD WHOLE FOR THE SHAPES BILLET KNOWS, and for nothing that only looks
// like one: a region's name, a public key, a certificate.
func TestAnOutputIsWithheldForTheShapesItKnows(t *testing.T) {
	t.Parallel()

	for text, withheld := range map[string]bool{
		"id AKIA" + strings.Repeat("A", 16):                true,
		"AWS_ACCESS_KEY_ID=ASIA" + strings.Repeat("7", 16): true,
		"-----BEGIN PRIVATE KEY-----\nMII":                 true,
		"-----BEGIN RSA PRIVATE KEY-----\nMII":             true,
		"-----BEGIN PGP PRIVATE KEY BLOCK-----":            true,
		"cut\n-----END OPENSSH PRIVATE KEY-----\n":         true,
		"github_pat_1":                       true,
		"pulled from asia-east1, ASIA-EAST1": false,
		"ASIA" + strings.Repeat("A", 15):     false,
		"-----BEGIN PUBLIC KEY-----":         false,
		"-----BEGIN CERTIFICATE-----":        false,
	} {
		want := text
		if withheld {
			want = ""
		}

		if got, said := keptOutput(text, nil, false); got != want || said != withheld {
			t.Errorf("%q is kept as %q, withheld %t; want withheld %t", text, got, said, withheld)
		}
	}
}

// ONLY A MICROVM IMAGE'S BUILD IS ASKED FOR A LOG, and one whose node is not reached says nothing.
func TestOnlyAMicroVMBuildIsAskedWhatItSaid(t *testing.T) {
	t.Parallel()

	a, _, b, epoch := microVMBuild(t)
	w := &fingerprintWire{lost: errors.New("gone")}
	c := holdController(t, a, epoch, nodeapi.Version, w)

	if got := c.endedOutput(t.Context(), b); got != "" || len(w.asked) != 1 {
		t.Errorf("a node not reached answered %q after %d asks", got, len(w.asked))
	}

	b.Provider = config.ProviderFirecracker
	if got := c.endedOutput(t.Context(), b); got != "" || len(w.asked) != 1 {
		t.Errorf("a Firecracker builder answered %q, its host asked %d times, want never asked", got, len(w.asked)-1)
	}
}
