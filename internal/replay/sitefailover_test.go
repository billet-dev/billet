package replay

import (
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// homeBack is when the home site's host joins in the failover replays: the home site is
// down from the start until then.
const homeBack = 25 * time.Minute

// failoverFleet is #1533's shape: a tier whose own site, home, is down until homeBack,
// and a pool whose hosts join at a site of its own, aws-a. The tier lists sites; the
// pool serves it only when aws-a is among them.
func failoverFleet(sites []string) Fleet {
	return Fleet{
		Hosts: []Host{{Name: "home-a", VCPU: 32, Memory: 128 * config.GiB, Site: "home", Arch: config.ArchX64,
			Joined: DefaultStart.Add(homeBack)}},
		Tiers: []TierShape{{Label: "billet-4vcpu", VCPU: 4, Memory: 16 * config.GiB, Arch: config.ArchX64,
			Sites: sites}},
		MaxVCPU:   1024,
		MaxMemory: 4096 * config.GiB,
		Pool: &PoolFleet{
			Archs:     map[config.Arch]PoolArch{config.ArchX64: {Floor: 0, Max: 2}},
			Host:      Host{VCPU: 16, Memory: 64 * config.GiB, Site: "aws-a"},
			LeadTime:  poolLead,
			Interval:  time.Minute,
			IdleAfter: 30 * time.Minute,
			Sized:     true,
		},
	}
}

// twoBursts is a burst while home is down and another after it is back, each of eight
// four-vCPU jobs: as much as the pool's two hosts hold, and as much as home's one does.
func twoBursts() (Trace, int) {
	first := Burst(21, Params{Jobs: 8, Tiers: []string{"billet-4vcpu"}})
	second := Burst(22, Params{Jobs: 8, Tiers: []string{"billet-4vcpu"}, Start: DefaultStart.Add(homeBack + 5*time.Minute)})

	for i := range second.Arrivals {
		second.Arrivals[i].RunID += 100000
	}

	trace := Trace{Arrivals: append(first.Arrivals, second.Arrivals...)}
	trace.Normalize()

	return trace, len(first.Arrivals)
}

// A TIER LISTING THE POOL'S SITE AFTER ITS OWN FAILS OVER TO IT WHILE ITS OWN IS DOWN, AND
// BACK (#1533): with home down the pool reads the tier's shortage as its demand and
// orders hosts at its own site, where the first burst runs, cold by design; once home is
// back the second burst runs there, the tier's first preference, and the pool's hosts,
// idle, are each asked to leave.
func TestATierFailsOverToThePoolsSiteWhileItsOwnIsDown(t *testing.T) {
	t.Parallel()

	trace, first := twoBursts()
	fleet := failoverFleet([]string{"home", "aws-a"})
	report := Run(t, fleet, trace, Options{DirectAssignment: true})
	keep(t, "site-failover", report)
	speaks(t, report)

	pr := report.Pool
	if len(pr.Ordered) == 0 {
		t.Fatal("the pool ordered nothing while the tier's own site was down")
	}

	back := DefaultStart.Add(homeBack)

	for i := range report.Records {
		rec := &report.Records[i]
		switch {
		case rec.StartedAt.Before(back) && (rec.Site != "aws-a" || !strings.HasPrefix(rec.Node, "pool-")):
			t.Errorf("job %d started at %s, while home was down, on %s at site %q; want a pool host at aws-a",
				rec.Seq, rec.StartedAt, rec.Node, rec.Site)
		case rec.Seq > int64(first) && (rec.Site != "home" || rec.Node != "home-a"):
			t.Errorf("job %d of the burst after home came back ran on %s at site %q; want home-a at home",
				rec.Seq, rec.Node, rec.Site)
		}
	}

	if len(pr.ReleasesAsked) != len(pr.Ordered) {
		t.Errorf("the pool ordered %d hosts and asked to release %v; once home is back each is idle and asked "+
			"to leave", len(pr.Ordered), pr.ReleasesAsked)
	}

	asksAfterIdle(t, report, fleet.Pool.IdleAfter, fleet.Pool.interval())
}

// A TIER LISTING ONLY ITS OWN SITE WAITS FOR IT: the pool's site is none of its, so the
// pool orders nothing, and the burst while home is down starts only once home is back.
func TestATierListingOnlyItsOwnSiteWaitsForIt(t *testing.T) {
	t.Parallel()

	trace, _ := twoBursts()
	report := Run(t, failoverFleet([]string{"home"}), trace, Options{DirectAssignment: true})
	keep(t, "site-wait", report)

	if why := report.unspeakable(); why != "" {
		t.Fatalf("the replay cannot speak for itself: %s", why)
	}

	if report.Pool == nil || len(report.Pool.Ordered) != 0 {
		t.Fatalf("the pool ordered %+v for a tier that lists only home; want nothing", report.Pool)
	}

	back := DefaultStart.Add(homeBack)

	for i := range report.Records {
		rec := &report.Records[i]
		if rec.Node != "home-a" || rec.StartedAt.Before(back) {
			t.Errorf("job %d started at %s on %s; want home-a, no sooner than home came back at %s",
				rec.Seq, rec.StartedAt, rec.Node, back)
		}
	}
}
