package egress

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

// ciJobBinding is a CI job's listed bridge guest with every part its script can render: a list
// with a prefix, a storage network, the host's other addresses and a forwarder's port.
func ciJobBinding() binding {
	return binding{
		key: "billet-0123456789abcdef", iface: "fc-tap7", kind: BridgePort,
		gateway: netip.MustParsePrefix("172.31.91.1/24"), mark: 0xb1e70009, port: 5300, listed: true,
		prefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")},
		storage:  []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")},
		local:    []netip.Prefix{netip.MustParsePrefix("172.31.91.1/24"), netip.MustParsePrefix("45.12.7.130/26")},
		fresh:    true,
	}
}

// A CI JOB'S RULES ARE WRITTEN AS THEY WERE BEFORE A BUILD COULD BE REFUSED (#1454), byte for byte:
// testdata/cijob-script.txt is what this binding rendered on main before the change, so a rule
// added, removed or moved for a bridge guest that does not refuse fails here.
// BILLET_UPDATE_FIXTURES=1 writes it, which only a deliberate change to a CI job's rules does.
func TestACIJobsRulesAreWrittenAsTheyWere(t *testing.T) {
	t.Parallel()

	got := attachScript(ciJobBinding())
	path := filepath.Join("testdata", "cijob-script.txt")

	if os.Getenv("BILLET_UPDATE_FIXTURES") != "" {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if got != string(want) {
		t.Errorf("a CI job's rules are not written as they were:\n--- got\n%s\n--- want\n%s", got, want)
	}
}
