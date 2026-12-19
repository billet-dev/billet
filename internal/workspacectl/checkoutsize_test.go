package workspacectl

import (
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// A CHECKOUT'S SIZE IS BELIEVED ONLY FROM A LAUNCH OR A FORK, AT THE WIRE THAT SAYS IT (#516): a
// resume claims the checkout that exists and reads nothing, a process below the wire never read
// it whatever its answer carries, and a size that is no size is none.
func TestACheckoutsSizeIsBelievedOnlyWhereAStartReadIt(t *testing.T) {
	t.Parallel()

	const size = int64(1) << 35

	read := &nodeapi.WorkspaceResult{CheckoutBytes: size}
	at := nodeapi.VersionWorkspaceVolumeBytes

	for _, tc := range []struct {
		name string
		kind nodeapi.CommandKind
		wire int
		res  *nodeapi.WorkspaceResult
		want int64
	}{
		{"a launch at the wire", nodeapi.CommandWorkspaceLaunch, at, read, size},
		{"a fork at the wire", nodeapi.CommandWorkspaceFork, at, read, size},
		{"a resume at the wire", nodeapi.CommandWorkspaceResume, at, read, 0},
		{"a golden build at the wire", nodeapi.CommandGoldenBuild, at, read, 0},
		{"a launch below the wire", nodeapi.CommandWorkspaceLaunch, at - 1, read, 0},
		{"a launch that read none", nodeapi.CommandWorkspaceLaunch, at, &nodeapi.WorkspaceResult{}, 0},
		{"a negative read", nodeapi.CommandWorkspaceLaunch, at, &nodeapi.WorkspaceResult{CheckoutBytes: -1}, 0},
		{"a read of no whole sectors", nodeapi.CommandWorkspaceLaunch, at,
			&nodeapi.WorkspaceResult{CheckoutBytes: size + 1}, 0},
		{"a read past the largest checkout", nodeapi.CommandWorkspaceLaunch, at,
			&nodeapi.WorkspaceResult{CheckoutBytes: maxCheckoutBytes + 512}, 0},
		{"a read of the largest checkout", nodeapi.CommandWorkspaceLaunch, at,
			&nodeapi.WorkspaceResult{CheckoutBytes: maxCheckoutBytes}, maxCheckoutBytes},
		{"no answer", nodeapi.CommandWorkspaceLaunch, at, nil, 0},
	} {
		if got := provedCheckoutBytes(tc.kind, tc.wire, tc.res); got != tc.want {
			t.Errorf("%s: believed %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A FIND'S SIZE IS BELIEVED ONLY OF A VMM IT FOUND RUNNING, AT THE WIRE THAT SAYS IT (#516), and only
// as a size a device can have.
func TestAFindsCheckoutSizeIsBelievedOnlyOfAVMMItFoundRunning(t *testing.T) {
	t.Parallel()

	const size = int64(1) << 35

	at := nodeapi.VersionWorkspaceVolumeBytes

	for _, tc := range []struct {
		name string
		wire int
		res  *nodeapi.WorkspaceResult
		want int64
	}{
		{"found running at the wire", at, &nodeapi.WorkspaceResult{Found: true, Running: true, CheckoutBytes: size}, size},
		{"found running below the wire", at - 1, &nodeapi.WorkspaceResult{Found: true, Running: true,
			CheckoutBytes: size}, 0},
		{"found not running", at, &nodeapi.WorkspaceResult{Found: true, CheckoutBytes: size}, 0},
		{"not found", at, &nodeapi.WorkspaceResult{Running: true, CheckoutBytes: size}, 0},
		{"no whole sectors", at, &nodeapi.WorkspaceResult{Found: true, Running: true, CheckoutBytes: size + 1}, 0},
		{"past the largest checkout", at, &nodeapi.WorkspaceResult{Found: true, Running: true,
			CheckoutBytes: maxCheckoutBytes + 512}, 0},
		{"no answer", at, nil, 0},
	} {
		if got := foundCheckoutBytes(tc.wire, tc.res); got != tc.want {
			t.Errorf("%s: believed %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A FIND'S ROOT SIZE IS BELIEVED ONLY OF A VMM IT FOUND RUNNING, AT THE WIRE THAT SAYS IT (#516), and
// only as a size a device can have.
func TestAFindsRootSizeIsBelievedOnlyOfAVMMItFoundRunning(t *testing.T) {
	t.Parallel()

	const size = int64(1) << 33

	at := nodeapi.VersionRootBytes

	for _, tc := range []struct {
		name string
		wire int
		res  *nodeapi.WorkspaceResult
		want int64
	}{
		{"found running at the wire", at, &nodeapi.WorkspaceResult{Found: true, Running: true, RootBytes: size}, size},
		{"found running below the wire", at - 1, &nodeapi.WorkspaceResult{Found: true, Running: true,
			RootBytes: size}, 0},
		{"found not running", at, &nodeapi.WorkspaceResult{Found: true, RootBytes: size}, 0},
		{"not found", at, &nodeapi.WorkspaceResult{Running: true, RootBytes: size}, 0},
		{"no whole sectors", at, &nodeapi.WorkspaceResult{Found: true, Running: true, RootBytes: size + 1}, 0},
		{"no answer", at, nil, 0},
	} {
		if got := foundRootBytes(tc.wire, tc.res); got != tc.want {
			t.Errorf("%s: believed %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A CAPTURE'S ROOT SIZE IS BELIEVED ONLY FROM A PROCESS AT THE WIRE THAT SAYS IT, AS A DEVICE CAN HAVE IT
// (#516): the golden's disk, recorded before its evidence.
func TestACapturesRootSizeIsBelievedOnlyAtItsWire(t *testing.T) {
	t.Parallel()

	const size = int64(1) << 33

	at := nodeapi.VersionRootBytes

	for _, tc := range []struct {
		name string
		wire int
		res  *nodeapi.WorkspaceResult
		want int64
	}{
		{"at the wire", at, &nodeapi.WorkspaceResult{RootBytes: size}, size},
		{"below the wire", at - 1, &nodeapi.WorkspaceResult{RootBytes: size}, 0},
		{"no whole sectors", at, &nodeapi.WorkspaceResult{RootBytes: size + 1}, 0},
		{"none read", at, &nodeapi.WorkspaceResult{}, 0},
		{"no answer", at, nil, 0},
	} {
		if got := capturedRootBytes(tc.wire, tc.res); got != tc.want {
			t.Errorf("%s: believed %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A HELD SUSPENSION IS SAID ONLY OF A WORKSPACE'S VMM FOUND RUNNING, AT THE WIRE THAT SAYS IT (#516); a
// find of one found running there that says none lets go of it.
func TestAFindsHeldSuspensionIsBelievedOnlyOfAWorkspacesVMMFoundRunning(t *testing.T) {
	t.Parallel()

	at := nodeapi.VersionRootBytes
	vmm := workspace.Compute{ID: "c", Kind: workspace.KindWorkspace, WorkspaceID: "w"}
	running := func(held bool) *nodeapi.WorkspaceResult {
		return &nodeapi.WorkspaceResult{Found: true, Running: true, SuspensionHeld: held}
	}

	for _, tc := range []struct {
		name             string
		cmp              workspace.Compute
		wire             int
		res              *nodeapi.WorkspaceResult
		wantHeld, wantOK bool
	}{
		{"held at the wire", vmm, at, running(true), true, true},
		{"none held at the wire", vmm, at, running(false), false, true},
		{"below the wire", vmm, at - 1, running(true), false, false},
		{"found not running", vmm, at, &nodeapi.WorkspaceResult{Found: true, SuspensionHeld: true}, false, false},
		{"a golden build", workspace.Compute{ID: "c", Kind: workspace.KindGoldenBuild, WorkspaceID: "w"}, at,
			running(true), false, false},
		{"no answer", vmm, at, nil, false, false},
	} {
		if held, ok := foundHeld(tc.cmp, tc.wire, tc.res); held != tc.wantHeld || ok != tc.wantOK {
			t.Errorf("%s: said %t (%t), want %t (%t)", tc.name, held, ok, tc.wantHeld, tc.wantOK)
		}
	}
}
