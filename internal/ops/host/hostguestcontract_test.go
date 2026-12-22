package host

import (
	"testing"

	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// THE UPGRADE COMPARES THE RUNNING BILLET'S CONTRACT ON EVERY HOST, one with no
// Firecracker node included (#2440).
func TestAHostUpgradeKnowsTheRunningGuestContract(t *testing.T) {
	t.Parallel()

	if got := hostCompatibility().GuestContract; got == "" || got != firecracker.GuestContract {
		t.Errorf("the running guest contract is %q, want this billet's own %q", got, firecracker.GuestContract)
	}
}
