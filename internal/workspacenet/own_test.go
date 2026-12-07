package workspacenet

import (
	"net/netip"
	"strings"
	"testing"
)

// THE HOST REFUSES THE NODE'S OWN ADDRESSES TO EVERY WORKSPACE IN A CHAIN OF THEIR OWN THAT NO STORAGE MARK
// PASSES (#1510): a storage network that holds one is refused there before the mark's exception in the
// forward chain, and the chain is what OwnScript writes alone, declared even with no address, so a count
// proves it.
func TestTheHostRefusesTheNodesOwnAddressesWhateverTheStorageMark(t *testing.T) {
	t.Parallel()

	r := testHostRules(netip.MustParsePrefix("10.77.0.0/18"))
	r.Own = []netip.Prefix{netip.MustParsePrefix("203.0.113.7/32"), netip.MustParsePrefix("198.51.100.20/32")}

	s, err := HostScript(r)
	if err != nil {
		t.Fatal(err)
	}

	want := `add rule inet billet_workspace own iifname "bw-*" ip daddr { 203.0.113.7/32, 198.51.100.20/32 } counter drop`
	if !strings.Contains(s, want) {
		t.Fatalf("the host's rules do not refuse the own addresses as %q:\n%s", want, s)
	}

	for line := range strings.SplitSeq(s, "\n") {
		if strings.Contains(line, " own ") && strings.Contains(line, "mark") {
			t.Fatalf("the own addresses' refusal has a mark's exception: %s", line)
		}
	}

	if !strings.Contains(s, "add chain inet billet_workspace own { type filter hook forward priority filter; "+
		"policy accept; }") {
		t.Fatalf("the own addresses' chain is not on the forward hook:\n%s", s)
	}

	alone, err := OwnScript(r.Own)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(s, alone) {
		t.Fatalf("OwnScript is not the host script's own chain:\n%s\nin:\n%s", alone, s)
	}

	if got := ScriptRules(alone)[hostTable+" own"]; got != 1 {
		t.Fatalf("OwnScript holds %d rules, want the one refusal", got)
	}

	none, err := OwnScript(nil)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(none, "add chain inet billet_workspace own") || strings.Contains(none, "add rule") {
		t.Fatalf("with no own address the chain is declared and holds no rule:\n%s", none)
	}

	for _, bad := range []string{"203.0.113.0/24", "2001:db8::1/128"} {
		if _, err := OwnScript([]netip.Prefix{netip.MustParsePrefix(bad)}); err == nil {
			t.Errorf("an own address of %s was rendered", bad)
		}
	}
}
