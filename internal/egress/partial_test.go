package egress

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/workspacenet"
)

// servedEntries is what nft lists of table holding b's rules served whole, each rule its own entry, with
// the base chains on their hooks: the maps and sets of b's kind that dispatch to it in that table.
func servedEntries(b binding, table string) []string {
	verdict := func(name, key, chain string) string {
		return `{"map":{"name":"` + name + `","elem":[[` + key + `,{"jump":{"target":"` + chain + `"}}]]}}`
	}

	iface, number := strconv.Quote(b.iface), strconv.FormatUint(uint64(b.mark), 10)

	var entries []string

	switch table {
	case natTable:
		entries = []string{verdict("jobs", number, "dns_"+b.key), verdict("owners", number, "own_"+b.key)}
	case b.kind.table():
		entries = []string{verdict("guests", iface, "job_"+b.key), verdict("replies", number, "reply_"+b.key)}
		if b.kind == BridgePort {
			entries = append(entries, verdict("ports", iface, "fwd_"+b.key))
		}
	case routedTable:
		entries = []string{`{"set":{"name":"bridge_ports","elem":[` + iface + `]}}`}
	}

	entries = append(entries, baseChains(table)...)

	for chain, n := range workspacenet.ScriptRules(baseScript() + attachScript(b)) {
		if name, ours := strings.CutPrefix(chain, table+" "); ours {
			for range n {
				entries = append(entries, `{"rule":{"chain":"`+name+`"}}`)
			}
		}
	}

	return entries
}

// heldFrom is the three tables parsed from entries, each a table's listing; a table entries names no
// listing for lists nothing.
func heldFrom(t *testing.T, entries map[string][]string) heldRules {
	t.Helper()

	read := func(table string) ruleTable {
		parsed, err := parseRuleTable([]byte(`{"nftables":[` + strings.Join(entries[table], ",") + `]}`))
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}

		return parsed
	}

	return heldRules{bridge: read(bridgeTable), routed: read(routedTable), nat: read(natTable)}
}

// aServedWorkspace is a listed workspace's binding on this file's fake host.
func aServedWorkspace() binding {
	return binding{
		key: guestKey, iface: "bw-3", kind: Routed, gateway: netip.MustParsePrefix("10.200.0.1/30"), mark: 0xb1e70009,
		port: 1, listed: true, local: []netip.Prefix{netip.MustParsePrefix("10.9.0.5/24")},
		refuse: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}
}

// A WORKSPACE IS JUDGED ON ITS OWN KIND'S TABLES ALONE (#1473): the bridge's base chains carry nothing of
// a routed guest's, so their loss is no reason to close a workspace whose routed and nat rules stand,
// while the loss of a routed or nat part is.
func TestAWorkspaceIsJudgedOnItsOwnKindsTablesAlone(t *testing.T) {
	t.Parallel()

	b := aServedWorkspace()
	whole := map[string][]string{routedTable: servedEntries(b, routedTable), natTable: servedEntries(b, natTable)}

	if got := heldFrom(t, whole).enforcement(b); got != proofHeld {
		t.Fatalf("a workspace whose routed and nat rules stand, with no bridge table at all, reads %v, want held", got)
	}

	for _, c := range []struct {
		name, table, part string
	}{
		{"its dispatch", routedTable, `"name":"guests"`},
		{"its own chain", routedTable, `"chain":"job_` + guestKey},
		{"the routed hook", routedTable, `"hook":"prerouting"`},
		{"its redirect", natTable, `"name":"jobs"`},
		{"the nat hook", natTable, `"type":"nat"`},
	} {
		damaged := map[string][]string{
			routedTable: slices.Clone(whole[routedTable]), natTable: slices.Clone(whole[natTable]),
		}
		damaged[c.table] = slices.DeleteFunc(damaged[c.table], func(e string) bool { return strings.Contains(e, c.part) })

		if got := heldFrom(t, damaged).enforcement(b); got != proofGone {
			t.Errorf("a workspace without %s reads %v, want gone", c.name, got)
		}
	}
}

