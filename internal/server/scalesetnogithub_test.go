package server

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// A CONTROL PLANE THAT SERVES NO GITHUB SAYS WHICH SCALE SETS IT STILL RECORDS (ADR-065): it can
// remove none, so each is reported with the way out, never skipped.
func TestAControlPlaneWithNoGitHubSaysWhichScaleSetsItStillRecords(t *testing.T) {
	db := openState(t)

	for _, rec := range []state.ScaleSetRecord{
		{Target: testOrg, RunnerGroup: "default", Label: "billet-4vcpu", ID: 40},
		{Target: "other-org", RunnerGroup: "builds", Label: "billet-8vcpu", ID: 41},
	} {
		if err := db.RecordScaleSet(t.Context(), rec); err != nil {
			t.Fatalf("RecordScaleSet(%s): %v", rec.Label, err)
		}
	}

	handler := newCapturingHandler()
	a := newAllocator(t, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, nil)

	s := New(a, nil, nil, "test-owner", slog.New(handler), WithCompletionLedger(db), WithoutJobs())

	if err := s.judgeUndeclaredScaleSets(t.Context(), nil); err != nil {
		t.Fatalf("judgeUndeclaredScaleSets: %v", err)
	}

	for _, rec := range []struct{ group, label string }{{"default", "billet-4vcpu"}, {"builds", "billet-8vcpu"}} {
		got := handler.warningsAbout(rec.group, rec.label)
		if len(got) == 0 || !strings.Contains(got[0].Message, "serves no GitHub") ||
			!strings.Contains(got[0].Message, "billet teardown") {
			t.Errorf("scale set %s in %s was not reported with the way out: %v", rec.label, rec.group, got)
		}
	}
}
