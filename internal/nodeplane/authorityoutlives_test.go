package nodeplane

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/dispatch"
)

// A READ OF GITHUB OUTLIVES THE NODE'S ASK THAT STARTED IT, so the node's next
// ask finds its decided answer (#1676). The node gives up on an ask after two
// seconds; a read cancelled with that request was kept as undecided for thirty,
// the next ask was told unproven, and its restore went to GitHub, which had
// never seen a key only the site's store held. Each read here, like the real
// ones, decides only on a context still live when it is answered.
func TestAReadOutlivesTheAskThatStartedIt(t *testing.T) {
	t.Parallel()

	decided := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true}
	early := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true, Provisional: true}

	t.Run("a bound job's read", func(t *testing.T) {
		t.Parallel()

		var memory authorityMemory
		binding := alloc.PoolRunner{JobID: "job-1", RunID: 31}
		now := time.Now()
		reads := 0

		request, giveUp := context.WithCancel(t.Context())
		read := func(ctx context.Context) (dispatch.CacheAuthority, bool) {
			reads++
			giveUp()
			if ctx.Err() != nil {
				return dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31}, false
			}

			return decided, true
		}
		memory.resolve(request, "l1", binding, now, read)

		if got := memory.resolve(t.Context(), "l1", binding, now.Add(time.Second), read); got != decided ||
			reads != 1 {
			t.Errorf("the next ask was answered %+v after %d reads, want the decided %+v after one", got, reads,
				decided)
		}
	})

	t.Run("an unbound job's early read", func(t *testing.T) {
		t.Parallel()

		var memory earlyAuthorities
		log := slog.New(slog.DiscardHandler)
		now := time.Now()
		reads := 0

		request, giveUp := context.WithCancel(t.Context())
		read := func(ctx context.Context) (dispatch.CacheAuthority, error) {
			reads++
			giveUp()
			if err := ctx.Err(); err != nil {
				return dispatch.CacheAuthority{}, err
			}

			return early, nil
		}
		memory.resolve(request, "l1", 31, now, read, log)

		if got := memory.resolve(t.Context(), "l1", 31, now.Add(time.Second), read, log); got != early ||
			reads != 1 {
			t.Errorf("the next ask was answered %+v after %d reads, want the early %+v after one", got, reads,
				early)
		}
	})
}
