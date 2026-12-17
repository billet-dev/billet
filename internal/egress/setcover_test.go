package egress

import (
	"net/netip"
	"slices"
	"testing"
)

// A SET'S CONTENT, AS NFT 1.0.9 LISTS ONE (#2094): an address alone for a /32 and a prefix otherwise,
// adjacent prefixes kept apart (measured on billet-testenv, 2026-12-15). Its elements together cover
// a network two adjacent ones split, and a network one of them misses is not covered; what nft lists that
// billet does not read is could-not-tell.
func TestASetsContentIsReadForWhatItCovers(t *testing.T) {
	t.Parallel()

	listing := []byte(`{"nftables": [{"metainfo": {"version": "1.0.9"}}, {"set": {"family": "inet", ` +
		`"name": "refused", "table": "billet_workspace", "type": "ipv4_addr", "flags": ["interval"], "elem": ` +
		`["1.0.0.2", {"prefix": {"addr": "10.0.0.0", "len": 8}}, {"prefix": {"addr": "45.12.7.128", "len": 26}}, ` +
		`{"prefix": {"addr": "45.12.7.192", "len": 26}}]}}]}`)

	pfx := func(raw ...string) []netip.Prefix {
		out := make([]netip.Prefix, 0, len(raw))
		for _, r := range raw {
			out = append(out, netip.MustParsePrefix(r))
		}

		return out
	}

	for name, c := range map[string]struct {
		want    []netip.Prefix
		covered bool
	}{
		"each of its own":             {want: pfx("1.0.0.2/32", "10.0.0.0/8", "45.12.7.128/26"), covered: true},
		"one two adjacent ones split": {want: pfx("45.12.7.128/25"), covered: true},
		"one inside another":          {want: pfx("10.9.0.0/24"), covered: true},
		"none at all":                 {covered: true},
		"one it misses":               {want: pfx("10.0.0.0/8", "192.0.2.0/24")},
		"one wider than it holds":     {want: pfx("45.12.7.0/24")},
		"one past its last address":   {want: pfx("1.0.0.2/31")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			covered, held, err := SetCovers(listing, c.want)
			if err != nil {
				t.Fatal(err)
			}

			if covered != c.covered {
				t.Errorf("covers %v: %v, want %v", c.want, covered, c.covered)
			}

			if want := pfx("1.0.0.2/32", "10.0.0.0/8", "45.12.7.128/26", "45.12.7.192/26"); !slices.Equal(held, want) {
				t.Errorf("held %v, want %v", held, want)
			}
		})
	}

	for name, bad := range map[string]string{
		"not JSON":       `{`,
		"no set":         `{"nftables": [{"metainfo": {}}]}`,
		"two sets":       `{"nftables": [{"set": {"elem": []}}, {"set": {"elem": []}}]}`,
		"a range":        `{"nftables": [{"set": {"elem": [{"range": ["10.0.0.1", "10.0.0.3"]}]}}]}`,
		"an IPv6 prefix": `{"nftables": [{"set": {"elem": [{"prefix": {"addr": "2001:db8::", "len": 32}}]}}]}`,
		"another shape":  `{"nftables": [{"set": {"elem": [{"concat": ["10.0.0.1", "tcp"]}]}}]}`,
	} {
		if _, _, err := SetCovers([]byte(bad), nil); err == nil {
			t.Errorf("a listing with %s was read", name)
		}
	}
}
