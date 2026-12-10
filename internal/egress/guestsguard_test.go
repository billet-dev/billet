package egress

import (
	"strings"
	"testing"
)

// As nft 1.0.9 lists the host role's guard from its defaults (measured on billet-testenv,
// 2026-12-10): the internal ranges' set, and the forward chain's drop of a bridge guest's packets
// to them.
const (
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
// whole drop, hooked, in a table not switched off, and its set covering each of them, read whole:
// a set the operator narrowed, one split into pieces that still cover, a drop narrowed or gone,
// and a table that cannot be read are each judged.
func TestABridgeGuestIsProvedKeptOffWhatAForkIsRefused(t *testing.T) {
	t.Parallel()

	narrowedDrop := strings.Replace(internalDrop, `{"counter"`, `{"match":{"op":"==","left":{"payload":`+
		`{"protocol":"tcp","field":"dport"}},"right":80}},{"counter"`, 1)

	for name, tc := range map[string]struct {
		listing string
		says    string
	}{
		"the role's defaults": {listing: guardTableOf(internalSet, internalDrop)},
		"a set in pieces that cover": {listing: guardTableOf(strings.Replace(internalSet,
			`{"prefix":{"addr":"10.0.0.0","len":8}}`,
			`{"prefix":{"addr":"10.0.0.0","len":9}},{"range":["10.128.0.0","10.255.255.255"]}`, 1), internalDrop)},
		"a set the operator narrowed": {listing: guardTableOf(strings.Replace(internalSet,
			`{"prefix":{"addr":"10.0.0.0","len":8}},`, `{"prefix":{"addr":"10.0.0.0","len":9}},`, 1), internalDrop),
			says: "part of 10.0.0.0/8"},
		"no set": {listing: guardTableOf(internalDrop), says: "no set internal_v4"},
		"a set billet cannot read": {listing: guardTableOf(strings.Replace(internalSet,
			`{"prefix":{"addr":"10.0.0.0","len":8}}`, `{"prefix":{"addr":"fc00::","len":7}}`, 1), internalDrop),
			says: "could not be read"},
		"no drop":         {listing: guardTableOf(internalSet), says: "holds no whole drop"},
		"a drop narrowed": {listing: guardTableOf(internalSet, narrowedDrop), says: "holds no whole drop"},
		"a drop of another": {listing: guardTableOf(internalSet, strings.Replace(internalDrop, "internal v4", "other", 1)),
			says: "holds no whole drop"},
		"an accept": {listing: guardTableOf(internalSet, strings.Replace(internalDrop, `{"drop":null}`,
			`{"accept":null}`, 1)), says: "holds no whole drop"},
		"a forward chain on no hook": {listing: guardListing(guardTableEntry, inputChain, internalSet, internalDrop),
			says: "no chain forward"},
		"a table switched off": {listing: guardListing(`{"table":{"family":"inet","name":"billet_guard",`+
			`"handle":3,"flags":["billet_guard"]}}`, forwardChain+`,`+inputChain, internalSet, internalDrop),
			says: "carries flags"},
		"no table": {listing: "-", says: "could not read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.guardTable = tc.listing

			err := checkGuestsInternal(t.Context(), f.run)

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
