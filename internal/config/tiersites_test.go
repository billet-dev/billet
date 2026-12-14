package config

import (
	"strings"
	"testing"
)

// tierSites is validConfig declaring home and cloud, its first tier's sites as written.
func tierSites(sites string) string {
	return strings.Replace(withSites("home", "cloud"), "  - label: billet-4vcpu-ubuntu-2404",
		"  - label: billet-4vcpu-ubuntu-2404\n    "+sites, 1)
}

// A TIER'S SITES ARE DECLARED SITES IN THE ORDER IT FILLS THEM (#1541): each once, never
// beside site, never a list naming none, and the order is what a host's rank reads.
func TestATiersSitesAreDeclaredSitesInOrder(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, tierSites("sites: [home, cloud]")))
	if err != nil {
		t.Fatalf("a tier listing two declared sites was refused: %v", err)
	}

	var tier *Tier

	for i := range cfg.Tiers {
		if cfg.Tiers[i].Label == "billet-4vcpu-ubuntu-2404" {
			tier = &cfg.Tiers[i]
		}
	}

	if tier == nil {
		t.Fatal("the tier is not in the loaded config")
	}

	if !tier.AllowsSite("home") || !tier.AllowsSite("cloud") || tier.AllowsSite("lab") || tier.AllowsSite("") {
		t.Errorf("a tier listing home and cloud allows home %t, cloud %t, lab %t, no site %t",
			tier.AllowsSite("home"), tier.AllowsSite("cloud"), tier.AllowsSite("lab"), tier.AllowsSite(""))
	}

	if tier.SiteRank("home") != 0 || tier.SiteRank("cloud") != 1 || tier.SitePreferences() != 2 {
		t.Errorf("home ranks %d, cloud %d, of %d preferences; want 0, 1 of 2",
			tier.SiteRank("home"), tier.SiteRank("cloud"), tier.SitePreferences())
	}

	for name, c := range map[string]struct{ sites, says string }{
		"beside site":         {"site: home\n    sites: [home, cloud]", "sites and site both confine this tier"},
		"an empty list":       {"sites: []", "names no site; remove it"},
		"an undeclared site":  {"sites: [home, lab]", `sites[1] is "lab", which is not a declared site`},
		"a site named twice":  {"sites: [home, home]", `sites[1] names "home" again`},
		"a padded site":       {"sites: [\" home\"]", "leading or trailing whitespace"},
		"an empty entry":      {"sites: [home, \"\"]", "sites[1] names no site"},
		"a stray dash":        {"sites:\n      - home\n      -", "tiers[0].sites[1] names no site"},
		"a key with no list":  {"sites:", "tiers[0].sites must be a list of declared sites"},
		"a null":              {"sites: ~", "tiers[0].sites must be a list of declared sites"},
		"a scalar":            {"sites: home", "cannot unmarshal !!str `home` into []string"},
		"every entry comment": {"sites:\n      # - home", "tiers[0].sites must be a list of declared sites"},
	} {
		_, err := Load(writeConfig(t, tierSites(c.sites)))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: Load answered %v; want a refusal saying %q", name, err, c.says)
		}
	}
}

// A TIER NAMING NO SITE, OR ONE, IS AS IT WAS: any host, or that site's alone, each at
// one rank.
func TestATierWithoutSitesKeepsItsPlacement(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		tier    Tier
		allowed []string
		refused []string
	}{
		{Tier{}, []string{"", "home", "cloud"}, nil},
		{Tier{Site: "home"}, []string{"home"}, []string{"", "cloud"}},
	} {
		for _, s := range c.allowed {
			if !c.tier.AllowsSite(s) || c.tier.SiteRank(s) != 0 {
				t.Errorf("tier with site %q does not allow %q at rank 0", c.tier.Site, s)
			}
		}

		for _, s := range c.refused {
			if c.tier.AllowsSite(s) {
				t.Errorf("tier with site %q allows %q", c.tier.Site, s)
			}
		}

		if c.tier.SitePreferences() != 1 {
			t.Errorf("tier with site %q has %d site preferences, want 1", c.tier.Site, c.tier.SitePreferences())
		}
	}
}
