package jobrecord

import (
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// A RECORD'S WAIT AND RUN ARE THE LIST'S (#519): from GitHub queueing the job to its start, and from its start
// to GitHub's result reaching billet, each null where an end is not recorded and a run whose ends are out of
// order null too, never a negative figure.
func TestARecordsWaitAndRunAreTheLists(t *testing.T) {
	t.Parallel()

	rec := alloc.JobRecord{GitHubQueuedAt: "2026-12-12T10:00:00Z", StartedAt: "2026-12-12T10:00:07Z",
		ResultAt: "2026-12-12T10:05:07Z"}
	out := Build(Parts{Job: rec})
	if out.WaitMillis == nil || *out.WaitMillis != 7000 || out.RunMillis == nil || *out.RunMillis != 300_000 {
		t.Errorf("wait %v and run %v; want 7000 and 300000", out.WaitMillis, out.RunMillis)
	}

	rec.GitHubQueuedAt, rec.ResultAt = "", ""
	if out := Build(Parts{Job: rec}); out.WaitMillis != nil || out.RunMillis != nil {
		t.Errorf("a job with neither end recorded has wait %v and run %v; want both null", out.WaitMillis,
			out.RunMillis)
	}

	rec.ResultAt = "2026-12-12T10:00:01Z"
	if out := Build(Parts{Job: rec}); out.RunMillis != nil {
		t.Errorf("a result recorded before the start ran %d ms; want null", *out.RunMillis)
	}
}
