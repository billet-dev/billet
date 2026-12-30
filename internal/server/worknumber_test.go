package server

import (
	"fmt"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// finishedOn is a job's completion as GitHub tells it, naming the runner of the one open lease that has
// its request.
func finishedOn(t *testing.T, a *alloc.Allocator, job dispatch.Job) dispatch.Job {
	t.Helper()

	open, err := a.OpenLeasesOfRequest(t.Context(), job.RequestID)
	if err != nil || len(open) != 1 {
		t.Errorf("request %d is that of %+v, %v, want one lease to finish", job.RequestID, open, err)

		return job
	}
	job.RunnerName = provider.InstanceName(open[0].ID)

	return job
}

// The tests of one lease name what it is owed by its request, which these turn into the id it is kept
// under. TWO THINGS UNDER ONE REQUEST FAIL THE TEST: it has to say which it means.

func workNumbered(l *Listener, request int64) workID {
	id, _ := owedUnderNumber(l, request)

	return id
}

func underNumber(l *Listener, request int64) *pendingCleanup {
	_, entry := owedUnderNumber(l, request)

	return entry
}

func owedUnderNumber(l *Listener, request int64) (workID, *pendingCleanup) {
	var (
		at    workID
		found *pendingCleanup
	)
	for id, entry := range l.allWork() {
		if entry.job.RequestID != request {
			continue
		}
		if found != nil {
			panic(fmt.Sprintf("two things are owed under request %d: %s and %s", request, at, id))
		}
		at, found = id, entry
	}
	if found == nil {
		at = heldWork(l, request)
	}

	return at, found
}

// heldWork is the work of the lease held or promised for a request, and of a lease nobody has where
// there is none.
func heldWork(l *Listener, request int64) workID {
	if held := l.running[request]; held != nil {
		return workID(held.ID)
	}

	return workID(fmt.Sprintf("the lease of request %d", request))
}

// keepUnder keeps an entry as the listener would have.
func keepUnder(l *Listener, request int64, entry *pendingCleanup) {
	id := heldWork(l, request)
	if entry.lease != nil {
		id = workID(entry.lease.ID)
	} else if named := namedLease(entry.job); named != "" {
		id = workID(named)
	}
	l.keepWork(id, entry)
}

func keepAll(l *Listener, entries map[int64]*pendingCleanup) {
	l.cleanup = nil
	for request, entry := range entries {
		keepUnder(l, request, entry)
	}
}

// anyGone says whether a stop or a force of one lease confirmed its machine gone.
func anyGone(done map[workID]bool) bool {
	for _, gone := range done {
		if gone {
			return true
		}
	}

	return false
}
