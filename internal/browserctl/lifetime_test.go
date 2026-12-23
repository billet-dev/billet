package browserctl

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/config"
)

// A START WHOSE EVERY GOLDEN'S HOST LETS NO SESSION LIVE THAT LONG IS REFUSED AS TOO LONG, never no
// room (ADR-057): a fresh start, and a context's walk, on a lambda-microvm golden alone; and at a
// lifetime that fits, each is started.
func TestAStartTooLongForAMicroVMIsRefusedAsTooLong(t *testing.T) {
	t.Parallel()

	h := newContextHarnessOn(t, config.ProviderLambdaMicroVM)

	for name, req := range map[string]StartRequest{
		"a fresh start":   {ApplicationID: h.app.ID, Lifetime: 8 * time.Hour},
		"a context start": {ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true, Lifetime: 8 * time.Hour},
	} {
		_, err := h.c.Start(t.Context(), req)
		if !errors.Is(err, alloc.ErrSessionTooLong) || errors.Is(err, alloc.ErrNoCapacity) {
			t.Errorf("%s past a MicroVM's life = %v, want ErrSessionTooLong, never no room", name, err)
		}
	}

	if _, err := h.c.Start(t.Context(), StartRequest{ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true,
		Lifetime: time.Hour}); err != nil {
		t.Errorf("a context start of an hour on a lambda-microvm golden = %v", err)
	}
}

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

	// A WRITE WHOSE OUTCOME WAS NOT READ IS NEVER THE NO ROOM an earlier golden met, which a caller asks
	// again, and what that golden met is still said.
	unread := errors.New("the commit's answer was lost")
	if err := walkAnswer(unread, []error{room}); !errors.Is(err, unread) || errors.Is(err, alloc.ErrNoCapacity) ||
		!strings.Contains(err.Error(), room.Error()) || !strings.HasSuffix(err.Error(), unread.Error()) {
		t.Errorf("a walk that ended on a write not read = %v, want it, saying the room and never being it", err)
	}
}

// GOLDENS REFUSING FOR DIFFERENT REASONS NO MOMENT CHANGES ARE NO GOLDEN THAT FITS (#1726), never
// the no room each wrapped: every pair of reasons and all three, in either order, answer
// ErrNoGoldenFits wrapping each reason met and nothing else, which a keep-alive does not run; a
// shared reason keeps its own answer, stale beside a list no host enforces stays stale, and one
// golden wanting room is still no room.
func TestGoldensRefusingForMixedReasonsFitNone(t *testing.T) {
	t.Parallel()

	stale := fmt.Errorf("%w (%w)", alloc.ErrNoCapacity, alloc.ErrGoldenStale)
	enforced := fmt.Errorf("%w for golden g2: %w", alloc.ErrNoCapacity, alloc.ErrNoEnforcingHost)
	past := fmt.Errorf("%w for golden g3: %w", alloc.ErrNoCapacity, alloc.ErrPastBackendLife)
	room := fmt.Errorf("%w for golden g4: no host has room", alloc.ErrNoCapacity)

	reasons := map[error]error{stale: alloc.ErrGoldenStale, enforced: alloc.ErrNoEnforcingHost,
		past: alloc.ErrPastBackendLife}

	for name, tried := range map[string][]error{
		"stale and too long":              {stale, past},
		"too long and stale":              {past, stale},
		"not enforced and too long":       {enforced, past},
		"too long and not enforced":       {past, enforced},
		"all three":                       {stale, enforced, past},
		"all three, too long first":       {past, enforced, stale},
		"stale, too long and stale again": {stale, past, stale},
	} {
		for _, answer := range []error{walkAnswer(tried[len(tried)-1], tried), permanentAnswer(tried)} {
			if !errors.Is(answer, ErrNoGoldenFits) || errors.Is(answer, alloc.ErrNoCapacity) {
				t.Errorf("%s: %v, want ErrNoGoldenFits and never no room", name, answer)
			}

			for _, err := range []error{stale, enforced, past} {
				if met := slices.Contains(tried, err); errors.Is(answer, reasons[err]) != met {
					t.Errorf("%s: %v wraps %v: %t, want %t", name, answer, reasons[err], !met, met)
				}
			}

			// BESIDE NO ROOM, as the session too long is, it is still not run.
			for _, err := range []error{answer, fmt.Errorf("%w: %w", answer, alloc.ErrNoCapacity)} {
				if got := skipReason(err); got != "" {
					t.Errorf("%s: skipReason(%v) = %q, want not run", name, err, got)
				}
			}
		}
	}

	// A SHARED REASON IS ITS OWN ANSWER, and stale beside a list no host enforces stays stale.
	for name, c := range map[string]struct {
		tried []error
		want  error
	}{
		"every golden stale":         {[]error{stale, stale}, alloc.ErrGoldenStale},
		"every golden too long":      {[]error{past, past}, alloc.ErrSessionTooLong},
		"every list unenforced":      {[]error{enforced, enforced}, alloc.ErrAllowedHostsNotEnforced},
		"stale beside an unenforced": {[]error{stale, enforced}, alloc.ErrGoldenStale},
	} {
		if answer := permanentAnswer(c.tried); !errors.Is(answer, c.want) || errors.Is(answer, ErrNoGoldenFits) {
			t.Errorf("%s: %v, want %v and never ErrNoGoldenFits", name, answer, c.want)
		}
	}

	// ONE GOLDEN WANTING ROOM IS NO ROOM, whatever the others said, and none tried is no answer.
	if answer := walkAnswer(room, []error{stale, past, room}); errors.Is(answer, ErrNoGoldenFits) ||
		!errors.Is(answer, alloc.ErrNoCapacity) {
		t.Errorf("a walk one golden of which wanted room = %v, want no room", answer)
	}

	if answer := permanentAnswer(nil); answer != nil {
		t.Errorf("no golden tried = %v, want nil", answer)
	}
}

// A START WHOSE GOLDENS REFUSE IT FOR MIXED REASONS NO MOMENT CHANGES IS NO GOLDEN THAT FITS, through
// each walk (#1726): on a lambda-microvm host, the newest golden built under a Firecracker build no
// host has is stale and the older one is past the host's life, so a fresh start and a context's
// start each answer ErrNoGoldenFits, wrapping both reasons and never no room.
func TestAStartWhoseGoldensRefuseForMixedReasonsFitsNone(t *testing.T) {
	t.Parallel()

	h := newContextHarnessOn(t, config.ProviderLambdaMicroVM)
	h.publishNewerGoldenUnder(t, true, "sha256:another")

	for name, req := range map[string]StartRequest{
		"a fresh start":   {ApplicationID: h.app.ID, Lifetime: 8 * time.Hour},
		"a context start": {ApplicationID: h.app.ID, ContextID: h.context.ID, Persist: true, Lifetime: 8 * time.Hour},
	} {
		_, err := h.c.Start(t.Context(), req)
		if !errors.Is(err, ErrNoGoldenFits) || !errors.Is(err, alloc.ErrGoldenStale) ||
			!errors.Is(err, alloc.ErrPastBackendLife) || errors.Is(err, alloc.ErrNoCapacity) {
			t.Errorf("%s on a stale golden and one past its life = %v, want ErrNoGoldenFits wrapping both, "+
				"never no room", name, err)
		}
	}
}
