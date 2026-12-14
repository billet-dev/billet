package egress

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// A SESSION'S LIST IS ENFORCED AT THE HOST (#1031): the internal ranges are refused before what its
// names answered is admitted, that is admitted for TCP alone (its browser has QUIC off, and UDP to
// a listed host's address is no way past the list), its resolver's policy admits its hosts and
// nothing else (the names their answers pass through aside, whose addresses are theirs), and its
// record is schema 4 and reads back as exactly its list, deny list and all.
func TestASessionsListIsEnforcedAtTheHost(t *testing.T) {
	t.Parallel()

	locals := &mutableLocals{}
	locals.set("45.12.7.130/26", "10.9.0.5/24")

	f := newFakeNft()
	h := aHost(t, f)
	h.locals = locals.read
	h.Prepare(t.Context())

	if err := h.Ready(); err != nil {
		t.Fatal(err)
	}

	policy, err := mustHosts(t, "example.com", "www.example.com").WithDeny(
		[]netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Attach(t.Context(), aWorkspace(), policy); err != nil {
		t.Fatal(err)
	}

	script := scriptWith(t, f, "add chain inet billet_egress_routed job_"+guestKey)

	deny := strings.Index(script, "ip daddr { 10.0.0.0/8")
	accept := strings.Index(script, "ip daddr @allow_"+guestKey+" meta l4proto tcp meta mark set ")

	if deny < 0 || accept < 0 || deny > accept {
		t.Errorf("the internal ranges are not refused before the list's addresses, or those are not TCP's "+
			"alone:\n%s", script)
	}

	if strings.Contains(script, "ip daddr @allow_"+guestKey+" accept") {
		t.Errorf("a session's list admits every protocol to its addresses:\n%s", script)
	}

	h.mu.Lock()
	resolver := h.live[guestKey].fwd.policy
	h.mu.Unlock()

	if !resolver.AllowsName("www.example.com") || resolver.AllowsName("api.example.com") ||
		resolver.AllowsName("api.github.com") {
		t.Error("a session's resolver does not answer exactly its hosts")
	}

	file, err := h.readFile(guestKey)
	if err != nil {
		t.Fatal(err)
	}

	if file.Schema != hostsSchema || !file.Hosts || file.Public || !file.Listed ||
		!slices.Equal(file.Deny, []string{"198.51.100.0/24"}) {
		t.Errorf("the session's file is %+v, want schema %d, hosts and listed, with its deny list", file,
			hostsSchema)
	}

	back, err := policyOf(file)
	if err != nil || !back.Same(policy) {
		t.Errorf("the file reads back as %+v (%v), want the session's list", back, err)
	}

	if !h.Serves(guestKey, policy) {
		t.Error("the session is not served as asked")
	}
}

// A LIST OF ALLOWED HOSTS IS A BROWSER SESSION'S ALONE, on a workspace's routed veth: a tier's bridge
// guest has no rules keeping it from the internal ranges but the role's guard.
func TestASessionsListIsARoutedGuestsAlone(t *testing.T) {
	t.Parallel()

	f := newFakeNft()
	h := preparedHost(t, f)

	err := h.Attach(t.Context(), aGuest(), mustHosts(t, "example.com"))
	if err == nil || !strings.Contains(err.Error(), "a list of allowed hosts is a browser session's") {
		t.Fatalf("a bridge guest given a session's list = %v, want refused", err)
	}

	for _, s := range f.allScripts() {
		if strings.Contains(s, "job_"+guestKey) {
			t.Fatalf("a refused bridge guest had rules written:\n%s", s)
		}
	}

	// NOR A RECORD: refused before its file is written, which install's own refusal would not be.
	if _, err := h.readFile(guestKey); err == nil {
		t.Error("a refused bridge guest's list was recorded")
	}
}

// A SESSION'S RECORD IS SCHEMA 4 AND ONLY ITS, read as strictly as every record: hosts on another
// schema, schema 4 without it, or a list that is not one a session's could be, is a file this
// cannot read as it says; and a billet below it, reading only schemas 1 to 3, loses the guest
// closed rather than reading its list as a workspace's that adds GitHub's endpoints.
func TestASessionsRecordIsReadStrictly(t *testing.T) {
	t.Parallel()

	good := attachmentFile{Schema: hostsSchema, Key: guestKey, Interface: "bw-7", Kind: Routed, Network: "bw-7",
		Listed: true, Hosts: true, Allow: []string{"example.com"}, Deny: []string{"198.51.100.0/24"},
		Gateway: "127.0.0.1/30", Upstream: "127.0.0.1:5353"}

	encode := func(f attachmentFile) []byte {
		raw, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}

		return raw
	}

	if _, err := parseRecord(encode(good), guestKey); err != nil {
		t.Fatalf("a session's record was refused: %v", err)
	}

	many := make([]string, MaxHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d.example.com", i)
	}

	const notOne = "is a session's allowed hosts and is not"

	for name, c := range map[string]struct {
		mutate func(*attachmentFile)
		want   string
	}{
		"hosts on schema 3":   {func(f *attachmentFile) { f.Schema = publicSchema }, "is schema 3, hosts true"},
		"hosts on schema 2":   {func(f *attachmentFile) { f.Schema, f.Deny = recordSchema, nil }, "is schema 2, hosts true"},
		"schema 4, not hosts": {func(f *attachmentFile) { f.Hosts = false }, "is schema 4, hosts false"},
		"hosts and public":    {func(f *attachmentFile) { f.Public = true }, notOne},
		"hosts, no host":      {func(f *attachmentFile) { f.Allow = nil }, notOne},
		"hosts, too many":     {func(f *attachmentFile) { f.Allow = many }, notOne},
		"hosts, unlisted":     {func(f *attachmentFile) { f.Listed = false }, notOne},
		"hosts on a bridge":   {func(f *attachmentFile) { f.Kind = BridgePort }, notOne},
		"hosts with storage":  {func(f *attachmentFile) { f.Storage = []string{"203.0.113.0/24"} }, notOne},
	} {
		bad := good
		c.mutate(&bad)

		if _, err := parseRecord(encode(bad), guestKey); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the record answered %v, want refused saying %q", name, err, c.want)
		}
	}

	// A LIST THAT DOES NOT COMPILE AS A SESSION'S reads as no policy, never as a workspace's list.
	wild := good
	wild.Allow = []string{"*.example.com"}

	file, err := parseRecord(encode(wild), guestKey)
	if err != nil {
		t.Fatal(err)
	}

	if p, err := policyOf(file); err == nil || !strings.Contains(err.Error(), "not an exact lower-case DNS name") {
		t.Errorf("a session's record listing a wildcard reads back as %+v (%v), want it refused as no exact name",
			p, err)
	}
}
