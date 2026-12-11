package nodeclient

import (
	"context"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// usageCompute answers a usage read as it is told to, and records the lease asked.
type usageCompute struct {
	Compute

	res   nodeapi.UsageReadResult
	err   error
	asked []string
}

func (u *usageCompute) ReadJobUsage(_ context.Context, spec nodeapi.UsageReadSpec) (nodeapi.UsageReadResult, error) {
	u.asked = append(u.asked, spec.Lease)

	return u.res, u.err
}

// A USAGE READ IS ANSWERED WITH WHAT THE RUNTIME SAID (#1765), a failure as a failure, and a
// node whose runtime cannot say as one not measuring the job, never as a failure to ask again.
func TestAUsageReadIsAnsweredWithWhatTheRuntimeSaid(t *testing.T) {
	cmd := nodeapi.Command{ID: "c1", Kind: nodeapi.CommandReadUsage, UsageRead: &nodeapi.UsageReadSpec{Lease: "l1"}}

	measuring := &usageCompute{res: nodeapi.UsageReadResult{Measuring: true, Samples: 4, Series: []byte{9}}}
	res := execute(t.Context(), measuring, cmd, false, nodeapi.VersionLiveUsage)
	if !res.OK || res.Usage == nil || !res.Usage.Measuring || res.Usage.Samples != 4 {
		t.Errorf("a measuring node answered %+v, want its runtime's answer", res)
	}
	if len(measuring.asked) != 1 || measuring.asked[0] != "l1" {
		t.Errorf("the runtime was asked %v, want l1", measuring.asked)
	}

	failing := &usageCompute{err: errors.New("no such thing")}
	if res := execute(t.Context(), failing, cmd, false, nodeapi.VersionLiveUsage); res.OK || res.Usage != nil ||
		res.Error != "no such thing" {
		t.Errorf("a failed read answered %+v, want the failure", res)
	}

	var none struct{ Compute }
	if res := execute(t.Context(), &none, cmd, false, nodeapi.VersionLiveUsage); !res.OK || res.Usage == nil ||
		res.Usage.Measuring {
		t.Errorf("a runtime that cannot say answered %+v, want not measuring", res)
	}
}
