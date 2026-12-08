package api

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// A READ THAT FAILED IS KEPT BY NOBODY, not even until the next look: nothing of it is held.
func TestAFailedSharedReadIsNotHeld(t *testing.T) {
	t.Parallel()

	s := newSharedRead[int](time.Now, time.Minute, 5*time.Minute, 30, 4, time.Second)
	_, err := s.read(t.Context(), "7d", time.Hour, func(context.Context, time.Time, time.Time) (int, bool, error) {
		return 0, false, errors.New("disk on fire")
	})
	if err == nil {
		t.Fatal("a failed fetch was answered")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.held) != 0 || len(s.flying) != 0 {
		t.Errorf("held %d and flying %d after a failed read; want none", len(s.held), len(s.flying))
	}
}

// A READ ENDS AT ITS OWN BOUND, whatever its callers wait for: a fetch that never answers is
// answered could-not-tell once the bound passes.
func TestASharedReadEndsAtItsOwnBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := newSharedRead[int](time.Now, time.Minute, 5*time.Minute, 30, 4, 7*time.Second)
		begun := time.Now()
		_, err := s.read(t.Context(), "7d", time.Hour,
			func(ctx context.Context, _, _ time.Time) (int, bool, error) {
				<-ctx.Done()

				return 0, false, ctx.Err()
			})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(begun) != 7*time.Second {
			t.Errorf("a fetch that never answered ended with %v after %v; want its own deadline at 7s", err,
				time.Since(begun))
		}
	})
}

// THE STATISTICS AND THE COUNTS EACH COUNT FOUR REQUESTS FROM A READ AT ONCE, and let one
// person ask thirty times a minute.
func TestTheSharedReadsAreBoundedAsSaid(t *testing.T) {
	t.Parallel()

	stats, counts := newSharedStats(time.Now), newSharedCounts(time.Now)
	if cap(stats.computing) != 4 || cap(counts.computing) != 4 {
		t.Errorf("computing %d and %d at once; want 4 each", cap(stats.computing), cap(counts.computing))
	}
	if stats.people.limit != 30 || counts.people.limit != 30 || stats.budget != 30*time.Second ||
		counts.budget != 30*time.Second || stats.shared != time.Minute || counts.shared != time.Minute ||
		stats.kept != 5*time.Minute || counts.kept != 5*time.Minute {
		t.Errorf("stats %+v, counts %+v; want 30 a minute, a 30s read, shared a minute, kept five", stats, counts)
	}
}
