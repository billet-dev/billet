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

// publishProvider is a backend that asks a workspace's guest to publish its branch:
// OpenPublish records what it was asked and hands back one end of a pipe.
type publishProvider struct {
	*fakeProvider

	openErr  error
	opened   []string
	branches []string
	pushes   []bool
}

func (p *publishProvider) OpenPublish(_ context.Context, instance, branch string, push bool) (io.ReadWriteCloser,
	error,
) {
	p.opened = append(p.opened, instance)
	p.branches = append(p.branches, branch)
	p.pushes = append(p.pushes, push)

	if p.openErr != nil {
		return nil, p.openErr
	}

	near, far := net.Pipe()
	_ = far.Close()

	return near, nil
}

// A RUN'S PUBLISH REACHES ONLY A WORKSPACE THIS NODE RUNS (#1321), through its backend, asked once
// with the open's branch and whether it is pushed and nothing of a repository; the plane only reads
// what comes back; a golden too old to publish is refused as such; and every other refusal is
// billet's words, never the backend's.
func TestAPublishStreamReachesOnlyAWorkspaceHere(t *testing.T) {
	t.Parallel()

	compute := aWorkspaceCompute()
	golden := aJobLease

	for name, tc := range map[string]struct {
		compute     string
		push        bool
		noPublisher bool
		openErr     error
		ledgerErr   error
		want        string
	}{
		"a ledger that cannot say": {compute: compute, ledgerErr: errors.New("the ledger did not answer"),
			want: nodeapi.StreamUnavailable},
		"a head read":          {compute: compute},
		"a push":               {compute: compute, push: true},
		"a golden build":       {compute: golden, want: nodeapi.StreamNotFound},
		"no compute":           {compute: "../x", want: nodeapi.StreamNotFound},
		"no backend publishes": {compute: compute, noPublisher: true, want: nodeapi.StreamUnavailable},
		"a golden too old to publish": {compute: compute, push: true,
			openErr: fmt.Errorf("x: %w", provider.ErrGuestCannotPublish), want: nodeapi.StreamGoldenTooOld},
		"nothing listening": {compute: compute, openErr: fmt.Errorf("x: %w", provider.ErrNoGuestListener),
			want: nodeapi.StreamNoListener},
		"not running yet": {compute: compute, openErr: fmt.Errorf("x: %w", provider.ErrWorkspaceNotRunning),
			want: nodeapi.StreamNotRunning},
		"not a workspace": {compute: compute, openErr: fmt.Errorf("x: %w", provider.ErrNotWorkspace),
			want: nodeapi.StreamNotFound},
		"anything else": {compute: compute, push: true, openErr: errors.New("/srv/jail/secret path"),
			want: nodeapi.StreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeProvider{kind: config.ProviderFirecracker}
			pp := &publishProvider{fakeProvider: fake, openErr: tc.openErr}

			var p provider.Provider = pp
			if tc.noPublisher {
				p = fake
			}

			a, host := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a, open: map[string]workspace.Kind{
				compute: workspace.KindWorkspace, golden: workspace.KindGoldenBuild,
			}, err: tc.ledgerErr}, host, &fakeJIT{setID: 7}, p, nil)

			stream, err := r.OpenStream(t.Context(), nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspacePublish,
				Compute: tc.compute, Branch: "billet/fix", Push: tc.push})

			if tc.want == "" {
				if err != nil {
					t.Fatalf("a workspace's publish was refused: %v", err)
				}

				defer stream.Close()

				if len(pp.opened) != 1 || pp.opened[0] != provider.InstanceName(compute) ||
					pp.branches[0] != "billet/fix" || pp.pushes[0] != tc.push {
					t.Fatalf("the backend was asked %v %v %v, want %s once for billet/fix, push %t", pp.opened,
						pp.branches, pp.pushes, provider.InstanceName(compute), tc.push)
				}

				// THE PLANE ONLY READS.
				if _, err := stream.Write([]byte("push main acme/other\n")); !errors.Is(err, errReadOnly) {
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

			if (tc.compute == golden || tc.compute == "../x" || tc.ledgerErr != nil) && len(pp.opened) != 0 {
				t.Fatalf("a compute that is no workspace here was asked: %v", pp.opened)
			}
		})
	}
}
