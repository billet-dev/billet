package host

import (
	"bytes"
	"os"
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
		"a path unswept": {limits: alloc.JobHistoryLimits{CodeBuildHeld: "/a in r was never swept"}, warns: true,
			want: []string{"kept for 90 days", "CodeBuild jobs may be kept longer", "/a in r was never swept"}},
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

// THE CHECK ASKS ITS LEDGER, where a retention is set, and says nothing where none is.
func TestBilletCheckReportsTheJobHistorysRetention(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "")
	stubGitHubUnverifiable(t)
	cfgPath := writeCheckConfig(t)
	check := func() string {
		var err error
		out := capture(t, func() { err = Check(t.Context(), processEnv(), []string{"--config", cfgPath}) })
		if err != nil {
			t.Fatalf("billet check: %v\n%s", err, out)
		}

		return out
	}
	if out := check(); strings.Contains(out, "\nhistory  ") {
		t.Errorf("with no retention set, the check reports one:\n%s", out)
	}
	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read the config: %v", err)
	}
	set := strings.Replace(string(body), "server:\n",
		"server:\n  job_history_retention: 2160h\n  job_history_exported: true\n", 1)
	if err := os.WriteFile(cfgPath, []byte(set), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}
	if out := check(); !strings.Contains(out, "history  WARN jobs are kept for 90 days, but no usage export was ever") {
		t.Errorf("the check does not say why nothing is deleted:\n%s", out)
	}
}
