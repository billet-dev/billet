package replay

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// sitesFleet is the shape #1541 measured: two on-premises hosts at "home", one larger
// than the other, and a smaller cloud host at "cloud" taking overflow, under pack, which
// on its own prefers the host with less room and so the idle cloud host.
func sitesFleet(sites []string) Fleet {
	return Fleet{
		Hosts: []Host{
			{Name: "home-a", VCPU: 32, Memory: 128 * config.GiB, Site: "home"},
			{Name: "home-b", VCPU: 16, Memory: 64 * config.GiB, Site: "home"},
			{Name: "cloud-a", VCPU: 8, Memory: 32 * config.GiB, Site: "cloud"},
		},
		Tiers:     []TierShape{{Label: "billet-2vcpu", VCPU: 2, Memory: 4 * config.GiB, Sites: sites}},
		MaxVCPU:   56,
		MaxMemory: 224 * config.GiB,
		Placement: config.PlacementPack,
	}
}

func placedOn(r *Report) map[string]int {
	out := map[string]int{}
	for _, node := range r.Placements() {
		out[node]++
	}

	return out
}

// A TIER PREFERRING ITS HOME SITE PLACES NOTHING IN THE CLOUD WHILE HOME HAS ROOM, and
// packs within home: a burst home holds whole lands there, the smaller home host first,
// where the same burst without the preference goes to the cloud host first, as pack's
// less-room rule sends it.
func TestATierPreferringASiteFillsItBeforeTheNext(t *testing.T) {
	trace := Burst(11, Params{Jobs: 10, Tiers: []string{"billet-2vcpu"}})

	preferred := Run(t, sitesFleet([]string{"home", "cloud"}), trace, Options{})
	unordered := Run(t, sitesFleet(nil), trace, Options{})
	keep(t, "site-preferred", preferred)
	keep(t, "site-unordered", unordered)

	got := placedOn(preferred)
	if got["cloud-a"] != 0 || got["home-a"]+got["home-b"] != len(trace.Arrivals) {
		t.Fatalf("a burst of %d home holds whole was placed %v; want every job at home", len(trace.Arrivals), got)
	}

	// PACK STILL DECIDES WITHIN THE SITE: the smaller home host fills first.
	if got["home-b"] < got["home-a"] {
		t.Errorf("within home the jobs were placed %v; pack should fill home-b, the host with less room, first", got)
	}

	if placedOn(unordered)["cloud-a"] == 0 {
		t.Fatalf("without a site preference pack placed %v, nothing on the cloud host; this fleet does not "+
			"show what the preference changes", placedOn(unordered))
	}
}

// A TIER OVERFLOWS TO ITS NEXT SITE ONCE THE FIRST IS FULL: a burst larger than home
// fills both home hosts and only the rest reaches the cloud host.
func TestATierOverflowsToItsNextSiteOnlyOnceTheFirstIsFull(t *testing.T) {
	trace := Burst(12, Params{Jobs: 27, Tiers: []string{"billet-2vcpu"}})

	report := Run(t, sitesFleet([]string{"home", "cloud"}), trace, Options{})
	keep(t, "site-overflow", report)

	peaks := report.PeakVCPUByNode()
	if peaks["home-a"] != 32 || peaks["home-b"] != 16 {
		t.Fatalf("home's hosts peaked at %v; a burst past home's room fills both before it overflows", peaks)
	}

	if placedOn(report)["cloud-a"] == 0 {
		t.Fatalf("a burst past home's room was placed %v, nothing in the cloud; the next site takes the overflow",
			placedOn(report))
	}
}
