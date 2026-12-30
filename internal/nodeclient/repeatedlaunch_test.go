package nodeclient

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// repeatingCompute is a goldenCompute that knows whether a launch had begun, and what it answered.
type repeatingCompute struct {
	goldenCompute

	repeated bool
	err      error
	asked    []string
}

func (c *repeatingCompute) RefuseLaunch(_ context.Context, lease string) (*nodeapi.StartReport, bool, error) {
	c.asked = append(c.asked, lease)

	return &nodeapi.StartReport{Restored: true, Golden: "golden-1"}, c.repeated, c.err
}

// A DRAINING NODE ANSWERS A LAUNCH THAT HAD ALREADY BEGUN with what it did, for "nothing started" gives its room back
// while its job runs; it starts nothing for it, and refuses every other launch as before.
func TestADrainingNodeAnswersALaunchItHadBegun(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                  string
		repeated              bool
		err                   error
		ok, custody, draining bool
	}{
		{name: "never begun", draining: true},
		{name: "its machine runs", repeated: true, ok: true},
		{name: "it may have started", repeated: true, err: fmt.Errorf("%w: unknown", dispatch.ErrCustody), custody: true},
		{name: "it failed", repeated: true, err: errors.New("no such image")},
	} {
		for _, negotiated := range []int{nodeapi.VersionRunnerGolden, nodeapi.VersionRunnerGolden - 1} {
			t.Run(fmt.Sprintf("%s/wire %d", tc.name, negotiated), func(t *testing.T) {
				t.Parallel()

				c := &repeatingCompute{repeated: tc.repeated, err: tc.err}
				res := execute(t.Context(), c, goldenLaunch(), true, negotiated)

				if res.OK != tc.ok || res.Custody != tc.custody || res.Draining != tc.draining || res.ID != "c1" ||
					!res.OK && res.Error == "" {
					t.Errorf("answered %+v, want ok %v, custody %v, draining %v", res, tc.ok, tc.custody, tc.draining)
				}

				if said := res.Start != nil; said != (tc.repeated && negotiated >= nodeapi.VersionRunnerGolden) {
					t.Errorf("start said: %v (%+v)", said, res.Start)
				}

				if len(c.asked) != 1 || c.asked[0] != "lease-1" || len(c.named) != 0 || c.launched != 0 {
					t.Errorf("asked about %v, launched %d and restored %d, want one question and neither",
						c.asked, c.launched, len(c.named))
				}
			})
		}
	}
}
