package egress

import (
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/workspacenet"
)

// refusedBridgeNets is the networks a bridge guest's chain refuses whatever its list: the rule
// naming the internal ranges, as refusedNets reads a workspace's.
func refusedBridgeNets(script, key string) []string {
	for line := range strings.SplitSeq(script, "\n") {
		if nets, ok := strings.CutPrefix(strings.TrimSpace(line), "add rule bridge billet_egress job_"+key+" ip daddr { "); ok {
			body, tail, cut := strings.Cut(nets, " }")
			if refused := strings.Split(body, ", "); cut && strings.Contains(tail, "goto deny_"+key) &&
				slices.Contains(refused, "10.0.0.0/8") {
				return refused
			}
		}
	}

	return nil
}

// bridgeListing is what nft lists of a bridge guest's rules written from b, in force: enforcingEntries,
// its chains' rules counted from b's own script rather than a list's that refuses nothing.
func bridgeListing(b binding) func(call string) string {
	return func(call string) string {
		entries := enforcingEntries(call, b.mark)

		table := bridgeTable + " "
		switch {
		case strings.Contains(call, routedTable):
			table = routedTable + " "
		case strings.Contains(call, natTable):
			table = natTable + " "
		}

		// THE GUEST'S OWN CHAINS AS b WRITES THEM, in place of a plain list's.
		ours := func(entry string) bool {
			return strings.Contains(entry, `"rule":{"chain":"`) && strings.Contains(entry, "_"+b.key+`"`)
		}
		entries = slices.DeleteFunc(entries, ours)

		for chain, n := range workspacenet.ScriptRules(attachScript(b)) {
			if name, own := strings.CutPrefix(chain, table); own && strings.HasSuffix(name, "_"+b.key) {
				for i := range n {
					entries = append(entries, ruleEntry(chain, name, i))
				}
			}
		}

		return `{"nftables":[` + strings.Join(entries, ",") + `]}`
	}
}

// refusingBuild is a build's list refused what a workspace is, with deny as its deny list.
func refusingBuild(t *testing.T, deny ...string) *Policy {
	t.Helper()

	prefixes := make([]netip.Prefix, 0, len(deny))
	for _, raw := range deny {
		prefixes = append(prefixes, netip.MustParsePrefix(raw))
	}

	p, err := listed(t, "example.com").Refusing(prefixes)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// A REFUSING BRIDGE GUEST IS REFUSED WHAT A WORKSPACE IS (#1454): an application's golden build on
// its node's bridge is refused the internal ranges, the networks its host is on, the operator's deny
// list and its node's own public address, before anything its list admits, the own address before
// everything else; and its record is schema 5, reading back as exactly its policy, refusal and all.
func TestARefusingBridgeGuestIsRefusedWhatAWorkspaceIs(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil }
	h.own = heldOwn(t, "203.0.113.7")
	h.Prepare(t.Context())

	policy := refusingBuild(t, "198.51.100.0/24")

	if err := h.Attach(t.Context(), aGuest(), policy); err != nil {
		t.Fatal(err)
	}

	script := scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey)

	refused := refusedBridgeNets(script, guestKey)
	for _, want := range []string{"10.0.0.0/8", "45.12.7.128/26", "198.51.100.0/24", "203.0.113.7/32"} {
		if !slices.Contains(refused, want) {
			t.Errorf("a refusing build is refused %v, want %s among them:\n%s", refused, want, script)
		}
	}

	own := strings.Index(script, "ip daddr { 203.0.113.7/32 } goto deny_"+guestKey)
	whole := strings.Index(script, "ip daddr { "+strings.Join(refused, ", ")+" } goto deny_"+guestKey)
	allow := strings.Index(script, "ip daddr @allow_"+guestKey+" accept")

	if own < 0 || whole < 0 || allow < 0 || own > whole || whole > allow {
		t.Errorf("the own address is not refused first, or the refusal does not come before the list:\n%s", script)
	}

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatal(err)
	}

	if file.Schema != refusingSchema || !file.Refuses || !file.Listed || file.Kind != BridgePort ||
		!slices.Equal(file.Deny, []string{"198.51.100.0/24"}) {
		t.Errorf("the build's record is %+v, want schema %d, refusing, listed, with its deny list", file,
			refusingSchema)
	}

	back, err := policyOf(file)
	if err != nil || !back.Same(policy) || !back.Refuses() {
		t.Errorf("the record reads back as %+v (%v), want the build's refusing list", back, err)
	}

	if !h.Serves(guestKey, policy) {
		t.Error("the build is not served as asked")
	}

	// THE REFUSAL ALONE TELLS THEM APART: the same list and deny list, not refusing.
	unrefused, err := listed(t, "example.com").WithDeny([]netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	if policy.Same(unrefused) || h.Serves(guestKey, unrefused) {
		t.Error("a refusing build is the same as, or served as, its list and deny list not refused")
	}
}

