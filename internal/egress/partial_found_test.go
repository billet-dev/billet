package egress

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// foundDamage is what of a found guest's tables a case takes away (every entry holding drop, in the
// table named in), or adds (extra, in the table named in); none lists no tables at all.
type foundDamage struct {
	name, in, drop, extra string
	none, ended           bool
	holdsWithoutMarks     bool
}

// foundTables has f list a found guest's tables, whole but for d, until its drop is written, and then as
// the kernel lists them closed: a close's transaction writes the base chains again, which wakes a dormant
// table and refills an emptied base chain (TestRealEgressWakesADormantTable), so only what was judged
// before the drop can owe its job its end.
func foundTables(t *testing.T, f *fakeNft, mark uint32, d foundDamage) *atomic.Bool {
	t.Helper()

	var closed atomic.Bool

	f.mu.Lock()
	defer f.mu.Unlock()

	f.onScript = func(script string) {
		if strings.Contains(script, "job_"+guestKey+" drop") {
			closed.Store(true)
		}
	}

	f.tableListing = func(call string) string {
		if closed.Load() {
			for _, table := range []string{bridgeTable, routedTable} {
				if strings.Contains(call, table) {
					return closedListing(t, table, guestTap)
				}
			}

			return `{"nftables":[]}`
		}

		if d.none {
			return `{"nftables":[]}`
		}

		entries := enforcingEntries(call, mark)
		head := []string{`{"table":{"family":"x"}}`}

		if strings.Contains(call, d.in) {
			entries = slices.DeleteFunc(entries, func(e string) bool { return d.drop != "" && strings.Contains(e, d.drop) })

			if d.extra != "" {
				head = append(head, d.extra)
			}
		}

		return `{"nftables":[` + strings.Join(slices.Concat(head, entries), ",") + `]}`
	}

	return &closed
}

// foundDamages is each part of a found guest's own path taken away, with whether its job is owed its end
// for it (#1489: what it sent fell through, its list was emptied, or its port's cut-off went), and whether
// the path still holds while the marks are unknown (#1488).
var foundDamages = []foundDamage{
	{name: "whole", holdsWithoutMarks: true},
	{name: "no tables at all", none: true, ended: true},
	{name: "its table carrying flags", in: bridgeTable, extra: `{"table":{"flags":"bridge"}}`, ended: true},
	{name: "its prerouting chain emptied", in: bridgeTable, drop: `"chain":"prerouting"`, ended: true},
	{name: "its dispatch gone", in: bridgeTable, drop: `"name":"guests"`, ended: true},
	{name: "its list emptied", in: bridgeTable, drop: `"chain":"deny_` + guestKey, ended: true},
	{name: "its port's cut-off gone", in: bridgeTable, drop: `"name":"ports"`, ended: true},
	{name: "its cut-off chain emptied", in: bridgeTable, drop: `"chain":"fwd_` + guestKey, ended: true},
	{name: "the forward hook gone", in: bridgeTable, drop: `"hook":"forward"`, ended: true},
	{name: "the forward chain emptied", in: bridgeTable, drop: `{"rule":{"chain":"forward"`, ended: true},
	// ITS REFUSAL AT THE IP LAYER IS ITS OWN TOO (#1489): one gone let what it sent to the host's own
	// addresses through.
	{name: "its port no longer refused at the IP layer", in: routedTable, drop: `"name":"bridge_ports"`, ended: true},
	{name: "the IP layer's hook gone", in: routedTable, drop: `"name":"port_l3"`, ended: true},
	{name: "the IP layer's refusal emptied", in: routedTable, drop: `{"rule":{"chain":"port_l3"`, ended: true},
	{name: "the routed table carrying flags", in: routedTable, extra: `{"table":{"flags":"inet"}}`, ended: true},
	// A BASE CHAIN REWRITTEN IN PLACE, ITS COUNT KEPT: proved by its shape, so it closes a guest waiting
	// unserved; what decides a job's end counts the bridge's rules, and a rule rewritten in place is not
	// noticed there (ADR-028), while its refusal at the IP layer is judged by the drop it holds (#1489).
	{name: "its dispatch rewritten to accept", in: bridgeTable, drop: `{"rule":{"chain":"prerouting"`,
		extra: `{"rule":{"chain":"prerouting","expr":[{"accept":null}]}}`},
	{name: "the forward chain rewritten to accept", in: bridgeTable, drop: `{"rule":{"chain":"forward"`,
		extra: strings.Repeat(`{"rule":{"chain":"forward","expr":[{"accept":null}]}},`, 3) +
			`{"rule":{"chain":"forward","expr":[{"accept":null}]}}`},
	{name: "the IP layer's refusal rewritten to accept", in: routedTable, drop: `{"rule":{"chain":"port_l3"`,
		extra: `{"rule":{"chain":"port_l3","expr":[{"accept":null}]}}`, ended: true},
	// THE FORWARD CHAIN AN EARLIER RELEASE WROTE (#1486), its two verdicts and no closed ports: what a node
	// upgraded finds before it writes its base again, which holds as it held.
	{name: "the forward chain an earlier release wrote", in: bridgeTable, drop: `{"rule":{"chain":"forward"`,
		extra:             `{"rule":{"chain":"forward","expr":[{"vmap":{"key":{"meta":{"key":"iifname"}},"data":"@ports"}}]}},{"rule":{"chain":"forward","expr":[{"vmap":{"key":{"meta":{"key":"oifname"}},"data":"@ports"}}]}}`,
		holdsWithoutMarks: true},
}

