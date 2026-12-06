package egress

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A RECORD DATED AHEAD OF THE CLOCK VOUCHES FOR NOTHING (#1509): before this process's probe answers, a newest
// answer past now by more than a minute is stale, since it would otherwise vouch until the clock caught
// up; once the probe answers, its own answer is judged on the clock's monotonic reading, whatever the
// record's times say.
func TestARecordDatedAheadOfTheClockVouchesForNothing(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	o := heldOwn(t)
	o.now = func() time.Time { return now }
	o.seen = []seenAddress{{addr: netip.MustParseAddr("203.0.113.7"), last: now.Add(10 * time.Minute)}}

	for _, c := range []struct {
		name     string
		newest   time.Duration
		answered time.Duration
		want     OwnAddressAnswer
	}{
		{"recorded ten minutes ahead", 10 * time.Minute, 0, OwnAddressStale},
		{"recorded half a minute ahead", 30 * time.Second, 0, OwnAddressYes},
		{"recorded ahead, answered five minutes ago", 10 * time.Minute, -5 * time.Minute, OwnAddressYes},
		{"recorded ahead, answered an hour and a minute ago", 10 * time.Minute, -61 * time.Minute, OwnAddressStale},
	} {
		o.seen[0].last = now.Add(c.newest)

		o.answered = time.Time{}
		if c.answered != 0 {
			o.answered = now.Add(c.answered)
		}

		if got := o.Answer(); got != c.want {
			t.Errorf("%s: Answer() = %v, want %v", c.name, got, c.want)
		}
	}
}

// THE PROBE'S LOOP TELLS A RECORD THAT BECAME READABLE (#1509, #1512): what it held is refused once it is read,
// at the loop's next turn, as an address the probe answered is; what was held is carried from turn to turn,
// never read again before an ask, where the record's loading would hide it.
func TestTheProbesLoopTellsARecordThatBecameReadable(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()

		var (
			mu      sync.Mutex
			changed []time.Duration
		)

		o := NewOwnAddresses(filepath.Join(t.TempDir(), "own.json"), "https://probe.invalid/", slog.New(slog.DiscardHandler))
		o.public = func(netip.Addr) bool { return true }
		o.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
				Body: io.NopCloser(strings.NewReader("203.0.113.7\n"))}, nil
		})}

		if err := os.WriteFile(o.path, []byte("not a record"), 0o600); err != nil {
			t.Fatal(err)
		}

		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})

		go func() {
			defer close(done)

			o.Run(ctx, OwnAddressEvery, func(context.Context) {
				mu.Lock()
				changed = append(changed, time.Since(start))
				mu.Unlock()
			})
		}()

		time.Sleep(100 * time.Second)

		raw, err := json.Marshal(ownAddressRecord{Schema: ownAddressSchema, Addresses: []ownAddressRecent{
			{Address: "198.51.100.20", LastSeen: time.Now().UTC()},
		}})
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(o.path, raw, 0o600); err != nil {
			t.Fatal(err)
		}

		time.Sleep(300 * time.Second)
		synctest.Wait()
		stop()
		<-done

		if !slices.Equal(changed, []time.Duration{0, 300 * time.Second}) {
			t.Fatalf("told of a change at %v, want at the first answer and at the turn that read the record", changed)
		}

		if held := o.Held(); !slices.Contains(held, netip.MustParseAddr("198.51.100.20")) {
			t.Fatalf("the record's address is not held once it read: %v", held)
		}
	})
}

