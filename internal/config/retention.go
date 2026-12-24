package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// DefaultJobDetailRetention is how long a job's destinations, egress report and
// guest report are kept when server.job_detail_retention is absent; its series
// has a retention of its own (DefaultJobSeriesRetention).
//
// DAYS, NOT WEEKS. The three grew the reference controller's ledger by over
// 100 MB a day from 2026-10-17 to 20, and the startup integrity scan reads the
// whole file cold after every host upgrade, measured at 55 s for 740 MB against
// its 80 s bound (#572). Three days keeps a few days of investigation and the
// ledger far inside that bound.
const DefaultJobDetailRetention = 72 * time.Hour

// DefaultJobSeriesRetention is how long a job's per-sample series is kept when
// server.job_series_retention is absent (#519): a fortnight, the window the jobs
// pages read, AT A FIFTH OF THE DENSITY a node samples, since the control plane
// thins each series to a point every five seconds (every ten past its first hour)
// as it records it. On the reference deployment three days of one-second series
// were about 15.5 MB; a fortnight thinned is about the same.
const DefaultJobSeriesRetention = 14 * 24 * time.Hour

// minJobDetailRetention is the shortest retention accepted: a job's detail is
// what an operator reads about a job that just ran.
const minJobDetailRetention = time.Hour

// JobDetailRetentionDuration parses server.job_detail_retention, reporting the
// default when unset.
func (s *ServerConfig) JobDetailRetentionDuration() (time.Duration, error) {
	if s == nil || strings.TrimSpace(s.JobDetailRetention) == "" {
		return DefaultJobDetailRetention, nil
	}
	raw := s.JobDetailRetention
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("server.job_detail_retention: %q is not a duration such as \"72h\" or \"168h\": %w",
			raw, err)
	}
	if d < minJobDetailRetention {
		return 0, fmt.Errorf("server.job_detail_retention: %s is shorter than an hour, which would delete a job's "+
			"series and guest report before anyone could read them; give at least \"1h\"", d)
	}

	return d, nil
}

// JobSeriesRetentionDuration parses server.job_series_retention, reporting the
// default when unset.
func (s *ServerConfig) JobSeriesRetentionDuration() (time.Duration, error) {
	if s == nil || strings.TrimSpace(s.JobSeriesRetention) == "" {
		return DefaultJobSeriesRetention, nil
	}
	raw := s.JobSeriesRetention
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("server.job_series_retention: %q is not a duration such as \"336h\": %w", raw, err)
	}
	if d < minJobDetailRetention {
		return 0, fmt.Errorf("server.job_series_retention: %s is shorter than an hour, which would delete a job's "+
			"series before anyone could read it; give at least \"1h\"", d)
	}

	return d, nil
}

// DefaultTestResultsRetention is how long a job's test suites and cases are kept
// when server.test_results_retention is absent: the two weeks `billet tests stats`
// reads by default, long past job detail because a flaky test shows itself over
// many runs.
const DefaultTestResultsRetention = 14 * 24 * time.Hour

// DefaultTestResultsMaxBytes is how much of them is kept in all when
// server.test_results_max_bytes is absent. A BOUND ON THE TABLE, AND NOT ONLY ON
// TIME, because a busy deployment's rows could otherwise take back the ledger job
// detail's retention freed, and the startup integrity scan reads all of it: 55 s for
// 740 MB against an 80 s bound (#572). 128 MiB costs that scan about 10 s, and at the
// most one job can keep, 87 KiB, it holds about 1,500 jobs.
const DefaultTestResultsMaxBytes = 128 * MiB

// minTestResultsMaxBytes is the smallest bound accepted: it holds a dozen jobs at
// the most one can keep.
const minTestResultsMaxBytes = MiB

// TestResultsRetentionDuration parses server.test_results_retention, reporting the
// default when unset.
func (s *ServerConfig) TestResultsRetentionDuration() (time.Duration, error) {
	if s == nil || strings.TrimSpace(s.TestResultsRetention) == "" {
		return DefaultTestResultsRetention, nil
	}
	raw := s.TestResultsRetention
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("server.test_results_retention: %q is not a duration such as \"336h\": %w", raw, err)
	}
	if d < minJobDetailRetention {
		return 0, fmt.Errorf("server.test_results_retention: %s is shorter than an hour, which would delete a job's "+
			"test results before anyone could read them; give at least \"1h\"", d)
	}

	return d, nil
}

// TestResultsBound is server.test_results_max_bytes, reporting the default when
// unset.
func (s *ServerConfig) TestResultsBound() (ByteSize, error) {
	if s == nil || s.TestResultsMaxBytes == 0 {
		return DefaultTestResultsMaxBytes, nil
	}
	if s.TestResultsMaxBytes < minTestResultsMaxBytes {
		return 0, fmt.Errorf("server.test_results_max_bytes: %s is under %s, which holds too few jobs to rank any "+
			"test by", s.TestResultsMaxBytes, minTestResultsMaxBytes)
	}

	return s.TestResultsMaxBytes, nil
}

// MinJobHistoryRetention is the shortest server.job_history_retention accepted.
//
// GITHUB'S LIMITS, AND ROOM PAST THEM. A run lasts at most 35 days and is re-run at
// most 30 days after it first ran (GitHub's documentation, read 2026-12-23), so past
// 60 days no message names a job whose record is gone. The longest window a decision of
// billet's reads history over is 30 days.
const MinJobHistoryRetention = 60 * 24 * time.Hour

// JobHistoryPolicy is what server.job_history_retention and
// server.job_history_exported ask for.
type JobHistoryPolicy struct {
	// Retention is how long a finished job's record is kept; zero keeps every one.
	Retention time.Duration
	// Exported says something reads the usage export, so only a job whose export was
	// confirmed goes.
	Exported bool
}

// JobHistory parses the two settings, which are given together or not at all: whether
// usage is exported decides whether deleting a record can lose a bill, and billet cannot
// see that for itself.
func (s *ServerConfig) JobHistory() (JobHistoryPolicy, error) {
	if s == nil {
		return JobHistoryPolicy{}, nil
	}
	raw := strings.TrimSpace(s.JobHistoryRetention)
	if raw == "" {
		if s.JobHistoryExported != nil {
			return JobHistoryPolicy{}, errors.New("server.job_history_exported says whether a job's record may be " +
				"deleted before its usage is exported, and nothing deletes one without " +
				"server.job_history_retention; give both or neither")
		}

		return JobHistoryPolicy{}, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return JobHistoryPolicy{}, fmt.Errorf("server.job_history_retention: %q is not a duration in hours such as "+
			"\"2160h\" (90 days): %w", s.JobHistoryRetention, err)
	}
	if d < MinJobHistoryRetention {
		return JobHistoryPolicy{}, fmt.Errorf("server.job_history_retention: %s is shorter than 1440h (60 days), "+
			"and GitHub can name a job again for over a month; give at least \"1440h\"", d)
	}
	if s.JobHistoryExported == nil {
		return JobHistoryPolicy{}, errors.New("server.job_history_retention deletes the records `billet usage export` " +
			"reads, so say whether anything exports them: server.job_history_exported: true keeps each job until " +
			"`billet usage confirm` says its record was stored, and false deletes on age alone")
	}

	return JobHistoryPolicy{Retention: d, Exported: *s.JobHistoryExported}, nil
}
