package egress

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A NODE VOUCHES FOR REFUSING ITS OWN ADDRESS ONLY WHILE ITS NEWEST ANSWER IS FRESH AND ITS RECORD READS
// (#1509, #1512): could-not-tell is everything else, an unreadable record even once something is held, and
// every address held stays refused whatever it says.
func TestTheNodeVouchesOnlyWhileItsAnswerIsFreshAndItsRecordReads(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	for _, c := range []struct {
		name     string
		seen     time.Duration
		none     bool
		unread   bool
		unset    bool
		want     OwnAddressAnswer
		refusing bool
	}{
		{name: "an answer half an hour old", seen: 30 * time.Minute, want: OwnAddressYes, refusing: true},
		{name: "an answer an hour old", seen: time.Hour, want: OwnAddressYes, refusing: true},
		{name: "an answer an hour and a minute old", seen: 61 * time.Minute, want: OwnAddressStale},
		{name: "none learned", none: true, want: OwnAddressLearning},
		{name: "a record unreadable, something learned", seen: time.Minute, unread: true, want: OwnAddressUnreadable},
		{name: "a node that learns none", unset: true, want: OwnAddressNone},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			o := heldOwn(t)
			if c.unset {
				o.probe = ""
			}

			o.now = func() time.Time { return now }

			// AN UNREADABLE RECORD is a file that is there and is not one, read again at every answer.
			if c.unread {
				o.loaded = false
				if err := os.WriteFile(o.path, []byte("not a record"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			if !c.none {
				o.seen = []seenAddress{{addr: netip.MustParseAddr("203.0.113.7"), last: now.Add(-c.seen)}}
			}

			if got := o.Answer(); got != c.want {
				t.Fatalf("Answer() = %v, want %v", got, c.want)
			}

			if got := o.Refuses(); got != c.refusing {
				t.Fatalf("Refuses() = %t, want %t", got, c.refusing)
			}

			if !c.none && !c.unset && len(o.prefixes()) != 1 {
				t.Fatalf("an address held is not refused whatever the node says: %v", o.prefixes())
			}
		})
	}
}

// A NODE THAT CANNOT VOUCH FOR ITS OWN ADDRESS STARTS NO ROUTED GUEST (#1509), stale or unreadable as much as
// still learning, saying why and naming no address; a bridge guest, never refused the address, starts.
func TestANodeThatCannotVouchStartsNoRoutedGuest(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name string
		set  func(o *OwnAddresses)
		says string
	}{
		{"stale", func(o *OwnAddresses) { o.seen[0].last = time.Now().Add(-2 * time.Hour) }, "has answered nothing for more than an hour"},
		{"unreadable", func(o *OwnAddresses) { o.loaded = false }, "cannot be read, so what it held is not known"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)
			h.own = heldOwn(t, "203.0.113.7")

			o := h.own
			o.mu.Lock()
			c.set(o)
			o.mu.Unlock()

			// AN UNREADABLE RECORD STAYS UNREAD: its file is not there to read, so make one that cannot be.
			if !o.loaded {
				if err := os.WriteFile(o.path, []byte("not a record"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			h.Prepare(t.Context())

			err := h.Attach(t.Context(), aWorkspace(), Public())
			if !errors.Is(err, ErrOwnAddressUnlearned) || !strings.Contains(err.Error(), c.says) ||
				strings.Contains(err.Error(), "203.0.113") {
				t.Fatalf("a workspace on a node that cannot vouch answered %v, want refused saying %q, naming no "+
					"address", err, c.says)
			}

			if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
				t.Fatalf("a bridge guest was refused: %v", err)
			}
		})
	}
}

