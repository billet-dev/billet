package egress

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A CLOSED PORT IS CUT OFF AHEAD OF EVERY PORT'S VERDICT (#1486): the bridge's forward chain drops a name in
// closed_ports both ways before either vmap, and a close puts the port's name there, leaving any list's own
// fwd_<key> chain as it is, so a cut-off that commits beside a refused drop takes nothing of the job's own path.
func TestAClosedPortIsCutOffAheadOfEveryPortsVerdict(t *testing.T) {
	t.Parallel()

	base := baseBridge()
	at := func(rule string) int {
		i := strings.Index(base, rule)
		if i < 0 {
			t.Fatalf("the bridge's base holds no %q:\n%s", rule, base)
		}

		return i
	}

	closedIn, closedOut := at("forward iifname @closed_ports drop"), at("forward oifname @closed_ports drop")
	if portsIn := at("forward iifname vmap @ports"); closedIn > portsIn || closedOut > portsIn {
		t.Fatalf("a closed port is matched after the ports' verdicts:\n%s", base)
	}

	parts := closedParts(guestKey, guestTap, BridgePort)
	if len(parts) != 2 {
		t.Fatalf("a bridge port's close is %d transactions, want the drop and the cut-off", len(parts))
	}

	cut := parts[1]
	if !strings.Contains(cut, `add element bridge billet_egress closed_ports { "`+guestTap+`" }`) ||
		strings.Contains(cut, "fwd_"+guestKey) || strings.Contains(parts[0], "fwd_"+guestKey) {
		t.Fatalf("a close's cut-off is not the port's name in closed_ports alone:\n%s", cut)
	}
}

// withSet is a listing with a set of name holding elems added to the table call lists, as nft lists one.
func withSet(listing func(string) string, table, name string, elems ...string) func(string) string {
	return func(call string) string {
		out := listing(call)
		if !strings.Contains(call, table) {
			return out
		}

		raw, err := json.Marshal(elems)
		if err != nil {
			panic(err)
		}

		set := `{"set":{"name":"` + name + `","elem":` + string(raw) + `}}`

		return strings.Replace(out, `{"nftables":[`, `{"nftables":[`+set+`,`, 1)
	}
}

// deleted says whether any script f was given since its first before deletes elem from set.
func deleted(f *fakeNft, before int, table, set, elem string) bool {
	return slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
		return strings.Contains(s, "delete element "+table+" "+set+` { "`+elem+`" }`)
	})
}

// A SERVED BRIDGE PORT IS TAKEN OUT OF closed_ports AT THE SWEEP (#1486): a close of its own before it was
// served again, or a removal that stopped partway, left its name there, which cuts it off more than its
// rules do. ONE THIS PROCESS CLOSED KEEPS IT, its cut-off just written, and a name the set does not hold is
// asked nothing.
func TestAServedPortIsTakenOutOfClosedPorts(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name   string
		closed bool
		inSet  bool
		taken  bool
	}{
		{"served, its name in the set", false, true, true},
		{"closed by this process", true, true, false},
		{"served, its name not in the set", false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := preparedHost(t, f)

			if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
				t.Fatal(err)
			}

			a := h.live[guestKey]
			if c.closed {
				h.closeLive(t.Context(), a, errors.New("its networks cannot be read"), false)
			}

			elems := []string{"bt-99"}
			if c.inSet {
				elems = append(elems, guestTap)
			}

			f.mu.Lock()
			f.tableListing = withSet(func(call string) string { return anEnforcingListing(call, a.mark) }, bridgeTable,
				"closed_ports", elems...)
			f.mu.Unlock()

			before := len(f.allScripts())
			h.verify(t.Context())

			if got := deleted(f, before, bridgeTable, "closed_ports", guestTap); got != c.taken {
				t.Fatalf("its name was taken out of closed_ports: %t, want %t", got, c.taken)
			}
		})
	}

	// A BRIDGE TABLE THAT COULD NOT BE READ says nothing of the set, whatever it lists.
	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	before := len(f.allScripts())
	h.reopenPort(t.Context(), h.live[guestKey], heldRules{bridge: ruleTable{unread: errors.New("nft: busy"),
		sets: map[string][]string{"closed_ports": {`"` + guestTap + `"`}}}})

	if deleted(f, before, bridgeTable, "closed_ports", guestTap) {
		t.Fatal("a name was taken out of closed_ports on a table that could not be read")
	}
}

