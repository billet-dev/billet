package egress

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// As nft 1.0.9 lists the host role's guard rendered with one bridge, billet0 at 172.31.0.1/24
// (measured on billet-testenv, 2026-12-17): the input chain's and the forward chain's drops of a
// source outside the bridge's subnet, the forward chain's IPv6 drop and its accept of established
// flows; and an accept in input as the role writes for a guest's DNS.
const (
	sourceDropInput = `{"rule":{"family":"inet","table":"billet_guard","chain":"input","handle":7,` +
		`"comment":"billet guest forged source","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"billet0"}},` +
		`{"match":{"op":"!=","left":{"payload":{"protocol":"ip","field":"saddr"}},` +
		`"right":{"set":["0.0.0.0",{"prefix":{"addr":"172.31.0.0","len":24}}]}}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	dnsAcceptInput = `{"rule":{"family":"inet","table":"billet_guard","chain":"input","handle":8,"expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"@guest_ifaces"}},` +
		`{"match":{"op":"==","left":{"payload":{"protocol":"udp","field":"dport"}},"right":53}},` +
		`{"accept":null}]}}`
	sourceDropForward = `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","handle":15,` +
		`"comment":"billet guest forged source","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"billet0"}},` +
		`{"match":{"op":"!=","left":{"payload":{"protocol":"ip","field":"saddr"}},` +
		`"right":{"prefix":{"addr":"172.31.0.0","len":24}}}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	ipv6DropForward = `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","handle":16,` +
		`"comment":"billet guest ipv6","expr":[` +
		`{"match":{"op":"==","left":{"meta":{"key":"iifname"}},"right":"@guest_ifaces"}},` +
		`{"match":{"op":"==","left":{"meta":{"key":"nfproto"}},"right":"ipv6"}},` +
		`{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}`
	establishedForward = `{"rule":{"family":"inet","table":"billet_guard","chain":"forward","handle":17,"expr":[` +
		`{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":["established","related"]}},{"accept":null}]}}`
)

// A BRIDGE'S GUESTS ARE PROVED KEPT TO THEIR OWN ADDRESSES (#1404) only by the guard's whole drop of
// any other source, in input and in forward, matching the bridge by its name, keeping no source
// outside its subnet (0.0.0.0 in input alone), ahead of whatever lets a packet on in its chain: the
// role's rendering passes, and each way short of it, and a guard that cannot be read, is refused
// with why.
func TestABridgesGuestsAreProvedKeptToTheirOwnAddresses(t *testing.T) {
	t.Parallel()

	role := []string{sourceDropInput, dnsAcceptInput, sourceDropForward, ipv6DropForward, establishedForward}

	without := func(gone string) []string {
		return slicesWithout(role, gone)
	}

	replaced := func(old, from, to string) []string {
		out := slicesWithout(role, "")

		for i, e := range out {
			if e == old {
				out[i] = strings.Replace(e, from, to, 1)
			}
		}

		return out
	}

	for name, tc := range map[string]struct {
		entries []string
		listing string
		bridge  string
		says    string
		// unknown is a guard that could not be read: could-not-tell, ErrGuestSourcesUnknown.
		unknown bool
	}{
		"the role's rendering": {entries: role},
		"no drop in input":     {entries: without(sourceDropInput), says: "chain input does not drop"},
		"no drop in forward":   {entries: without(sourceDropForward), says: "chain forward does not drop"},
		"the input drop after its accept": {entries: []string{dnsAcceptInput, sourceDropInput, sourceDropForward,
			ipv6DropForward, establishedForward}, says: "chain input does not drop"},
		"the forward drop after the established flows": {entries: []string{sourceDropInput, dnsAcceptInput,
			ipv6DropForward, establishedForward, sourceDropForward}, says: "chain forward does not drop"},
		"another bridge's": {entries: role, bridge: "billet1", says: "chain input does not drop"},
		"a drop keeping a wider network": {entries: replaced(sourceDropForward, `"len":24`, `"len":16`),
			says: "chain forward does not drop"},
		"a forward drop keeping the unspecified address": {entries: replaced(sourceDropForward,
			`"right":{"prefix":{"addr":"172.31.0.0","len":24}}`,
			`"right":{"set":["0.0.0.0",{"prefix":{"addr":"172.31.0.0","len":24}}]}`),
			says: "chain forward does not drop"},
		"an input drop keeping another address": {entries: replaced(sourceDropInput, `"0.0.0.0"`, `"8.8.8.8"`),
			says: "chain input does not drop"},
		"a drop narrowed": {entries: replaced(sourceDropForward, `{"counter"`, `{"match":{"op":"==","left":`+
			`{"payload":{"protocol":"udp","field":"dport"}},"right":53}},{"counter"`), says: "chain forward does not drop"},
		"a drop by the guest interfaces' set": {entries: replaced(sourceDropForward, `"right":"billet0"`,
			`"right":"@guest_ifaces"`), says: "chain forward does not drop"},
		"an accept instead": {entries: replaced(sourceDropInput, `{"drop":null}`, `{"accept":null}`),
			says: "chain input does not drop"},
		"a drop of the destination instead": {entries: replaced(sourceDropForward, `"field":"saddr"`, `"field":"daddr"`),
			says: "chain forward does not drop"},
		"a forward chain on no hook": {listing: guardListing(guardTableEntry, inputChain, role...),
			says: "no chain forward"},
		"a table switched off": {listing: guardListing(`{"table":{"family":"inet","name":"billet_guard",`+
			`"handle":3,"flags":["billet_guard"]}}`, forwardChain+`,`+inputChain, role...), says: "carries flags",
			unknown: true},
		"no table": {listing: "-", says: "could not read", unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFakeNft()
			f.guardTable = tc.listing

			if tc.listing == "" {
				f.guardTable = guardTableOf(tc.entries...)
			}

			bridge := "billet0"
			if tc.bridge != "" {
				bridge = tc.bridge
			}

			err := checkGuestSources(t.Context(), f.run, bridge, netip.MustParsePrefix("172.31.0.1/24"))

			switch {
			case tc.says == "" && err != nil:
				t.Fatalf("the guard was refused: %v", err)
			case tc.says != "" && (err == nil || !strings.Contains(err.Error(), tc.says)):
				t.Fatalf("the guard answered %v, want %q", err, tc.says)
			case err != nil && errors.Is(err, ErrGuestSourcesUnknown) != tc.unknown:
				t.Fatalf("the guard answered %v, could-not-tell %v; want could-not-tell %v", err,
					errors.Is(err, ErrGuestSourcesUnknown), tc.unknown)
			case err != nil && !tc.unknown && strings.Contains(err.Error(), "converge"):
				t.Fatalf("the guard answered %v, naming the fix its caller names", err)
			}
		})
	}
}

// slicesWithout is entries without gone, a copy.
func slicesWithout(entries []string, gone string) []string {
	out := make([]string, 0, len(entries))

	for _, e := range entries {
		if e != gone {
			out = append(out, e)
		}
	}

	return out
}
