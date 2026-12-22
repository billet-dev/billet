package host

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// THE UPGRADE COMPARES THE RUNNING BILLET'S CONTRACT ON EVERY HOST, one with no
// Firecracker node included: it says nothing of a release that boots the same one, and
// names both when it boots another (#2440).
func TestAHostUpgradeNamesTheRunningGuestContract(t *testing.T) {
	for name, tc := range map[string]struct {
		contract string
		want     string
	}{
		"the same contract": {firecracker.GuestContract, ""},
		"another contract":  {"another", "speaks " + firecracker.GuestContract + ";"},
	} {
		t.Run(name, func(t *testing.T) {
			withUpgradeRoot(t)

			manifest := installedManifest(t)
			manifest.GuestContract = tc.contract

			var out bytes.Buffer

			ack, _ := ackReader(t)

			if err := actOnResolved(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, &config.Config{}, "",
				hostUpgradeTarget{generation: 10}, ack, nil, manifest, strings.Repeat("b", 64), heldTxLock(t)); err != nil {
				t.Fatal(err)
			}

			if tc.want == "" && strings.Contains(out.String(), "guest contract") {
				t.Errorf("a release of the running contract was said to change it: %q", out.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("the upgrade said %q, want it to hold %q", out.String(), tc.want)
			}
		})
	}
}