// A FIRST ADOPTION THAT FAILS OWES ITS JOB ITS END JUST WHEN ITS OWN RULES HAD GONE (#1489, #1450): what it
// sent fell through to the base chain's accept (its table flagged, its prerouting chain emptied, its
// dispatch gone), its list was emptied, its port's cut-off went, or its refusal at the IP layer did
// (#1489), each judged before its drop wakes the table and takes that evidence; whole tables owe nothing.
func TestAFoundJobWhoseOwnRulesHadGoneIsOwedItsEnd(t *testing.T) {
	t.Parallel()

	const mark = uint32(0xb1e70009)

	for _, d := range foundDamages {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.denyHeld = true
			aFoundGuest(f, mark)
			closed := foundTables(t, f, mark, d)

			h := aHost(t, f)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())
			failInstalls(f)

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			if !closed.Load() {
				t.Fatal("the found job whose adoption failed was not closed")
			}

			want := []string(nil)
			if d.ended {
				want = []string{guestKey}
			}

			if got := h.Ending(); !slices.Equal(got, want) {
				t.Fatalf("Ending() = %v, want %v", got, want)
			}
		})
	}
}

// A FOUND GUEST WAITS UNSERVED WHILE THE MARKS ARE UNKNOWN ONLY ON ITS WHOLE PATH'S PROOF (#1488): each part
// of it taken away, the IP layer's refusal and the routed table's among them, closes it; its job is owed
// its end as a failed adoption's would be (TestAFoundJobWhoseOwnRulesHadGoneIsOwedItsEnd); and it is served
// at no sweep while a mark map is unread.
func TestAFoundGuestWaitsUnservedOnlyOnItsWholePathsProof(t *testing.T) {
	t.Parallel()

	const mark = uint32(0xb1e70009)

	for _, d := range foundDamages {
		t.Run(d.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			aFoundGuest(f, mark)
			foundTables(t, f, mark, d)
			refuseListing(f, "list map bridge billet_egress replies")

			h := aHost(t, f)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())

			for range 2 {
				h.Reconcile(t.Context(), map[string]bool{guestKey: true})

				if served(f) {
					t.Fatal("a found guest was served while a mark map was unread")
				}
			}

			asked(t, f, "list map bridge billet_egress replies")

			a := h.live[guestKey]
			if lost := a != nil && a.lost; lost == d.holdsWithoutMarks {
				t.Fatalf("closed %t, want %t: %+v", lost, !d.holdsWithoutMarks, a)
			}

			if d.holdsWithoutMarks && h.foundOnStart[guestKey] == nil {
				t.Fatal("a found guest whose path holds is no longer booked as found")
			}

			want := []string(nil)
			if d.ended {
				want = []string{guestKey}
			}

			if got := h.Ending(); !slices.Equal(got, want) {
				t.Fatalf("Ending() = %v, want %v", got, want)
			}
		})
	}
}

