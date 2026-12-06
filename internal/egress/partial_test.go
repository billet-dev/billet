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

	// THE ORDER THE TABLES ARE JUDGED IN DECIDES NOTHING: one read and gone after one unread is gone.
	unreadThenGone := heldFrom(t, map[string][]string{routedTable: whole[routedTable]})
	unreadThenGone.bridge = ruleTable{unread: unread}

	if got := unreadThenGone.enforcement(b); got != proofGone {
		t.Errorf("rules whose bridge table is unread and nat table gone read %v, want gone", got)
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
func refuseListing(f *fakeNft, what ...string) { refuseWith(f, false, what...) }

// refuseWith has f refuse every listing whose call holds one of what and, with installs, every script that
// would install a guest's served rules (failInstalls), which closedScript never writes.
func refuseWith(f *fakeNft, installs bool, what ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.refuse = func(script string, args []string) error {
		call := strings.Join(args, " ")
		if script == "" && slices.ContainsFunc(what, func(w string) bool { return strings.Contains(call, w) }) {
			return fmt.Errorf("nft %s: exit status 1: Error: Operation not permitted", call)
		}

		if installs && strings.Contains(script, "redirect to :") {
			return errors.New("Error: Could not process rule: Operation not permitted")
		}

		return nil
	}
}

// asked says whether f was asked a call holding what, so a refusal the test stages is known to have been met.
func asked(t *testing.T, f *fakeNft, what string) {
	t.Helper()

	if !slices.ContainsFunc(f.allCalls(), func(c string) bool { return strings.Contains(c, what) }) {
		t.Fatalf("nothing asked nft for %q, so its refusal proved nothing", what)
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

// A SWEEP JUDGES EACH GUEST ON THE TABLES IT RESTS ON, AND OWES AN END ONLY ON WHAT A TABLE READ PROVES
// (#1485, #1473). Its rules unwritable, a guest one table proves gone is closed whichever other could not
// be read, its job owed its end only when its own table was read and is gone; one this process closed,
// its own table unread, has its drop written again; a workspace is repaired whatever the bridge's table
// says.
func TestASweepJudgesEachGuestOnTheTablesItRestsOn(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name, gone, unread string
		ended              bool
	}{
		{"its bridge table unread, its nat table gone", natTable, bridgeTable, false},
		{"its bridge table gone, its nat table unread", bridgeTable, natTable, true},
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
				if strings.Contains(call, c.gone) {
					return `{"nftables":[]}`
				}

				return strings.Replace(anEnforcingListing(call, mark), `{"nftables":[`,
					`{"nftables":[{"table":{"family":"x"}},`, 1)
			}
			f.mu.Unlock()

			refuseWith(f, true, "list table "+c.unread)

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			asked(t, f, "list table "+c.unread)

			if n := closesWritten(f, bridgeTable, guestTap); n == 0 {
				t.Fatal("a guest one table proves gone, whose rules cannot be written, was not closed")
			}

			want := []string(nil)
			if c.ended {
				want = []string{guestKey}
			}

			if got := h.Ending(); !slices.Equal(got, want) {
				t.Fatalf("Ending() = %v, want %v", got, want)
			}
		})
	}

	t.Run("a guest this process closed, its own table unread", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		h := preparedHost(t, f)

		if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
			t.Fatal(err)
		}

		f.mu.Lock()
		f.tableListing = func(string) string { return `{"nftables":[]}` }
		f.mu.Unlock()

		failInstalls(f)
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		a := h.live[guestKey]
		if a == nil || !a.closedByUs {
			t.Fatalf("the guest was not closed by this process: %+v", a)
		}

		before := closesWritten(f, bridgeTable, guestTap)

		// ITS OTHER TABLES HOLD THEIR PARTS, so its own table alone is what cannot be told.
		f.mu.Lock()
		f.tableListing = func(call string) string { return anEnforcingListing(call, a.mark) }
		f.mu.Unlock()

		refuseWith(f, true, "list table "+bridgeTable)
		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		asked(t, f, "list table "+bridgeTable)

		if closesWritten(f, bridgeTable, guestTap) <= before {
			t.Fatal("the drop of a guest this process closed was not written again while its table could not be read")
		}
	})

	t.Run("a workspace whose table is gone, the bridge's unread", func(t *testing.T) {
		t.Parallel()

		f := newFakeNft()
		h := preparedHost(t, f)

		if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
			t.Fatal(err)
		}

		f.mu.Lock()
		f.tableListing = func(string) string { return `{"nftables":[]}` }
		f.mu.Unlock()

		refuseListing(f, "list table "+bridgeTable)

		before := len(f.allScripts())

		h.Reconcile(t.Context(), map[string]bool{guestKey: true})

		asked(t, f, "list table "+bridgeTable)

		if !slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
			return strings.Contains(s, "add rule inet billet_egress_routed deny_"+guestKey)
		}) {
			t.Fatal("a workspace whose own table is gone was not repaired while the bridge's could not be read")
		}
	})
}