// A RECORD THAT BECAME UNREADABLE IS ONE THAT CANNOT BE READ (#1512): read once, then damaged or replaced
// by a newer billet's, it is never written over, and the node cannot vouch until it reads or is moved
// aside, while everything it holds stays refused.
func TestARecordThatBecameUnreadableIsUnread(t *testing.T) {
	t.Parallel()

	p := newProbeServer(t, says("203.0.113.7"))
	path := filepath.Join(t.TempDir(), "own.json")
	o := ownAt(t, path, p, slog.New(slog.DiscardHandler))

	if !o.Learn(t.Context()) || o.Answer() != OwnAddressYes {
		t.Fatalf("the probe's first answer left the node saying %v", o.Answer())
	}

	if err := os.WriteFile(path, []byte("not a record"), 0o600); err != nil {
		t.Fatal(err)
	}

	o.Learn(t.Context())

	if got := o.Answer(); got != OwnAddressUnreadable {
		t.Fatalf("a record that became unreadable left the node saying %v, want unreadable", got)
	}

	if !slices.Contains(o.Held(), netip.MustParseAddr("203.0.113.7")) {
		t.Fatal("what the node learned is no longer held")
	}

	if raw, err := os.ReadFile(path); err != nil || string(raw) != "not a record" {
		t.Fatalf("a record that could not be read was written over: %q, %v", raw, err)
	}
}

// A REFRESH ON A CANCELLED CONTEXT WRITES NOTHING (#1509): its tables would read as unreadable, and a
// workspace whose rules lack an address just learned would be closed for a stop, not for its rules.
func TestARefreshOnACancelledContextWritesNothing(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")}, nil }
	h.own = heldOwn(t, "203.0.113.7")
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
		t.Fatal(err)
	}

	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = workspaceListing(h.live[guestKey].binding(local))
	f.mu.Unlock()

	h.own.hold("198.51.100.20", "203.0.113.7")

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	before := len(f.allScripts())
	h.RefreshOwn(cancelled)

	if n := len(f.allScripts()); n != before {
		t.Fatalf("a refresh on a cancelled context wrote %d scripts", n-before)
	}

	// THE CONTROL: the same refresh, not cancelled, writes the address in.
	h.RefreshOwn(t.Context())

	if !slices.ContainsFunc(f.allScripts()[before:], func(s string) bool { return strings.Contains(s, "198.51.100.20/32") }) {
		t.Fatal("a refresh did not write the address just learned")
	}
}

// LEARNING AN ADDRESS A WIDER REFUSAL ALREADY HOLDS IS A REWRITE, NEVER A REPAIR (#1509, #1510): a workspace on
// a host whose own network covers the address is written again with it ahead of its storage network, its
// report whole; and while a table its rules rest on cannot be read, its rules are judged by what they were
// written from, so the address it does not refuse closes it, never reads as rules gone.
func TestLearningACoveredAddressIsARewriteNeverARepair(t *testing.T) {
	t.Parallel()

	for _, natUnread := range []bool{false, true} {
		f := newFakeNft()
		h := aHost(t, f)
		h.locals = func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24"), netip.MustParsePrefix("203.0.113.5/24")}, nil
		}
		h.own = heldOwn(t)
		h.Prepare(t.Context())

		// RUNNING ALREADY, an earlier process's, restored while the node still learns its address.
		h.mu.Lock()
		h.marksKnown = true
		h.mu.Unlock()

		if err := h.attach(t.Context(), aWorkspace(), Public(), 0xb1e70005); err != nil {
			t.Fatal(err)
		}

		local, err := h.networks()
		if err != nil {
			t.Fatal(err)
		}

		listing := workspaceListing(h.live[guestKey].binding(local))

		f.mu.Lock()
		f.tableListing = func(call string) string {
			if natUnread && strings.Contains(call, "ip billet_egress_nat") {
				return "not a listing"
			}

			return listing(call)
		}
		f.mu.Unlock()

		h.own.hold("203.0.113.7")

		before := len(f.allScripts())
		h.verify(t.Context())

		written := strings.Join(f.allScripts()[before:], "\n")
		if _, incomplete := h.live[guestKey].rec.refusedNow(); incomplete {
			t.Fatalf("nat unread %t: learning a covered address read as the workspace's rules gone:\n%s", natUnread,
				written)
		}

		switch {
		case !natUnread && !strings.Contains(written, "ip daddr { 203.0.113.7/32 } goto deny_"+guestKey):
			t.Fatalf("the workspace was not written again with the address ahead of its storage network:\n%s", written)
		case natUnread && !strings.Contains(written, "add rule inet billet_egress_routed job_"+guestKey+" drop"):
			t.Fatalf("a workspace that does not refuse an address held, its tables unread, was not closed:\n%s",
				written)
		}
	}
}