// A SERVED WORKSPACE IS TAKEN OUT OF bridge_ports AT THE SWEEP (#1489): a close on its name as a bridge port
// whose removal at its adoption was refused would otherwise drop everything it sends, with nothing to retry
// it.
func TestAServedWorkspaceIsTakenOutOfBridgePorts(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aWorkspace(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	local, err := h.networks()
	if err != nil {
		t.Fatal(err)
	}

	a := h.live[guestKey]
	listing := workspaceListing(a.binding(local))

	for _, c := range []struct {
		name  string
		elems []string
		close bool
		taken bool
	}{
		{"its name in the set", []string{"bt-99", "bw-7"}, false, true},
		{"its name not in the set", []string{"bt-99"}, false, false},
		// CLOSED BY THIS PROCESS AND NOT WRITTEN AGAIN: a sweep that can write a workspace's rules puts them back
		// over its drop and then serves it, so this one's rewrite is refused.
		{"closed by this process, its rules refused", []string{"bw-7"}, true, false},
	} {
		if c.close {
			h.closeLive(t.Context(), a, errors.New("its networks cannot be read"), false)
			failInstalls(f)
		}

		f.mu.Lock()
		f.tableListing = withSet(listing, routedTable, "bridge_ports", c.elems...)
		f.mu.Unlock()

		before := len(f.allScripts())
		h.verify(t.Context())

		if got := deleted(f, before, routedTable, "bridge_ports", "bw-7"); got != c.taken {
			t.Fatalf("%s: its name was taken out of bridge_ports: %t, want %t", c.name, got, c.taken)
		}
	}
}

// AN ATTACH TAKES ITS NAME OUT OF closed_ports (#1486), an open guest's as a list's, where a removal that
// stopped partway, or one whose name another guest's element held, left it: no sweep reopens an open
// guest. A set without its name is asked nothing.
func TestAnAttachTakesItsNameOutOfClosedPorts(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name   string
		policy func(t *testing.T) *Policy
		set    string
		taken  bool
	}{
		{"an open guest, its name left there", func(*testing.T) *Policy { return Observe() }, guestTap, true},
		{"a list, its name left there", func(t *testing.T) *Policy {
			t.Helper()

			return listed(t, "example.com")
		}, guestTap, true},
		{"a set without its name", func(*testing.T) *Policy { return Observe() }, "bt-99", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.closedPorts = `{"nftables":[{"set":{"elem":["` + c.set + `"]}}]}`
			h := preparedHost(t, f)

			before := len(f.allScripts())

			if err := h.Attach(t.Context(), aGuest(), c.policy(t)); err != nil {
				t.Fatal(err)
			}

			if got := deleted(f, before, bridgeTable, "closed_ports", guestTap); got != c.taken {
				t.Fatalf("its name was taken out of closed_ports: %t, want %t", got, c.taken)
			}
		})
	}
}

// A FOUND JOB AN EARLIER PROCESS CLOSED IS OWED ITS END WHEN ITS REFUSAL AT THE IP LAYER WENT (#1489): its drop
// standing, what it sent to the host's own addresses went through; with that refusal whole, nothing is owed.
func TestAFoundClosedJobsEndCountsItsIPLayer(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	renamed := func(_ string, entries []map[string]any) []map[string]any {
		out := slices.Clone(entries)
		for i, e := range out {
			if s, ok := e["set"].(map[string]any); ok && s["name"] == "bridge_ports" {
				named := map[string]any{}
				for k, v := range s {
					named[k] = v
				}

				named["elem"] = []any{"bt-99"}
				out[i] = map[string]any{"set": named}
			}
		}

		return out
	}

	if h.recordedPathGone(fixtureRules(t, nil), "k1", "tap1") {
		t.Fatal("a closed job whose drop and refusal at the IP layer both stand was taken for gone")
	}

	if !h.recordedPathGone(fixtureRules(t, renamed), "k1", "tap1") {
		t.Fatal("a closed job no longer refused at the IP layer was not taken for gone")
	}
}

