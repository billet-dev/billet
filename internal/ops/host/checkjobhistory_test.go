package host

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/state"
)

// BILLET CHECK SAYS HOW LONG JOBS ARE KEPT, AND WHEN NONE IS DELETED FOR WANT OF A
// CONFIRMED EXPORT (#2519), which nothing else would say of a ledger that only grows.
func TestCheckSaysWhenNoJobIsDeleted(t *testing.T) {
	t.Parallel()

	confirmed := state.UsageConfirmed{Sequence: 9, ConfirmedAt: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)}
	for name, tc := range map[string]struct {
		limits alloc.JobHistoryLimits
		want   []string
		warns  bool
	}{
		"nothing holds": {limits: alloc.JobHistoryLimits{Confirmed: confirmed}, want: []string{"kept for 90 days"}},
		"never confirmed": {limits: alloc.JobHistoryLimits{Hold: alloc.HoldUsageUnconfirmed}, warns: true,
			want: []string{"kept for 90 days", "ever confirmed", "none is deleted", "billet usage confirm"}},
		"confirmed too long ago": {limits: alloc.JobHistoryLimits{Hold: alloc.HoldUsageStale, Confirmed: confirmed},
			warns: true, want: []string{"2026-10-02", "35 days ago", "none is deleted", "billet usage confirm"}},
	} {
		var out bytes.Buffer
		writeJobHistory(&out, 90*24*time.Hour, tc.limits)
		for _, want := range tc.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: the check does not say %q:\n%s", name, want, out.String())
			}
		}
		if warns := strings.Contains(out.String(), "WARN"); warns != tc.warns {
			t.Errorf("%s: warns %v, want %v:\n%s", name, warns, tc.warns, out.String())
		}
	}
}