// A GUEST LOST WHILE ITS MARK WAS UNREAD IS SERVED ON THE MARK ITS RULES HOLD ONCE IT READS (#1488), its
// old connections forgotten under it, never on the mark its record names beside it.
func TestAGuestLostWhileItsMarkWasUnreadKeepsIt(t *testing.T) {
	t.Parallel()

	const kernelMark, recordMark = uint32(0xb1e7000d), uint32(0xb1e70005)

	f := newFakeNft()
	f.guests = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%q,{"jump":{"target":"job_%s"}}]]}}]}`, guestTap, guestKey)
	f.replies = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"reply_%s"}}]]}}]}`, kernelMark,
		guestKey)
	f.tableListing = func(string) string { return `{"nftables":[]}` }
	refuseListing(f, "list map bridge billet_egress replies")

	h := aHost(t, f)
	if err := h.writeFile(aGuest(), listed(t, "example.com"), recordMark); err != nil {
		t.Fatal(err)
	}

	h.Prepare(t.Context())
	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || !a.lost || validMark(a.mark) {
		t.Fatalf("the guest is not lost with no mark known while its mark's map is unread: %+v", a)
	}

	f.mu.Lock()
	f.refuse = nil
	f.mu.Unlock()

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	if a := h.live[guestKey]; a == nil || a.lost || a.mark != kernelMark {
		t.Fatalf("the guest is not served on the mark its rules hold, %#x: %+v", kernelMark, a)
	}

	if !slices.ContainsFunc(f.allScripts(), func(s string) bool {
		return strings.Contains(s, fmt.Sprintf("dns_%s udp dport 53 ct mark set %#x", guestKey, kernelMark))
	}) {
		t.Fatal("its redirect was not written on the mark its rules hold")
	}

	f.mu.Lock()
	forgotten := slices.Clone(f.forgotten)
	f.mu.Unlock()

	if !slices.Contains(forgotten, kernelMark) || slices.Contains(forgotten, recordMark) {
		t.Fatalf("connections forgotten under %#x, want its rules' mark %#x and never its record's", forgotten,
			kernelMark)
	}
}

// A GONE GUEST'S RECORD STAYS WHILE THE MARKS ARE UNKNOWN (#1488): it is all that names what the kernel may
// hold of it under a mark an unread map keeps, and once the maps read, that is taken off with it.
func TestAGoneGuestsRecordStaysWhileTheMarksAreUnknown(t *testing.T) {
	t.Parallel()

	const kernelMark = uint32(0xb1e7000d)

	f := newFakeNft()
	f.replies = fmt.Sprintf(`{"nftables":[{"map":{"elem":[[%d,{"jump":{"target":"reply_%s"}}]]}}]}`, kernelMark,
		guestKey)
	refuseListing(f, "list map bridge billet_egress replies")

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())

	deviceGone(h)
	h.Reconcile(t.Context(), map[string]bool{})

	if _, err := h.readFile(guestKey); err != nil {
		t.Fatalf("the record of a gone guest went while the map its mark is in could not be read: %v", err)
	}

	f.mu.Lock()
	f.refuse = nil
	f.mu.Unlock()

	deviceGone(h)
	h.Reconcile(t.Context(), map[string]bool{})

	if _, err := h.readFile(guestKey); err == nil {
		t.Fatal("the record of a gone guest stayed once its marks could be read")
	}

	if !slices.ContainsFunc(f.allScripts(), func(s string) bool {
		return strings.Contains(s, fmt.Sprintf("delete element bridge billet_egress replies { %#x }", kernelMark))
	}) {
		t.Fatal("what the kernel held of a gone guest under its mark was not taken off with its record")
	}
}

// served says whether f was given a guest's redirect, a mark in it, which serving it writes: the
// readiness check's dry run writes one of its own, under another key.
func served(f *fakeNft) bool {
	return slices.ContainsFunc(f.allScripts(), func(s string) bool {
		return strings.Contains(s, "add rule ip billet_egress_nat dns_"+guestKey+" udp dport 53 ct mark set")
	})
}