// A REMOVAL TAKES ITS PORT OUT OF closed_ports (#1486), and only one the set holds and no other guest's
// rules hold; a set that cannot be listed removes nothing, could-not-tell.
func TestARemovalTakesItsPortOutOfClosedPorts(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name    string
		set     string
		other   bool
		refused bool
		deleted bool
	}{
		{"its own", guestTap, false, false, true},
		{"a set without its name", "bt-99", false, false, false},
		{"another guest's dispatch on its name", guestTap, true, false, false},
		{"a set that cannot be listed", guestTap, false, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := preparedHost(t, f)

			if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
				t.Fatal(err)
			}

			f.mu.Lock()
			f.closedPorts = `{"nftables":[{"set":{"elem":["` + c.set + `"]}}]}`
			if c.other {
				f.guests = guestsMap(guestTap, "job_billet-fedcba9876543210")
			}
			f.mu.Unlock()

			if c.refused {
				refuseListing(f, "list set bridge billet_egress closed_ports")
			}

			before := len(f.allScripts())
			h.Detach(t.Context(), guestKey)

			if got := deleted(f, before, bridgeTable, "closed_ports", guestTap); got != c.deleted {
				t.Fatalf("its name was taken out of closed_ports: %t, want %t", got, c.deleted)
			}

			// THE REMOVAL RAN, or, its set unread, removed nothing at all.
			ran := slices.ContainsFunc(f.allScripts()[before:], func(s string) bool {
				return strings.Contains(s, "delete chain bridge billet_egress job_"+guestKey)
			})
			if ran == c.refused {
				t.Fatalf("its rules were removed: %t, want %t", ran, !c.refused)
			}
		})
	}
}

// A BRIDGE PORT NO LONGER REFUSED AT THE IP LAYER IS PROVED OPEN THERE (#1489), and only on a routed table read:
// its port in bridge_ports and port_l3 dropping that set are what refuse it, and a table that could not be read
// is not open. A guest this process closed whose refusal there went is owed its end with its drop standing.
func TestABridgePortNoLongerRefusedAtTheIPLayerIsProvedOpen(t *testing.T) {
	t.Parallel()

	routedOnly := func(edit func([]map[string]any) []map[string]any) func(string, []map[string]any) []map[string]any {
		return func(table string, entries []map[string]any) []map[string]any {
			if table != routedTable {
				return entries
			}

			return edit(slices.Clone(entries))
		}
	}
	dropSet := routedOnly(func(entries []map[string]any) []map[string]any {
		for i, e := range entries {
			if s, ok := e["set"].(map[string]any); ok && s["name"] == "bridge_ports" {
				named := map[string]any{}
				for k, v := range s {
					named[k] = v
				}

				named["elem"] = []any{"bt-99"}
				entries[i] = map[string]any{"set": named}
			}
		}

		return entries
	})
	flagged := routedOnly(func(entries []map[string]any) []map[string]any {
		for i, e := range entries {
			if tbl, ok := e["table"].(map[string]any); ok {
				with := map[string]any{"flags": "inet"}
				for k, v := range tbl {
					with[k] = v
				}

				entries[i] = map[string]any{"table": with}
			}
		}

		return entries
	})
	undeclared := routedOnly(func(entries []map[string]any) []map[string]any {
		return slices.DeleteFunc(entries, func(e map[string]any) bool { return e["table"] != nil })
	})
	unhooked := routedOnly(func(entries []map[string]any) []map[string]any {
		return slices.DeleteFunc(entries, func(e map[string]any) bool {
			c, ok := e["chain"].(map[string]any)

			return ok && c["name"] == "port_l3"
		})
	})
	besideTheDrop := routedOnly(func(entries []map[string]any) []map[string]any {
		var extra map[string]any
		if err := json.Unmarshal([]byte(`{"rule":{"chain":"port_l3","expr":[{"counter":null}]}}`), &extra); err != nil {
			t.Fatal(err)
		}

		return append(entries, extra)
	})
	dropRule := func(_ string, entries []map[string]any) []map[string]any {
		return slices.DeleteFunc(slices.Clone(entries), func(e map[string]any) bool { return ruleChain(e) == "port_l3" })
	}

	closed := &attached{Attachment: Attachment{Key: "k1", Interface: "tap1", Kind: BridgePort}, closedByUs: true}

	for _, c := range []struct {
		name string
		edit func(string, []map[string]any) []map[string]any
		open bool
	}{
		{"whole", nil, false},
		{"its port out of bridge_ports", dropSet, true},
		{"port_l3 emptied", dropRule, true},
		{"the routed table flagged", flagged, true},
		{"the routed table not there", undeclared, true},
		{"port_l3 off its hook", unhooked, true},
		// THE DROP STANDING BESIDE SOMETHING ELSE is no drop's absence.
		{"a rule beside the drop", besideTheDrop, false},
		// THE SET NAMED, AND ACCEPTED: no drop.
		{"the set accepted", routedOnly(func(entries []map[string]any) []map[string]any {
			out := slices.DeleteFunc(entries, func(e map[string]any) bool { return ruleChain(e) == "port_l3" })

			var accept map[string]any
			if err := json.Unmarshal([]byte(`{"rule":{"chain":"port_l3","expr":[{"match":{"op":"==","left":`+
				`{"meta":{"key":"iifname"}},"right":"@bridge_ports"}},{"accept":null}]}}`), &accept); err != nil {
				t.Fatal(err)
			}

			return append(out, accept)
		}), true},
	} {
		held := fixtureRules(t, c.edit)

		if got := held.portL3Open("tap1"); got != c.open {
			t.Errorf("%s: open at the IP layer %t, want %t", c.name, got, c.open)
		}

		if got := held.ownGone(closed); got != c.open {
			t.Errorf("%s: a closed guest's own rules gone %t, want %t", c.name, got, c.open)
		}
	}

	unread := fixtureRules(t, dropSet)
	unread.routed.unread = errors.New("nft: busy")

	if unread.portL3Open("tap1") {
		t.Error("a routed table that could not be read was taken for open")
	}
}