// A TABLE THAT CANNOT BE READ PROVES NOTHING OF ITSELF, AND NOTHING OF ANOTHER (#1485): what a table that
// was read proves gone is gone, whatever another could not say; a guest whose own tables were read and
// hold is held; and one resting on a table that could not be read, none proving it gone, is
// could-not-tell, never gone and never held. What a job is owed its end by never reads an unread table as
// gone.
func TestATableThatCannotBeReadProvesNothingOfItself(t *testing.T) {
	t.Parallel()

	b := guestRules(0xb1e70009)
	whole := map[string][]string{
		bridgeTable: servedEntries(b, bridgeTable), routedTable: servedEntries(b, routedTable),
		natTable: servedEntries(b, natTable),
	}

	unread := errors.New("nft: Error: Operation not permitted")

	if got := heldFrom(t, whole).enforcement(b); got != proofHeld {
		t.Fatalf("whole rules read %v, want held", got)
	}

	natUnread := heldFrom(t, whole)
	natUnread.nat = ruleTable{unread: unread}

	if got := natUnread.enforcement(b); got != proofUnknown {
		t.Errorf("rules whose nat table could not be read read %v, want could-not-tell", got)
	}

	gone := map[string][]string{bridgeTable: nil, routedTable: whole[routedTable], natTable: whole[natTable]}
	goneAndUnread := heldFrom(t, gone)
	goneAndUnread.nat = ruleTable{unread: unread}

	if got := goneAndUnread.enforcement(b); got != proofGone {
		t.Errorf("rules whose bridge table is gone and nat table unread read %v, want gone", got)
	}

	// A WORKSPACE NEVER WAITS ON THE BRIDGE'S TABLE.
	w := aServedWorkspace()
	workspace := heldFrom(t, map[string][]string{
		routedTable: servedEntries(w, routedTable), natTable: servedEntries(w, natTable),
	})
	workspace.bridge = ruleTable{unread: unread}

	if got := workspace.enforcement(w); got != proofHeld {
		t.Errorf("a workspace whose own tables hold, the bridge's unread, reads %v, want held", got)
	}

	// A CLOSED GUEST, AS nft LISTED ONE.
	closedRoutedUnread := fixtureRules(t, nil)
	closedRoutedUnread.routed = ruleTable{unread: unread}

	if got := closedRoutedUnread.closure("k1", "tap1", BridgePort); got != proofUnknown {
		t.Errorf("a closed bridge port whose IP-layer refusal could not be read reads %v, want could-not-tell", got)
	}

	if got := closedRoutedUnread.closure("k2", "veth1", Routed); got != proofUnknown {
		t.Errorf("a closed workspace whose table could not be read reads %v, want could-not-tell", got)
	}

	closedBridgeUnread := fixtureRules(t, nil)
	closedBridgeUnread.bridge = ruleTable{unread: unread}

	if got := closedBridgeUnread.closure("k2", "veth1", Routed); got != proofHeld {
		t.Errorf("a closed workspace, the bridge's table unread, reads %v, want held", got)
	}

	// NO JOB IS OWED ITS END ON A TABLE THAT COULD NOT BE READ.
	if closedBridgeUnread.ingressOpen("k1", "tap1", BridgePort) {
		t.Error("a guest whose table could not be read reads as open")
	}

	if closedBridgeUnread.ownGone(&attached{Attachment: Attachment{Key: "k1", Interface: "tap1", Kind: BridgePort},
		closedByUs: true}) {
		t.Error("a guest this process closed, its table unread, reads as having lost its drop")
	}

	served := heldFrom(t, whole)
	served.bridge = ruleTable{unread: unread}

	if served.ownGone(&attached{Attachment: Attachment{Key: guestKey, Interface: guestTap, Kind: BridgePort},
		installed: b}) {
		t.Error("a served guest whose own table could not be read reads as having lost its rules")
	}

	gone = map[string][]string{bridgeTable: nil, routedTable: whole[routedTable], natTable: nil}
	ownGone := heldFrom(t, gone)
	ownGone.nat = ruleTable{unread: unread}

	if !ownGone.ownGone(&attached{Attachment: Attachment{Key: guestKey, Interface: guestTap, Kind: BridgePort},
		installed: b}) {
		t.Error("a served guest whose own table was read and is gone reads as whole")
	}
}