// A FOUND JOB WHOSE OWN TABLE CANNOT BE READ IS NOT OWED ITS END (#1485): its adoption failing, it is
// closed, but whether its rules had gone is not known, and a guess owes no end.
func TestAFoundJobWhoseTableCannotBeReadIsNotOwedItsEnd(t *testing.T) {
	t.Parallel()

	const mark = uint32(0xb1e70009)

	f := newFakeNft()
	f.denyHeld = true
	aFoundGuest(f, mark)
	f.tableListing = func(call string) string { return anEnforcingListing(call, mark) }

	h := aHost(t, f)
	keepFile(t, h, aGuest(), listed(t, "example.com"))
	h.Prepare(t.Context())

	refuseWith(f, true, "list table "+bridgeTable)

	h.Reconcile(t.Context(), map[string]bool{guestKey: true})

	asked(t, f, "list table "+bridgeTable)

	if a := h.live[guestKey]; a == nil || !a.lost {
		t.Fatalf("a found job whose adoption failed is not closed: %+v", a)
	}

	if got := h.Ending(); len(got) != 0 {
		t.Fatalf("Ending() = %v for a job whose own table could not be read", got)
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

		// NO MAP DISPATCHES TO IT (f.guests is empty), and the tables list it closed: what the kernel
		// lists once its drop is written, which the sweep after the close reads; nothing reads them before.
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

		// ITS RULES HAD GONE AND COULD NOT COME BACK, so its job is owed its end, as #1450's always is.
		if got := h.Ending(); !slices.Equal(got, []string{guestKey}) {
			t.Fatalf("Ending() = %v for a job whose rules had gone and could not be put back", got)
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

	// A FOUND GUEST, ITS BRIDGE TABLE AS damage LEAVES IT (none, or one entry holding drop taken away, or a
	// flags entry added), THE OTHERS WHOLE: closed unless its own path is proved, its job owed its end only
	// when what it sent fell through or its list was emptied, and served on no sweep while the map is unread.
	for _, c := range []struct {
		name          string
		none          bool
		drop, extra   string
		closed, ended bool
	}{
		{name: "a found guest whose path holds"},
		{name: "a found guest with no tables", none: true, closed: true, ended: true},
		{name: "a found guest whose table carries flags", extra: `{"table":{"flags":"bridge"}}`, closed: true,
			ended: true},
		{name: "a found guest whose list was emptied", drop: `"chain":"deny_` + guestKey, closed: true, ended: true},
		{name: "a found guest whose port is no longer cut off", drop: `"name":"ports"`, closed: true},
		{name: "a found guest whose port is no longer refused at the IP layer", drop: `"name":"bridge_ports"`,
			closed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			const mark = uint32(0xb1e70009)

			f := newFakeNft()
			aFoundGuest(f, mark)
			refuseListing(f, "list map bridge billet_egress replies")

			f.tableListing = func(call string) string {
				if c.none {
					return `{"nftables":[]}`
				}

				entries := slices.DeleteFunc(enforcingEntries(call, mark), func(e string) bool {
					return c.drop != "" && strings.Contains(e, c.drop)
				})

				head := []string{`{"table":{"family":"x"}}`}
				if c.extra != "" && strings.Contains(call, bridgeTable) {
					head = append(head, c.extra)
				}

				return `{"nftables":[` + strings.Join(slices.Concat(head, entries), ",") + `]}`
			}

			h := aHost(t, f)
			keepFile(t, h, aGuest(), listed(t, "example.com"))
			h.Prepare(t.Context())

			// TWO SWEEPS, the map unread at both: a guest lost at the first is not served at the next.
			for range 2 {
				h.Reconcile(t.Context(), map[string]bool{guestKey: true})

				if served(f) {
					t.Fatal("a found guest was served while a mark map was unread")
				}
			}

			asked(t, f, "list map bridge billet_egress replies")

			a := h.live[guestKey]
			closed := a != nil && a.lost

			if closed != c.closed {
				t.Fatalf("closed %t, want %t: %+v", closed, c.closed, a)
			}

			if !c.closed && h.foundOnStart[guestKey] == nil {
				t.Fatal("a found guest whose path holds is no longer booked as found")
			}

			want := []string(nil)
			if c.ended {
				want = []string{guestKey}
			}

			if got := h.Ending(); !slices.Equal(got, want) {
				t.Fatalf("Ending() = %v, want %v", got, want)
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