// A LOST JOB NO LONGER REFUSED AT THE IP LAYER IS OWED ITS END (#1489): its drop standing, what it sent to the
// host's own addresses went through meanwhile; while its refusal there holds, nothing is owed.
func TestALostJobNoLongerRefusedAtTheIPLayerIsOwedItsEnd(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name  string
		owed  bool
		whole bool
		// unproved has its bridge table prove the close no longer (its cut-off gone), its own path whole:
		// the case that reaches the end decision with the IP layer's refusal standing.
		unproved bool
	}{
		{"its refusal there gone", true, false, false},
		{"its refusal there whole", false, true, false},
		{"its close unproved, its refusal there whole", false, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			h := preparedHost(t, f)

			if err := h.writeFile(aGuest(), listed(t, "example.com"), 0xb1e70005); err != nil {
				t.Fatal(err)
			}

			failInstalls(f)
			closedTables(t, f, guestTap)

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			a := h.live[guestKey]
			if a == nil || !a.lost {
				t.Fatalf("the guest is not lost: %+v", a)
			}

			// NOTHING OWED YET, as a guest lost on a record that could not be read is.
			h.mu.Lock()
			a.ending, a.endKept = false, false
			h.mu.Unlock()

			if err := os.Remove(filepath.Join(h.stateDir, guestKey+endSuffix)); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			bridge := closedListing(t, bridgeTable, guestKey, guestTap)
			routed := closedListing(t, routedTable, guestKey, guestTap)

			if c.unproved {
				bridge = withoutClosedPorts(t, bridge)
			}

			if !c.whole {
				routed = strings.ReplaceAll(routed, `"`+guestTap+`"`, `"bt-99"`)
				if !strings.Contains(routed, `"bt-99"`) {
					t.Fatalf("the routed fixture holds no %s to take out of bridge_ports:\n%s", guestTap, routed)
				}
			}

			f.mu.Lock()
			// ITS DISPATCH AS THE TABLES LIST IT, which the map's own listing says too.
			f.guests = guestsMap(guestTap, "job_"+guestKey)
			f.tableListing = func(call string) string {
				switch {
				case strings.Contains(call, bridgeTable):
					return bridge
				case strings.Contains(call, routedTable):
					return routed
				}

				return `{"nftables":[]}`
			}
			f.mu.Unlock()

			h.Reconcile(t.Context(), map[string]bool{guestKey: true})

			if got := slices.Contains(h.Ending(), guestKey); got != c.owed {
				t.Fatalf("its job owed its end: %t, want %t", got, c.owed)
			}
		})
	}
}