// A REFUSAL NEEDS NO DENY LIST (#1454): an empty one still refuses the internal ranges, the host's
// networks and the node's own address, and is recorded as refusing.
func TestARefusingBuildWithNoDenyListIsStillRefused(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil }
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aGuest(), refusingBuild(t)); err != nil {
		t.Fatal(err)
	}

	refused := refusedBridgeNets(scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey), guestKey)
	if !slices.Contains(refused, "45.12.7.128/26") {
		t.Errorf("a refusing build with no deny list is refused %v, want the host's network among them", refused)
	}

	file, err := h.readFile(guestKey)
	if err != nil || file.Schema != refusingSchema || !file.Refuses || file.Deny != nil {
		t.Errorf("the build's record is %+v (%v), want schema %d, refusing, with no deny list", file, err,
			refusingSchema)
	}
}

// EVERY OTHER BRIDGE GUEST IS WRITTEN AS IT WAS (#1454): a CI job's list is refused nothing of the
// host's networks or its node's own address by its own chain, the role's guard judging it.
func TestABridgeGuestThatDoesNotRefuseIsWrittenAsBefore(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil }
	h.own = heldOwn(t, "203.0.113.7")
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aGuest(), listed(t, "example.com")); err != nil {
		t.Fatal(err)
	}

	script := scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey)

	for _, absent := range []string{"10.0.0.0/8", "45.12.7.128/26", "203.0.113.7"} {
		if strings.Contains(script, absent) {
			t.Errorf("a CI job's chain names %s:\n%s", absent, script)
		}
	}

	file, err := h.readFile(guestKey)
	if err != nil || file.Refuses || file.Schema == refusingSchema {
		t.Errorf("a CI job's record is %+v (%v), want one that does not refuse", file, err)
	}
}

// A RUNNING BUILD IS REFUSED A NETWORK ITS HOST JOINED AT THE NEXT SWEEP (#1454), as a workspace is;
// and a sweep that finds nothing changed writes nothing.
func TestARunningRefusingBuildIsRefusedAJoinedNetworkAtTheNextSweep(t *testing.T) {
	t.Parallel()

	locals := &mutableLocals{}
	locals.set("45.12.7.130/26")

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = locals.read
	h.Prepare(t.Context())

	if err := h.Attach(t.Context(), aGuest(), refusingBuild(t)); err != nil {
		t.Fatal(err)
	}

	local, err := h.networksFor(BridgePort, true)
	if err != nil {
		t.Fatal(err)
	}

	f.mu.Lock()
	f.tableListing = bridgeListing(h.live[guestKey].binding(local))
	f.mu.Unlock()

	before := len(f.allScripts())

	h.verify(t.Context())

	if n := len(f.allScripts()); n != before {
		t.Fatalf("a sweep with the host's networks unchanged wrote %d scripts", n-before)
	}

	locals.set("45.12.7.130/26", "45.12.9.2/28")
	h.verify(t.Context())

	scripts := f.allScripts()
	if len(scripts) == before {
		t.Fatal("a sweep after the host joined a network wrote nothing")
	}

	if refused := refusedBridgeNets(scripts[len(scripts)-1], guestKey); !slices.Contains(refused, "45.12.9.0/28") ||
		!slices.Contains(refused, "45.12.7.128/26") {
		t.Errorf("after the host joined a network a running build is refused %v, want both of its networks", refused)
	}
}

