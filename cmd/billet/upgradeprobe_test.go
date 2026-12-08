package main

import (
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
)

func TestServerUpgradeProbeCannotAdvertiseEvenInDryRun(t *testing.T) {
	err := cmdServer(t.Context(), processEnv(), cli.NewLifecycle(func() {}, os.Stderr),
		[]string{"--dry-run", "--upgrade-probe"})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("server dry-run upgrade probe error = %v, want mutual-exclusion refusal", err)
	}
}

func TestNodeUpgradeProbeCannotEnroll(t *testing.T) {
	err := cmdNode(t.Context(), processEnv(), cli.NewLifecycle(func() {}, os.Stderr),
		[]string{"--enroll", "--upgrade-probe"})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("node enrollment upgrade probe error = %v, want mutual-exclusion refusal", err)
	}
}

// THE HOLD FLAG MEANS NOTHING WITHOUT THE PROBE, and a steady-state service that
// was accidentally told to hold would be one whose meaning nobody could read
// from its ExecStart, so it is refused rather than ignored.
func TestServerHoldWithoutProbeIsRefused(t *testing.T) {
	err := cmdServer(t.Context(), processEnv(), cli.NewLifecycle(func() {}, os.Stderr), []string{"--upgrade-probe-hold"})
	if err == nil || !strings.Contains(err.Error(), "--upgrade-probe-hold needs --upgrade-probe") {
		t.Fatalf("server hold without probe error = %v, want the refusal naming both flags", err)
	}
}

func TestNodeHoldWithoutProbeIsRefused(t *testing.T) {
	err := cmdNode(t.Context(), processEnv(), cli.NewLifecycle(func() {}, os.Stderr), []string{"--upgrade-probe-hold"})
	if err == nil || !strings.Contains(err.Error(), "--upgrade-probe-hold needs --upgrade-probe") {
		t.Fatalf("node hold without probe error = %v, want the refusal naming both flags", err)
	}
}

// A NODE SUBCOMMAND THIS RELEASE DOES NOT KNOW IS REFUSED IN cli.Parse's WORDS AND STARTS NO NODE: the
// host role reads `unexpected argument "suspensions"` from a release older than `billet node
// suspensions` as one that cannot tell (#514), so the words are this path's, never another.
func TestAnUnknownNodeSubcommandIsRefusedInTheWordsTheRoleReads(t *testing.T) {
	err := cmdNode(t.Context(), processEnv(), cli.NewLifecycle(func() {}, os.Stderr),
		[]string{"a-later-verb", "--json"})
	if err == nil || !strings.Contains(err.Error(), `unexpected argument "a-later-verb"`) {
		t.Fatalf("an unknown node subcommand = %v, want cli.Parse's unexpected argument", err)
	}
}