// THE PROBE'S LOOP ASKS AT ONCE, AGAIN SOONER AFTER A FAILURE, AND AT ITS INTERVAL ONCE ANSWERED (#1509): a
// failure is asked again after 30 s, doubling up to the interval, an answer resets that, and what is held
// changing is told once, so the rules that refuse it are written at once; a failure that changes nothing
// the node says, its answer still fresh, tells nothing.
func TestTheProbesLoopBacksOffAndTellsWhatChanged(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()

		var (
			mu      sync.Mutex
			asked   []time.Duration
			changed []time.Duration
		)

		o := NewOwnAddresses(filepath.Join(t.TempDir(), "own.json"), "https://probe.invalid/", slog.New(slog.DiscardHandler))
		o.public = func(netip.Addr) bool { return true }
		o.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			mu.Lock()
			asked = append(asked, time.Since(start))
			n := len(asked)
			mu.Unlock()

			if n <= 6 || n == 8 {
				return nil, errors.New("the probe is unreachable")
			}

			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
				Body: io.NopCloser(strings.NewReader("203.0.113.7\n"))}, nil
		})}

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

		time.Sleep(25 * time.Minute)
		synctest.Wait()
		stop()
		<-done

		// UP TO THE INTERVAL, NEVER PAST IT, and a failure after an answer is asked again after 30 s, the
		// backoff begun anew.
		want := []time.Duration{0, 30 * time.Second, 90 * time.Second, 210 * time.Second, 450 * time.Second,
			750 * time.Second, 1050 * time.Second, 1350 * time.Second, 1380 * time.Second}
		if !slices.Equal(asked, want) {
			t.Fatalf("asked at %v, want %v", asked, want)
		}

		// THE ANSWER'S LEARNING, AND THE NODE NOW VOUCHING, ARE ONE CHANGE, told when it is learned.
		if !slices.Equal(changed, []time.Duration{1050 * time.Second}) {
			t.Fatalf("told of a change at %v, want once, when the address was learned", changed)
		}
	})
}

// roundTrip is an http.RoundTripper of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A RUNNING GUEST THAT REACHES PUBLIC ADDRESSES IS NOT RESTORED WHILE THE NODE'S RECORD OF ITS OWN CANNOT BE READ
// AND NOTHING IS HELD (#1512): a full workspace, or an open routed guest an older node started, is closed
// rather than run refusing none of the addresses the record held; a limited one is restored, its list being
// no public range; and once the record is moved aside, the next recovery serves what was closed.
func TestAPublicGuestIsNotRestoredWhileTheOwnRecordCannotBeRead(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name     string
		policy   func(t *testing.T) *Policy
		restored bool
		// noRules has the tables hold nothing of it, so it is restored from its record alone; held is
		// what this process learned before the restore.
		noRules bool
		held    []string
	}{
		{"a full workspace", func(*testing.T) *Policy { return Public() }, false, false, nil},
		{"an open routed guest", func(*testing.T) *Policy { return Observe() }, false, false, nil},
		{"an open routed guest with no rules", func(*testing.T) *Policy { return Observe() }, false, true, nil},
		{"a limited workspace", func(t *testing.T) *Policy {
			t.Helper()

			return listed(t, "example.com")
		}, true, false, nil},
		// SOMETHING HELD: refused whatever the record held, so the guest runs refusing it.
		{"a full workspace, an address held", func(*testing.T) *Policy { return Public() }, true, false,
			[]string{"203.0.113.7"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)

			own := NewOwnAddresses(filepath.Join(t.TempDir(), "own.json"), "https://probe.invalid/",
				slog.New(slog.DiscardHandler))
			if err := os.WriteFile(own.path, []byte("not a record"), 0o600); err != nil {
				t.Fatal(err)
			}

			h.own = own
			own.hold(c.held...)
			h.Prepare(t.Context())

			if err := h.writeFile(aWorkspace(), c.policy(t), 0xb1e70005); err != nil {
				t.Fatal(err)
			}

			if c.noRules {
				f.mu.Lock()
				f.tableListing = func(string) string { return `{"nftables":[]}` }
				f.mu.Unlock()
			} else {
				closedTables(t, f, "bw-7")
			}

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			a := h.live[guestKey]
			if restored := a != nil && !a.lost; restored != c.restored {
				t.Fatalf("restored %t, want %t: %+v", restored, c.restored, a)
			}

			if c.restored {
				if len(c.held) > 0 {
					if refused := refusedNets(t, scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey),
						guestKey); !slices.Contains(refused, "203.0.113.7/32") {
						t.Errorf("a guest restored while an address is held is refused %v, want it", refused)
					}
				}

				return
			}

			if n := closesWritten(f, routedTable, "bw-7"); n == 0 {
				t.Fatal("a guest the node cannot say it refuses its own addresses to was not closed")
			}

			// THE RECORD MOVED ASIDE: the node holds none and can read that it holds none, so what was
			// closed is served again.
			if err := os.Remove(own.path); err != nil {
				t.Fatal(err)
			}

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			if a := h.live[guestKey]; a == nil || a.lost {
				t.Fatalf("a closed guest is not served once the record was moved aside: %+v", a)
			}
		})
	}
}

