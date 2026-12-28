package config

import (
	"strings"
	"testing"
	"time"
)

// A JOB'S DETAIL IS KEPT 72 HOURS UNLESS THE FILE SAYS OTHERWISE, the file may
// say anything from an hour up, and a value it cannot read or shorter than an
// hour is refused when the file is loaded, not when the retention first runs.
func TestJobDetailRetentionDefaultsAndIsCheckedOnLoad(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, err := cfg.Server.JobDetailRetentionDuration(); err != nil || got != 72*time.Hour {
		t.Errorf("absent, the retention is %s (%v), want 72h", got, err)
	}

	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"1h", time.Hour},
		{"168h", 168 * time.Hour},
	} {
		cfg, err := Load(writeConfig(t, withServerKey("job_detail_retention: "+tc.value)))
		if err != nil {
			t.Fatalf("Load with %s: %v", tc.value, err)
		}
		if got, err := cfg.Server.JobDetailRetentionDuration(); err != nil || got != tc.want {
			t.Errorf("%s reads as %s (%v), want %s", tc.value, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		value, says string
	}{
		{"59m", "shorter than an hour"},
		{"0s", "shorter than an hour"},
		{"3d", "not a duration"},
		{"-72h", "shorter than an hour"},
	} {
		_, err := Load(writeConfig(t, withServerKey("job_detail_retention: "+tc.value)))
		if err == nil || !strings.Contains(err.Error(), "server.job_detail_retention") ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s loaded with %v, want refused as %q", tc.value, err, tc.says)
		}
	}
}

// A JOB'S SERIES IS KEPT A FORTNIGHT UNLESS THE FILE SAYS OTHERWISE (#519), apart from its other detail,
// anything from an hour up, and a value it cannot read or shorter than an hour is refused on load.
func TestJobSeriesRetentionDefaultsAndIsCheckedOnLoad(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, err := cfg.Server.JobSeriesRetentionDuration(); err != nil || got != 336*time.Hour {
		t.Errorf("absent, the retention is %s (%v), want 336h", got, err)
	}

	cfg, err = Load(writeConfig(t, withServerKey("job_series_retention: 2h")))
	if err != nil {
		t.Fatalf("Load with 2h: %v", err)
	}
	if got, err := cfg.Server.JobSeriesRetentionDuration(); err != nil || got != 2*time.Hour {
		t.Errorf("2h reads as %s (%v)", got, err)
	}
	if got, err := cfg.Server.JobDetailRetentionDuration(); err != nil || got != 72*time.Hour {
		t.Errorf("the detail's retention beside it is %s (%v), want its own default", got, err)
	}

	for _, tc := range []struct {
		value, says string
	}{
		{"59m", "shorter than an hour"},
		{"14d", "not a duration"},
	} {
		_, err := Load(writeConfig(t, withServerKey("job_series_retention: "+tc.value)))
		if err == nil || !strings.Contains(err.Error(), "server.job_series_retention") ||
			!strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s loaded with %v, want refused as %q", tc.value, err, tc.says)
		}
	}
}

// A JOB'S TEST RESULTS HAVE THEIR OWN RETENTION AND A BOUND ON THEIR SIZE, each with a
// default and checked when the file is read, in both directions.
func TestTestResultsRetentionAndBoundAreCheckedOnLoad(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, err := cfg.Server.TestResultsRetentionDuration(); err != nil || got != 14*24*time.Hour {
		t.Errorf("absent, the retention is %s (%v), want 14 days", got, err)
	}
	if got, err := cfg.Server.TestResultsBound(); err != nil || got != 128*MiB {
		t.Errorf("absent, the bound is %s (%v), want 128MiB", got, err)
	}

	cfg, err = Load(writeConfig(t, withServerKey("test_results_retention: 1h")))
	if err != nil {
		t.Fatalf("Load with a retention of an hour: %v", err)
	}
	if got, err := cfg.Server.TestResultsRetentionDuration(); err != nil || got != time.Hour {
		t.Errorf("1h reads as %s (%v)", got, err)
	}
	cfg, err = Load(writeConfig(t, withServerKey("test_results_max_bytes: 1MiB")))
	if err != nil {
		t.Fatalf("Load with a bound of 1MiB: %v", err)
	}
	if got, err := cfg.Server.TestResultsBound(); err != nil || got != MiB {
		t.Errorf("1MiB reads as %s (%v)", got, err)
	}

	for _, tc := range []struct{ key, says string }{
		{"test_results_retention: 59m", "shorter than an hour"},
		{"test_results_retention: 14d", "not a duration"},
		{"test_results_max_bytes: 1KiB", "is under"},
	} {
		_, err := Load(writeConfig(t, withServerKey(tc.key)))
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want a refusal saying %q", tc.key, err, tc.says)
		}
	}
}

// A JOB'S WHOLE RECORD IS KEPT FOR EVER UNLESS THE FILE SAYS OTHERWISE (#2519). A
// retention is at least 60 days, comes with a word on whether usage is exported, and that
// word with no retention is refused rather than ignored.
func TestJobHistoryRetentionIsOffUnlessSetWhole(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		lines string
		want  JobHistoryPolicy
	}{
		{"", JobHistoryPolicy{}},
		{"job_history_retention: 1440h\n  job_history_exported: false", JobHistoryPolicy{Retention: 60 * 24 * time.Hour}},
		{"job_history_retention: 2160h\n  job_history_exported: true",
			JobHistoryPolicy{Retention: 90 * 24 * time.Hour, Exported: true}},
	} {
		cfg, err := Load(writeConfig(t, withServerKey(tc.lines)))
		if err != nil {
			t.Fatalf("Load with %q: %v", tc.lines, err)
		}
		if got, err := cfg.Server.JobHistory(); err != nil || got != tc.want {
			t.Errorf("%q reads as %+v (%v), want %+v", tc.lines, got, err, tc.want)
		}
	}

	for _, tc := range []struct{ lines, says string }{
		{"job_history_retention: 2160h", "server.job_history_exported"},
		{"job_history_exported: false", "server.job_history_retention"},
		{"job_history_retention: 1439h\n  job_history_exported: false", "60 days"},
		{"job_history_retention: 0s\n  job_history_exported: false", "60 days"},
		{"job_history_retention: 90d\n  job_history_exported: false", "not a duration"},
	} {
		if _, err := Load(writeConfig(t, withServerKey(tc.lines))); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%q loaded with %v, want refused naming %q", tc.lines, err, tc.says)
		}
	}
}