// A LIST OR A FULL BUILD IS REFUSED AS A WORKSPACE IS ON A BRIDGE (#1454): a session's hosts, which
// are a browser session's on its own veth, and an open policy, which judges nothing, asking it are
// refused.
func TestOnlyAListOrAPublicPolicyIsRefusing(t *testing.T) {
	t.Parallel()

	for name, p := range map[string]*Policy{"a list": listed(t, "example.com"), "public": Public()} {
		if q, err := p.Refusing(nil); err != nil || !q.Refuses() {
			t.Errorf("%s was not made refusing: %v", name, err)
		}
	}

	if _, err := mustHosts(t, "example.com").Refusing(nil); err == nil {
		t.Error("a session's hosts were made refusing")
	}

	if _, err := Observe().Refusing(nil); err == nil {
		t.Error("an open policy was made refusing")
	}
}

// A REFUSING RECORD IS SCHEMA 5 AND ONLY ITS, read as strictly as every record (#1454): refusing on
// another schema, schema 5 without it, or refusing anything but a listed bridge guest's list, is a
// file this cannot read as it says; and a billet below it loses the guest closed rather than reading
// it as a list the host's networks are not refused.
func TestARefusingRecordIsReadStrictly(t *testing.T) {
	t.Parallel()

	good := attachmentFile{Schema: refusingSchema, Key: guestKey, Interface: "fc-tap7", Kind: BridgePort,
		Network: "br-billet", Listed: true, Refuses: true, Allow: []string{"example.com"},
		Deny: []string{"198.51.100.0/24"}}

	encode := func(f attachmentFile) []byte {
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}

		return raw
	}

	if _, err := parseRecord(encode(good), guestKey); err != nil {
		t.Fatalf("a refusing build's record was refused: %v", err)
	}

	// A FULL BUILD'S, public and refusing on a bridge (#1454).
	full := good
	full.Public, full.Allow = true, nil

	if _, err := parseRecord(encode(full), guestKey); err != nil {
		t.Fatalf("a refusing full build's record was refused: %v", err)
	}

	const notOne = "refuses as a workspace is and is not"

	for name, c := range map[string]struct {
		mutate func(*attachmentFile)
		want   string
	}{
		"refusing on schema 3":   {func(f *attachmentFile) { f.Schema = publicSchema }, "is schema 3, refuses true"},
		"refusing on schema 2":   {func(f *attachmentFile) { f.Schema, f.Deny = recordSchema, nil }, "is schema 2, refuses true"},
		"schema 5, not refusing": {func(f *attachmentFile) { f.Refuses = false }, "is schema 5, refuses false"},
		"refusing, unlisted":     {func(f *attachmentFile) { f.Listed, f.Allow = false, nil }, notOne},
		"refusing, routed":       {func(f *attachmentFile) { f.Kind = Routed }, notOne},
		"public on a bridge, not refusing": {func(f *attachmentFile) {
			f.Schema, f.Refuses, f.Public, f.Allow, f.Deny = publicSchema, false, true, nil, nil
		}, "is public and names a list, is not listed, or is not a workspace's"},
		"deny, not refusing": {func(f *attachmentFile) { f.Schema, f.Refuses = publicSchema, false },
			"names a deny list and is not"},
	} {
		bad := good
		c.mutate(&bad)

		if _, err := parseRecord(encode(bad), guestKey); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the record answered %v, want refused saying %q", name, err, c.want)
		}
	}
}

