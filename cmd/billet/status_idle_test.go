package main

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// STATUS SAYS WHAT A STOPPED HOST MISSED, AND WHAT IT CANNOT TELL (#2256): a queue not read, never
// read, or not configured is never said as no wake having failed.
func TestIdleMissedLines(t *testing.T) {
	at := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	const none = "idle stop no scheduled wake is known to have failed in the last 30 days"

	for name, tc := range map[string]struct {
		report alloc.IdleMissedReport
		queued bool
		want   []string
	}{
		"nothing missed": {report: alloc.IdleMissedReport{QueueRead: at}, queued: true, want: []string{none}},
		"never read": {queued: true,
			want: []string{"idle stop the queue failed wakes land in has not been read yet"}},
		"no queue": {want: []string{"idle stop a scheduled wake that fails is recorded nowhere: " +
			"server.idle_stop.wake.dead_letter is not set"}},
		"read once, then not": {queued: true, report: alloc.IdleMissedReport{QueueRead: at, QueueFailed: at.Add(time.Hour)},
			want: []string{"idle stop could not read the queue failed wakes land in at 2026-12-22T10:00:00Z, so " +
				"one may be unsaid; it was last read at 2026-12-22T09:00:00Z"}},
		"never read, and failed": {queued: true, report: alloc.IdleMissedReport{QueueFailed: at},
			want: []string{"idle stop could not read the queue failed wakes land in at 2026-12-22T09:00:00Z, so " +
				"one may be unsaid"}},
		"both missed": {queued: true, report: alloc.IdleMissedReport{QueueRead: at,
			Missed: []alloc.IdleMissed{
				{Kind: alloc.IdleMissedWake, Missed: 1, FoundAt: at, DueAt: at.Add(-time.Hour), ErrorCode: "AccessDenied"},
				{Kind: alloc.IdleMissedKeepAlive, Missed: 3, FoundAt: at},
				{Kind: alloc.IdleMissedWake, Missed: 1, FoundAt: at.Add(-time.Hour)},
				{Kind: alloc.IdleMissedKeepAlive, Missed: 2, FoundAt: at},
			}},
			want: []string{"idle stop 2 scheduled wake(s) could not start this host in the last 30 days; the last found " +
				"2026-12-22T09:00:00Z, due 2026-12-22T08:00:00Z (AccessDenied)",
				"idle stop 5 keep-alive slot(s) were found overdue as the control plane started, in the last 30 days"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := idleMissedLines(&tc.report, tc.queued); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("said\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}