// refuseListing has f refuse every listing whose call holds one of what, as an nft that could not read a
// table or a map does, and nothing else.
func refuseListing(f *fakeNft, what ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.refuse = func(script string, args []string) error {
		call := strings.Join(args, " ")
		if script == "" && slices.ContainsFunc(what, func(w string) bool { return strings.Contains(call, w) }) {
			return fmt.Errorf("nft %s: exit status 1: Error: Operation not permitted", call)
		}

		return nil
	}
}

// A SWEEP REPAIRS WHAT ONE TABLE PROVES GONE WHILE ANOTHER CANNOT BE READ (#1485), and leaves alone a
// guest whose own tables hold, or that rests on the table it could not read.
func TestASweepRepairsWhatOneTableProvesGoneWhileAnotherCannotBeRead(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name             string
		bridge, unreadOf string
		repaired         bool
	}{
		{"its bridge table gone, the nat table unread", "", "list table ip billet_egress_nat", true},
		{"its bridge table gone, the routed table unread", "", "list table inet billet_egress_routed", true},
		{"its tables whole, the nat table unread", "whole", "list table ip billet_egress_nat", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := preparedHost(t, f)

			if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
				t.Fatal(err)
			}

			mark := h.live[guestKey].mark

			f.mu.Lock()
			f.tableListing = func(call string) string {
				if strings.Contains(call, "bridge billet_egress") && c.bridge == "" {
					return `{"nftables":[]}`
				}

				return anEnforcingListing(call, mark)
			}
			f.mu.Unlock()

			refuseListing(f, c.unreadOf)

			before := len(f.allScripts())

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			after := f.allScripts()[before:]
			repaired := slices.ContainsFunc(after, func(s string) bool {
				return strings.Contains(s, "add rule bridge billet_egress deny_"+guestKey)
			})

			if repaired != c.repaired {
				t.Fatalf("repaired %t, want %t; scripts:\n%s", repaired, c.repaired, strings.Join(after, "\n"))
			}

			if !c.repaired && len(after) != 0 {
				t.Fatalf("a guest whose own tables hold had something written:\n%s", strings.Join(after, "\n"))
			}

			if a := h.live[guestKey]; a == nil || a.lost || a.closing {
				t.Fatalf("the guest is not served as it was: %+v", a)
			}
		})
	}
}

// A MARK MAP THAT CANNOT BE READ STOPS ONLY WHAT NEEDS THE MARKS (#1488): the dispatch is read and booked
// whatever the mark maps say, so a running listed guest whose rules something removed is closed, which
// needs no mark, rather than left open until every map reads; no mark is handed out while one is
// unread, so nothing is served or restored on a mark another guest's rules may hold; a found guest
// whose own path is proved in force waits as it is, and one not proved is closed. Once the maps read,
// what was closed is served again.
func TestAMarkMapThatCannotBeReadStopsOnlyWhatNeedsTheMarks(t *testing.T) {
	t.Parallel()

	// SERVED IS ITS REDIRECT WRITTEN, a mark in it: the readiness check's dry run writes one of its own.
	served := func(f *fakeNft) bool {
		return slices.ContainsFunc(f.allScripts(), func(s string) bool {
			return strings.Contains(s, "add rule ip billet_egress_nat dns_"+guestKey+" udp dport 53 ct mark set")
		})
	}

	t.Run("rules gone, a record that reads", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		refuseListing(f, "list map ip billet_egress_nat owners")
		closedTables(t, f, guestTap)

		// ITS RECORD NAMES A MARK, which no read map says is free: a restore must not take it on the
		// record's word.
		h := aHost(t, f)
		if err := h.writeFile(aGuest(), listed(t, "example.com"), 0xb1e70005); err != nil {
			t.Fatal(err)
		}

		h.Prepare(t.Context())

		if err := h.Ready(); err == nil || !strings.Contains(err.Error(), "which marks") {
			t.Fatalf("a host whose mark maps could not be read is ready: %v", err)
		}

		if _, err := h.allocMark(); !errors.Is(err, errMarksUnknown) {
			t.Fatalf("a mark was handed out while a map that keys on one is unread: %v", err)
		}

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if a := h.live[guestKey]; a == nil || !a.lost {
			t.Fatalf("a running listed guest whose rules are gone is not closed while a mark map is unread: %+v", a)
		}

		if n := closesWritten(f, bridgeTable, guestTap); n == 0 {
			t.Fatal("its drop was not written")
		}

		if served(f) {
			t.Fatal("a guest was served on a mark chosen while a mark map was unread")
		}

		// THE MAPS READ AGAIN: it is served.
		f.mu.Lock()
		f.refuse = nil
		f.mu.Unlock()

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if a := h.live[guestKey]; a == nil || a.lost || a.fwd == nil {
			t.Fatalf("a closed guest is not served once its marks can be read: %+v", a)
		}
	})

	for _, c := range []struct {
		name   string
		holds  bool
		closed bool
	}{
		{"a found guest whose path holds", true, false},
		{"a found guest whose path is not proved", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			const mark = uint32(0xb1e70009)

			f := newFakeNft()
			aFoundGuest(f, mark)
			refuseListing(f, "list map bridge billet_egress replies")

			f.tableListing = func(call string) string {
				if c.holds {
					return strings.Replace(anEnforcingListing(call, mark), `{"nftables":[`,
						`{"nftables":[{"table":{"family":"x"}},`, 1)
				}

				return `{"nftables":[]}`
			}

			h := aHost(t, f)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			if served(f) {
				t.Fatal("a found guest was served while a mark map was unread")
			}

			a := h.live[guestKey]
			closed := a != nil && a.lost

			if closed != c.closed {
				t.Fatalf("closed %t, want %t: %+v", closed, c.closed, a)
			}

			if !c.closed && h.foundOnStart[guestKey] == nil {
				t.Fatal("a found guest whose path holds is no longer booked as found")
			}
		})
	}
}

