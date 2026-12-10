package egress

import (
	"strings"
	"testing"
)

// As nft 1.0.9 lists the host role's guard from its defaults (measured on billet-testenv,
// 2026-12-10): the internal ranges' set, and the forward chain's drop of a bridge guest's packets
// to them.
const (
	guestIfaces = `{"set":{"family":"inet","name":"guest_ifaces","table":"billet_guard","type":"ifname",` +
		`"handle":3,"elem":["billet0","billet1"]}}`
	internalSet = `{"set":{"family":"inet","name":"internal_v4","table":"billet_guard","type":"ipv4_addr",` +
		`"handle":4,"flags":["interval"],"elem":[{"prefix":{"addr":"10.0.0.0","len":8}},` +
		`{"prefix":{"addr":"100.64.0.0","len":10}},{"prefix":{"addr":"169.254.0.0","len":16}},` +
		`{"prefix":{"addr":"172.16.0.0","len":12}},{"prefix":{"addr":"192.168.0.0","len":16}}]}}`
	internalDrop = `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","handle":14,` +
		`"comment":"billet guest -> internal v4","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"@guest_ifaces"}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@internal_v4"}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
)

// A BRIDGE GUEST IS PROVED KEPT OFF EVERY RANGE A FORK IS REFUSED (#1751) only by the guard's
// whole drop, hooked, in a table not switched off, matching the guests of the tier's bridge, and its
// set covering each of them, read whole: a bridge the guard does not name, a set the operator
// narrowed, one split into pieces that still cover, a drop narrowed or gone, and a table that
// cannot be read are each judged.
func TestABridgeGuestIsProvedKeptOffWhatAForkIsRefused(t *testing.T) {
	t.Parallel()

	narrowedDrop := strings.Replace(internalDrop, `{"counter"`, `{"match":{"op":"==","left":{"payload":`+
		`{"protocol":"tcp","field":"dport"}},"right":80}},{"counter"`, 1)

	// EACH ONE NARROWING OF THE DROP, read as a match billet's whole drop holds none of.
	internalMatch := `{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@internal_v4"}},`
	narrowing := func(extra string) string {
		return guardTableOf(guestIfaces, internalSet, strings.Replace(internalDrop, `{"counter"`, extra+`,{"counter"`, 1))
	}
	instead := func(match string) string {
		return guardTableOf(guestIfaces, internalSet, strings.Replace(internalDrop, internalMatch, match+`,`, 1))
	}

	for name, tc := range map[string]struct {
		listing string
		bridge  string
		says    string
	}{
		"a bridge the guard does not name": {listing: guardTableOf(guestIfaces, internalSet, internalDrop),
			bridge: "billet7", says: "does not name"},
		"no guest interfaces": {listing: guardTableOf(internalSet, internalDrop), says: "does not name"},
		"a drop only for established flows": {listing: guardTableOf(guestIfaces, internalSet,
			strings.Replace(internalDrop, `{"counter"`, `{"match":{"op":"in","left":{"ct":{"key":"state"}},`+
				`"right":"new"}},{"counter"`, 1)), says: "holds no whole drop"},
		"a drop for one outgoing interface": {listing: guardTableOf(guestIfaces, internalSet,
			strings.Replace(internalDrop, `{"counter"`, `{"match":{"op":"==","left":{"meta":{"key":"oifname"}},`+
				`"right":"eth0"}},{"counter"`, 1)), says: "holds no whole drop"},
		"the role's defaults": {listing: guardTableOf(guestIfaces, internalSet, internalDrop)},
		"a set in pieces that cover": {listing: guardTableOf(guestIfaces, strings.Replace(internalSet,
			`{"prefix":{"addr":"10.0.0.0","len":8}}`,
			`{"prefix":{"addr":"10.0.0.0","len":9}},{"range":["10.128.0.0","10.255.255.255"]}`, 1), internalDrop)},
		"a set the operator narrowed": {listing: guardTableOf(guestIfaces, strings.Replace(internalSet,
			`{"prefix":{"addr":"10.0.0.0","len":8}},`, `{"prefix":{"addr":"10.0.0.0","len":9}},`, 1), internalDrop),
			says: "part of 10.0.0.0/8"},
		"no set": {listing: guardTableOf(guestIfaces, internalDrop), says: "no set internal_v4"},
		"a set billet cannot read": {listing: guardTableOf(guestIfaces, strings.Replace(internalSet,
			`{"prefix":{"addr":"10.0.0.0","len":8}}`, `{"prefix":{"addr":"fc00::","len":7}}`, 1), internalDrop),
			says: "internal ranges could not be read"},
		"no drop": {listing: guardTableOf(guestIfaces, internalSet), says: "holds no whole drop"},
		"a drop of no set": {listing: guardTableOf(guestIfaces, internalSet, strings.Replace(internalDrop,
			`{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"daddr"}},"right":"@internal_v4"}},`, "", 1)),
			says: "holds no whole drop"},
		"a drop narrowed": {listing: guardTableOf(guestIfaces, internalSet, narrowedDrop), says: "holds no whole drop"},
		"a drop of another": {listing: guardTableOf(guestIfaces, internalSet,
			strings.Replace(internalDrop, "internal v4", "other", 1)),
			says: "holds no whole drop"},
		"an accept": {listing: guardTableOf(guestIfaces, internalSet, strings.Replace(internalDrop, `{"drop":null}`,
			`{"accept":null}`, 1)), says: "holds no whole drop"},
		"a forward chain on no hook": {listing: guardListing(guardTableEntry, inputChain, guestIfaces, internalSet,
			internalDrop),
			says: "no chain forward"},
		"a table switched off": {listing: guardListing(`{"table":{"family":"inet","name":"billet_guard",`+
			`"handle":3,"flags":["billet_guard"]}}`, forwardChain+`,`+inputChain, guestIfaces, internalSet, internalDrop),
			says: "carries flags"},
		"no table": {listing: "-", says: "could not read"},
		"a drop exempting the storage mark": {listing: narrowing(`{"match":{"op":"!=","left":{"meta":{"key":"mark"}},` +
			`"right":2984771584}}`), says: "holds no whole drop"},
		"a drop of the storage network instead": {listing: instead(`{"match":{"op":"==","left":{"payload":` +
			`{"protocol":"ip","field":"daddr"}},"right":"@storage_v4"}}`), says: "holds no whole drop"},
		"a drop of the IPv6 ranges instead": {listing: instead(`{"match":{"op":"==","left":{"payload":` +
			`{"protocol":"ip6","field":"daddr"}},"right":"@internal_v4"}}`), says: "holds no whole drop"},
		"a drop for the workspaces' veths alone": {listing: guardTableOf(guestIfaces, internalSet,
			strings.Replace(internalDrop, `"right":"@guest_ifaces"`, `"right":"bw-*"`, 1)), says: "holds no whole drop"},
		"a drop for Ceph's ports alone": {listing: narrowing(`{"match":{"op":"==","left":{"payload":` +
			`{"protocol":"tcp","field":"dport"}},"right":{"set":[3300,6789,{"range":[6800,7568]}]}}}`),
			says: "holds no whole drop"},
		"a drop sparing an address": {listing: narrowing(`{"match":{"op":"!=","left":{"payload":` +
			`{"protocol":"ip","field":"daddr"}},"right":"10.9.9.9"}}`), says: "holds no whole drop"},
		"a set without the last range": {listing: guardTableOf(guestIfaces, strings.Replace(internalSet,
			`,{"prefix":{"addr":"192.168.0.0","len":16}}`, "", 1), internalDrop), says: "part of 192.168.0.0/16"},
		"guest interfaces billet cannot read": {listing: guardTableOf(strings.Replace(guestIfaces, `"billet0"`,
			`{"concat":["billet0"]}`, 1), internalSet, internalDrop), says: "guest interfaces could not be read"},
		"no bridge named": {listing: guardTableOf(guestIfaces, internalSet, internalDrop), bridge: "-",
			says: "does not name"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.guardTable = tc.listing

			bridge := "billet1"

			switch tc.bridge {
			case "":
			case "-":
				bridge = ""
			default:
				bridge = tc.bridge
			}

			err := checkGuestsInternal(t.Context(), f.run, bridge)

			switch {
			case tc.says == "" && err != nil:
				t.Fatalf("the guard was refused: %v", err)
			case tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)):
				t.Fatalf("the guard answered %v, want %q", err, tc.says)
			}
		})
	}
}

// A STORAGE RULE NARROWED BY THE INTERNAL RANGES IS NO WHOLE ONE, as it was not before the
// internal ranges' set was read: reading it must change no storage proof.
func TestReadingTheInternalRangesChangesNoStorageProof(t *testing.T) {
	t.Parallel()

	for name, rule := range map[string]guardRule{
		"the unmarked drop": {comment: StorageUnmarkedComment, iface: "@guest_ifaces", markNe: true, inSet: true,
			ports: true, drops: true},
		"the veths' unmarked drop": {comment: WorkspaceStorageUnmarkedComment, iface: workspaceLinks, markNe: true,
			inSet: true, ports: true, drops: true},
	} {
		whole := rule.dropsWorkspaceUnmarked() || rule.dropsUnmarked(nil, nil, nil)
		if !whole {
			t.Fatalf("%s: the whole rule is not read as one", name)
		}

		rule.inInternal = true
		if rule.dropsWorkspaceUnmarked() || rule.dropsUnmarked(nil, nil, nil) {
			t.Errorf("%s narrowed by the internal ranges is read as a whole drop", name)
		}
	}
}