// withoutClosedPorts is a bridge table's listing without its closed_ports set: a cut-off gone.
func withoutClosedPorts(t *testing.T, listing string) string {
	t.Helper()

	var doc struct {
		Nftables []map[string]any `json:"nftables"`
	}
	if err := json.Unmarshal([]byte(listing), &doc); err != nil {
		t.Fatal(err)
	}

	kept := slices.DeleteFunc(doc.Nftables, func(e map[string]any) bool {
		s, ok := e["set"].(map[string]any)

		return ok && s["name"] == "closed_ports"
	})
	if len(kept) == len(doc.Nftables) {
		t.Fatal("the bridge's listing holds no closed_ports set to take away")
	}

	out, err := json.Marshal(map[string]any{"nftables": kept})
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

// A LOST GUEST'S RECORD THAT READS NOW NAMES WHAT IT IS (#1489): one lost on a record that could not be read,
// closed where its inventory named, takes the target its record names and is no longer of unknown policy, so
// its end is judged on it from then on.
func TestALostGuestsRecordThatReadsNowNamesWhatItIs(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(h.stateDir, guestKey+recordSuffix), []byte("not a record"), 0o600); err != nil {
		t.Fatal(err)
	}

	closedTables(t, f, guestTap)

	named := map[string]Running{guestKey: {Interface: guestTap, Kind: BridgePort}}
	h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true}, named)

	if a := h.live[guestKey]; a == nil || !a.lost || !a.unknown {
		t.Fatalf("the guest is not lost of unknown policy: %+v", a)
	}

	// ITS RECORD READS NOW, its adoption refused.
	if err := os.Remove(filepath.Join(h.stateDir, guestKey+recordSuffix)); err != nil {
		t.Fatal(err)
	}

	if err := h.writeFile(aGuest(), listed(t, "example.com"), 0xb1e70005); err != nil {
		t.Fatal(err)
	}

	failInstalls(f)
	h.ReconcileNamed(t.Context(), map[string]bool{guestKey: true}, named)

	a := h.live[guestKey]
	if a == nil || !a.lost || a.unknown || a.recorded == nil || *a.recorded != (closeTarget{guestTap, BridgePort}) {
		t.Fatalf("a lost guest whose record reads now = %+v, want lost on its record's target, policy known", a)
	}
}

// A REPLY MARK THE OTHER TABLE'S PASS TOOK IS FREED BY THE LAST (#1489): that pass deletes the element that
// named it, so the last pass's read never sees it, and it would stay reserved for good.
func TestAReplyMarkTheOtherTablesPassTookIsFreed(t *testing.T) {
	t.Parallel()

	const second = uint32(0xb1e70077)

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	h.live[guestKey].dispatches = []closeTarget{{guestTap, Routed}}
	h.slots[second] = struct{}{}
	h.mu.Unlock()

	f.mu.Lock()
	f.routedReplies = `{"nftables":[{"map":{"elem":[[` + strconv.FormatUint(uint64(second), 10) +
		`,{"jump":{"target":"reply_` + guestKey + `"}}]]}}]}`
	// THE KERNEL'S ELEMENT GOES WITH ITS DELETE, as the other table's pass takes it (the fake's lock is held).
	f.onScript = func(script string) {
		if strings.Contains(script, "delete element inet billet_egress_routed replies") {
			f.routedReplies = anEmptyMap
		}
	}
	f.mu.Unlock()

	h.Detach(t.Context(), guestKey)

	if !slices.ContainsFunc(f.allScripts(), func(s string) bool {
		return strings.Contains(s, fmt.Sprintf("delete element inet billet_egress_routed replies { %#x }", second))
	}) {
		t.Fatal("the other table's pass did not take the reply element")
	}

	h.mu.Lock()
	_, reserved := h.slots[second]
	h.mu.Unlock()

	if reserved {
		t.Fatal("a reply mark the other table's pass took stayed reserved")
	}
}

// AN END OWED IS NOT KEPT UNTIL ITS FILE IS (#1489): one kept before and written again is not kept while the
// replacement's install fails, so a sweep writes it again.
func TestAnEndOwedIsNotKeptUntilItsFileIs(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	if err := os.MkdirAll(h.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	a := &attached{Attachment: Attachment{Key: guestKey}, endKept: true}
	h.files.SyncDir = func(string) error { return errors.New("the disk is full") }

	h.oweEnd(a)

	if !a.ending || a.endKept {
		t.Fatalf("an end whose file could not be installed: ending %t, kept %t", a.ending, a.endKept)
	}
}
