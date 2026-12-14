package app

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/edge"
)

// THE EDGE'S PROBE RECORDS INTO THE LEDGER IN ITS OWN WORDS (#1565): a probe the ledger refuses, or
// an address no session leaves from, is the edge's refusal; a recorded one reads back.
func TestTheEdgesProbeRecordsIntoTheLedger(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	probes := edgeEgressProbes{a: a}
	ctx := t.Context()
	session := strings.Repeat("e", 32)

	probe, err := a.SessionEgressProbe(ctx, session)
	if err != nil {
		t.Fatal(err)
	}

	if err := probes.RecordEgress(ctx, probe, netip.MustParseAddr("10.0.0.1")); !errors.Is(err,
		edge.ErrEgressProbeRefused) {
		t.Errorf("a private address answered %v, want edge.ErrEgressProbeRefused", err)
	}

	if err := probes.RecordEgress(ctx, strings.Repeat("Z", 43), netip.MustParseAddr("198.51.100.7")); !errors.Is(err,
		edge.ErrEgressProbeRefused) {
		t.Errorf("an unknown probe answered %v, want edge.ErrEgressProbeRefused", err)
	}

	if err := probes.RecordEgress(ctx, probe, netip.MustParseAddr("198.51.100.7")); err != nil {
		t.Fatalf("a public address: %v", err)
	}

	if got, err := a.BrowserSessionEgress(ctx, session); err != nil || got.Address != netip.MustParseAddr("198.51.100.7") {
		t.Errorf("the session reads %+v, %v", got, err)
	}
}

// A SESSION'S START CARRIES THE EDGE'S PROBE ONLY WHERE THE OPERATOR ASKS (#1565): the edge's own
// origin and route, and none where egress_probe is off.
func TestTheProbeURLIsTheEdgesOwn(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Server: &config.ServerConfig{
		Edge:     &config.EdgeConfig{PublicURL: "https://Billet.Example.com/ignored"},
		Browsers: &config.BrowsersConfig{EgressProbe: true},
	}}

	if got := egressProbeURL(cfg); got != "https://billet.example.com/browser/egress-probe" {
		t.Errorf("the probe's URL is %q", got)
	}

	cfg.Server.Browsers.EgressProbe = false

	if got := egressProbeURL(cfg); got != "" {
		t.Errorf("a deployment that measures nothing sends %q", got)
	}
}

// THE EDGE SERVES THE PROBE ONLY WHERE THE OPERATOR ASKS (#1565): an edge serving sessions with
// egress_probe set records probes into the ledger, and one without serves no probe route.
func TestTheEdgeServesTheProbeOnlyWhereAsked(t *testing.T) {
	t.Parallel()

	a := bareAllocator(t)
	cfg := &config.Config{Server: &config.ServerConfig{
		Edge:     &config.EdgeConfig{PublicURL: "https://billet.example.com", Applications: &config.EdgeApplicationsConfig{}},
		Browsers: &config.BrowsersConfig{EgressProbe: true},
	}}

	var on edge.Options
	edgeBrowserOptions(&on, cfg, a, nil, nil)

	if _, ok := on.EgressProbes.(edgeEgressProbes); !ok {
		t.Errorf("an edge asked to serve the probe was given %T", on.EgressProbes)
	}

	cfg.Server.Browsers.EgressProbe = false

	var off edge.Options
	edgeBrowserOptions(&off, cfg, a, nil, nil)

	if off.EgressProbes != nil {
		t.Errorf("an edge not asked to serve the probe was given %T", off.EgressProbes)
	}
}
