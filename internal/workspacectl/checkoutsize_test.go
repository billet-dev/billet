package workspacectl

import (
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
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