// A WORKSPACE WHOSE RULES DO NOT REFUSE AN OWN ADDRESS THE NODE HOLDS IS CLOSED WHEN ITS RULES CANNOT BE JUDGED,
// OR CANNOT BE WRITTEN AGAIN (#1510): the address is known needing nothing read, so rules that leave it
// reachable are not left in force on a listing that failed or a rewrite that did.
func TestAWorkspaceThatDoesNotRefuseAHeldOwnAddressIsClosedWhenItCannotBeFixed(t *testing.T) {
	t.Parallel()

	drop := "add rule inet billet_egress_routed job_" + guestKey + " drop"

	for _, c := range []struct {
		name      string
		listing   bool
		installs  bool
		learnsOne bool
		closed    bool
	}{
		{"its tables unread, an address learned", false, true, true, true},
		{"its tables unread, nothing new learned", false, true, false, false},
		{"its rewrite refused, an address learned", true, false, true, true},
		{"its rewrite refused, nothing new learned", true, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := aHost(t, f)
			h.own = heldOwn(t, "203.0.113.7")
			h.Prepare(t.Context())

			if err := h.Attach(t.Context(), aWorkspace(), Public()); err != nil {
				t.Fatal(err)
			}

			if c.listing {
				local, err := h.networks()
				if err != nil {
					t.Fatal(err)
				}

				f.mu.Lock()
				f.tableListing = workspaceListing(h.live[guestKey].binding(local))
				f.mu.Unlock()
			}

			var refused atomic.Int32

			if !c.installs {
				f.mu.Lock()
				f.refuse = func(script string, _ []string) error {
					if strings.Contains(script, "redirect to :") {
						refused.Add(1)

						return errors.New("Error: Could not process rule: Operation not permitted")
					}

					return nil
				}
				f.mu.Unlock()
			}

			if c.learnsOne {
				h.own.hold("198.51.100.20", "203.0.113.7")
			} else {
				// SOMETHING ELSE TO REWRITE, so a refused rewrite is asked for at all: a network the host joined.
				h.locals = func() ([]netip.Prefix, error) {
					return []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24"), netip.MustParsePrefix("192.0.2.9/24")}, nil
				}
			}

			before := len(f.allScripts())
			h.verify(t.Context())

			if !c.installs && refused.Load() == 0 {
				t.Fatal("no rewrite was asked, so its refusal proves nothing")
			}

			closed := slices.ContainsFunc(f.allScripts()[before:], func(s string) bool { return strings.Contains(s, drop) })
			if closed != c.closed {
				t.Fatalf("closed %t, want %t; scripts:\n%s", closed, c.closed, strings.Join(f.allScripts()[before:], "\n"))
			}
		})
	}
}

// THE NODE'S OWN ADDRESSES ARE REFUSED BEFORE A WORKSPACE'S STORAGE NETWORK (#1510), in its own chain, so a
// storage network that holds one, or comes to, reaches it on Ceph's ports never; and a start whose storage
// network holds one is refused, naming no address.
func TestTheOwnAddressIsRefusedBeforeTheStorageNetwork(t *testing.T) {
	t.Parallel()

	b := aServedWorkspace()
	b.own = []netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")}
	b.storage = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}

	script := attachScript(b)
	ownAt := strings.Index(script, "ip daddr { 203.0.113.7/32 } goto deny_"+guestKey)
	storageAt := strings.Index(script, "ip daddr { 203.0.113.0/24 }")

	if ownAt < 0 || storageAt < 0 || ownAt > storageAt {
		t.Fatalf("the own address is not refused ahead of the storage network (%d, %d):\n%s", ownAt, storageAt, script)
	}

	f := newFakeNft()
	f.guardTable = guardTableOf(guardStorageSet, workspaceDrop, forwardAccept)
	h := aHost(t, f)
	h.own = heldOwn(t, "203.0.113.7")
	h.Prepare(t.Context())

	// THROUGH THE HOST, the binding it writes from holds the addresses it holds.
	elsewhere, err := listed(t, "example.com").WithStorage([]netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aWorkspace(), elsewhere); err != nil {
		t.Fatal(err)
	}

	written := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)
	if ownAt, storageAt := strings.Index(written, "ip daddr { 203.0.113.7/32 } goto deny_"+guestKey),
		strings.Index(written, "ip daddr { 10.20.0.0/24 }"); ownAt < 0 || storageAt < 0 || ownAt > storageAt {
		t.Fatalf("the host wrote no refusal of its own address ahead of the storage network (%d, %d):\n%s", ownAt,
			storageAt, written)
	}

	h.Detach(t.Context(), guestKey)

	p, err := listed(t, "example.com").WithStorage([]netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	err = h.Attach(t.Context(), aWorkspace(), p)
	if err == nil || !strings.Contains(err.Error(), "storage network holds this node's own public address") ||
		strings.Contains(err.Error(), "203.0.113") {
		t.Fatalf("a workspace whose storage network holds the own address answered %v, want refused naming no "+
			"address", err)
	}
}