// NO RULES ARE WRITTEN FROM A GUESS FOR A REFUSING BUILD EITHER (#1454): while its host's routes
// cannot be read, a build whose rules are gone is closed until they can be, as a workspace is, and
// one whose rules are proved in force is left; a CI job, which needs no routes, is never closed for
// them.
func TestARefusingBuildIsClosedOrLeftWhileTheHostsRoutesCannotBeRead(t *testing.T) {
	t.Parallel()

	drop := "add rule bridge billet_egress job_" + guestKey + " drop"

	for name, c := range map[string]struct {
		refusing, gone, closed bool
	}{
		"a build, its rules gone":      {refusing: true, gone: true, closed: true},
		"a build, its rules in force":  {refusing: true},
		"a CI job, its rules in force": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				mu     sync.Mutex
				failed bool
			)

			f := newFakeNft()
			h := aHost(t, f)
			h.routes = func() ([]netip.Prefix, error) {
				mu.Lock()
				defer mu.Unlock()

				if failed {
					return nil, errors.New("netlink is busy")
				}

				return nil, nil
			}
			h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil }
			h.Prepare(t.Context())

			policy := listed(t, "example.com")
			if c.refusing {
				policy = refusingBuild(t)
			}

			if err := h.Attach(t.Context(), aGuest(), policy); err != nil {
				t.Fatal(err)
			}

			local, err := h.networksFor(BridgePort, c.refusing)
			if err != nil {
				t.Fatal(err)
			}

			f.mu.Lock()
			if c.gone {
				f.tableListing = func(string) string { return `{"nftables":[]}` }
			} else {
				f.tableListing = bridgeListing(h.live[guestKey].binding(local))
			}
			f.mu.Unlock()

			mu.Lock()
			failed = true
			mu.Unlock()

			before := len(f.allScripts())
			h.verify(t.Context())

			after := f.allScripts()[before:]
			if closed := slices.ContainsFunc(after, func(s string) bool { return strings.Contains(s, drop) }); closed != c.closed {
				t.Errorf("closed %t, want %t; scripts:\n%s", closed, c.closed, strings.Join(after, "\n"))
			}

			if !c.gone && len(after) != 0 {
				t.Errorf("rules proved in force were written while the routes could not be read:\n%s",
					strings.Join(after, "\n"))
			}
		})
	}
}

// A FULL BUILD IS EVERY PUBLIC DESTINATION, REFUSED WHAT A WORKSPACE IS (#1454): its bridge chain
// refuses the internal ranges, its host's networks, its node's own address and the deny list ahead
// of every public range, its record reads back public and refusing, and a public policy that does
// not refuse is still never a bridge guest's.
func TestAFullBuildIsEveryPublicDestinationRefusedWhatAWorkspaceIs(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = func() ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix("45.12.7.130/26")}, nil }
	h.own = heldOwn(t, "203.0.113.7")
	h.Prepare(t.Context())

	policy, err := Public().Refusing([]netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aGuest(), policy); err != nil {
		t.Fatal(err)
	}

	script := scriptWith(t, f, "add chain bridge billet_egress job_"+guestKey)

	refused := refusedBridgeNets(script, guestKey)
	for _, want := range []string{"10.0.0.0/8", "45.12.7.128/26", "198.51.100.0/24", "203.0.113.7/32"} {
		if !slices.Contains(refused, want) {
			t.Errorf("a full build is refused %v, want %s among them:\n%s", refused, want, script)
		}
	}

	whole := strings.Index(script, "ip daddr { "+strings.Join(refused, ", ")+" } goto deny_"+guestKey)
	public := strings.Index(script, "ip daddr @cidr_"+guestKey+" accept")

	if whole < 0 || public < 0 || whole > public {
		t.Errorf("the refusal does not come before every public range:\n%s", script)
	}

	file, err := h.readFile(guestKey)
	if err != nil || !file.Public || !file.Refuses || file.Schema != refusingSchema {
		t.Fatalf("the full build's record is %+v (%v), want public and refusing, schema %d", file, err,
			refusingSchema)
	}

	back, err := policyOf(file)
	if err != nil || !back.Same(policy) || !back.IsPublic() || !back.Refuses() {
		t.Errorf("the record reads back as %+v (%v), want the full build's refusing policy", back, err)
	}

	other := newFakeNft()
	g := preparedHost(t, other)

	if err := g.Attach(t.Context(), aGuest(), Public()); err == nil ||
		!strings.Contains(err.Error(), "only a workspace's egress, or a refused build's") {
		t.Errorf("a public policy that does not refuse attached to a bridge guest = %v, want refused", err)
	}

	// REFUSED BEFORE ITS RECORD IS WRITTEN, which install's own refusal would not be.
	if _, err := g.readFile(guestKey); err == nil {
		t.Error("a public bridge guest that does not refuse was recorded")
	}
}