// A FIRST ADOPTION THAT FAILS ON A TABLE WITH FLAGS, OR ON A HOOKED PREROUTING CHAIN EMPTIED, OWES ITS
// JOB ITS END (#1489): what such a job sent fell through to the base chain's accept, and its drop, whose
// transaction writes the base chains again and wakes the table (TestRealEgressWakesADormantTable), must
// not take the evidence of that with it. The fake lists the closed tables once the drop is written, as
// the kernel would, so only the judgement before it can owe the end.
func TestAFoundJobWhoseTableRanNothingIsOwedItsEnd(t *testing.T) {
	t.Parallel()

	const mark = uint32(0xb1e70009)

	ending := func(t *testing.T, damage func(listing string) string) []string {
		t.Helper()

		var closed atomic.Bool

		f := newFakeNft()
		f.denyHeld = true
		aFoundGuest(f, mark)
		f.onScript = func(script string) {
			if strings.Contains(script, "add rule bridge billet_egress job_"+guestKey+" drop") {
				closed.Store(true)
			}
		}
		f.tableListing = func(call string) string {
			if closed.Load() {
				for _, table := range []string{bridgeTable, routedTable} {
					if strings.Contains(call, table) {
						return closedListing(t, table, guestKey, guestTap)
					}
				}

				return `{"nftables":[]}`
			}

			listing := strings.Replace(anEnforcingListing(call, mark), `{"nftables":[`,
				`{"nftables":[{"table":{"family":"x"}},`, 1)
			if strings.Contains(call, bridgeTable) {
				listing = damage(listing)
			}

			return listing
		}

		h := aHost(t, f)
		keepFile(t, h, aGuest(), listed(t, "example.com"))
		h.Prepare(t.Context())
		failInstalls(f)

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		if !closed.Load() {
			t.Fatal("the found job was not closed")
		}

		return h.Ending()
	}

	for _, c := range []struct {
		name   string
		damage func(listing string) string
	}{
		{"a table with flags", func(listing string) string {
			return strings.Replace(listing, `{"nftables":[`, `{"nftables":[{"table":{"flags":"bridge"}},`, 1)
		}},
		{"its prerouting chain emptied", func(listing string) string {
			return strings.ReplaceAll(strings.ReplaceAll(listing, `{"rule":{"chain":"prerouting"}},`, ""),
				`,{"rule":{"chain":"prerouting"}}`, "")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			if got := ending(t, c.damage); !slices.Equal(got, []string{guestKey}) {
				t.Fatalf("Ending() = %v for a job whose table ran nothing", got)
			}
		})
	}

	t.Run("the control: tables whole", func(t *testing.T) {
		t.Parallel()

		if got := ending(t, func(listing string) string { return listing }); len(got) != 0 {
			t.Fatalf("Ending() = %v for a job whose tables were whole", got)
		}
	})
}
