package browserctl

import (
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/browser"
)

// A SESSION NO HOST LETS LIVE THAT LONG IS REFUSED ONLY WHEN EVERY GOLDEN SAYS SO (ADR-057), and
// then as the request's to mend, never as no room, which a keep-alive would try again soon.
func TestASessionTooLongIsRefusedOnlyWhenEveryGoldenSaysSo(t *testing.T) {
	t.Parallel()

	past := fmt.Errorf("%w for a browser session of golden g1: %w", alloc.ErrNoCapacity, alloc.ErrPastBackendLife)
	room := fmt.Errorf("%w for a browser session of golden g2: no host has room", alloc.ErrNoCapacity)

	err := lastsPastAll([]error{past, past})
	if !errors.Is(err, alloc.ErrSessionTooLong) || !errors.Is(err, alloc.ErrPastBackendLife) ||
		errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("every golden past its backend's life = %v, want ErrSessionTooLong and never no room", err)
	}

	for name, tried := range map[string][]error{"none tried": nil, "one wanting room": {past, room}} {
		if err := lastsPastAll(tried); err != nil {
			t.Errorf("%s: %v, want nil", name, err)
		}
	}

	if got := skipReason(lastsPastAll([]error{past})); got != "" {
		t.Errorf("skipReason(every golden past its life) = %q, want not run", got)
	}

	if got := skipReason(past); got != browser.RunNoCapacity {
		t.Errorf("skipReason(one golden past its life, still no room) = %q, want %q", got, browser.RunNoCapacity)
	}

	// BESIDE NO ROOM, the session too long is still not run.
	if got := skipReason(fmt.Errorf("%w: %w", alloc.ErrSessionTooLong, alloc.ErrNoCapacity)); got != "" {
		t.Errorf("skipReason(too long beside no room) = %q, want not run", got)
	}

	// THE WALK'S ANSWER: every golden past its life is the session too long; one beside room is
	// every golden's no room.
	if err := walkAnswer(past, []error{past, past}); !errors.Is(err, alloc.ErrSessionTooLong) ||
		errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("a walk every golden of which was past its life = %v, want ErrSessionTooLong", err)
	}

	stale := fmt.Errorf("%w (%w)", alloc.ErrNoCapacity, alloc.ErrGoldenStale)
	if err := walkAnswer(stale, []error{stale, stale}); !errors.Is(err, alloc.ErrGoldenStale) ||
		errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("a walk every golden of which was stale = %v, want ErrGoldenStale, never no room", err)
	}

	if err := walkAnswer(room, []error{past, room}); errors.Is(err, alloc.ErrSessionTooLong) ||
		!errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("a walk one golden of which wanted room = %v, want no room", err)
	}
}
