package application

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestParseAllowedHostsKeepsExactNamesSorted(t *testing.T) {
	got, err := ParseAllowedHosts([]string{"WWW.Amazon.com", "m.media-amazon.com", "xn--bcher-kva.example"})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"m.media-amazon.com", "www.amazon.com", "xn--bcher-kva.example"}
	if !slices.Equal(got, want) {
		t.Fatalf("parsed %v, want %v", got, want)
	}

	stored, err := StoredAllowedHosts(strings.Join(got, " "))
	if err != nil || !slices.Equal(stored, want) {
		t.Fatalf("stored form read back %v, %v; want %v", stored, err, want)
	}
}

func TestParseAllowedHostRefusesWhatIsNotAnExactName(t *testing.T) {
	for _, raw := range []string{
		"", "*.amazon.com", ".amazon.com", "amazon.com.", "https://www.amazon.com", "www.amazon.com:443",
		"www.amazon.com/path", "user@www.amazon.com", "localhost", "10.0.0.1", "127.1", "0x7f000001",
		"[::1]", "::1", "bücher.example", "a_b.example", "-a.example", "a-.example", "a..example",
		strings.Repeat("a", 64) + ".example", strings.Repeat("a.", 127) + "aa",
		"foo.localhost", "printer.local", "db.internal", "nas.home.arpa", "home.arpa", "box.localdomain",
		"xn--7ba.example", "xn--abc-.example",
	} {
		if h, err := ParseAllowedHost(raw); err == nil {
			t.Errorf("%q was read as %q, want a refusal", raw, h)
		} else if raw != "" && strings.Contains(err.Error(), raw) {
			t.Errorf("the refusal of %q quotes it: %v", raw, err)
		}
	}
}

// AN ADDRESS IS REFUSED AS AN ADDRESS, in any spelling, never told to write itself as four
// numbers, which a list refuses too.
func TestAnAddressIsRefusedAsOne(t *testing.T) {
	for _, raw := range []string{"10.0.0.1", "127.1", "0x7f000001", "010.0.0.1", "127.0.0.0x1", "a.123"} {
		if _, err := ParseAllowedHost(raw); err == nil || !strings.Contains(err.Error(), "an IP address") {
			t.Errorf("%q answered %v, want it refused as an IP address", raw, err)
		}
	}

	if h, err := ParseAllowedHost("xn--bcher-kva.example"); err != nil || h != "xn--bcher-kva.example" {
		t.Errorf("a punycode host a browser writes answered %q, %v", h, err)
	}
}

func TestParseAllowedHostsBoundsTheList(t *testing.T) {
	for _, empty := range [][]string{nil, {}} {
		if _, err := ParseAllowedHosts(empty); !errors.Is(err, ErrNoHostListed) {
			t.Fatalf("%#v answered %v, want ErrNoHostListed: no list is written as none", empty, err)
		}
	}

	if _, err := ParseAllowedHosts([]string{"a.example", "A.example"}); err == nil {
		t.Fatal("a host named twice, once in capitals, was read")
	}

	many := make([]string, MaxAllowedHosts+1)
	for i := range many {
		many[i] = "h" + strconv.Itoa(i) + ".example"
	}

	if _, err := ParseAllowedHosts(many); err == nil {
		t.Fatalf("%d hosts were read; a list names at most %d", len(many), MaxAllowedHosts)
	}

	if _, err := ParseAllowedHosts(many[:MaxAllowedHosts]); err != nil {
		t.Fatalf("%d hosts were refused: %v", MaxAllowedHosts, err)
	}
}

func TestStoredAllowedHostsReadsOnlyWhatBilletWrote(t *testing.T) {
	if got, err := StoredAllowedHosts(""); err != nil || got != nil {
		t.Fatalf("an empty column read as %v, %v; want no list", got, err)
	}

	for _, stored := range []string{"b.example a.example", "a.example  b.example", " a.example", "A.example",
		"a.example a.example", "*.example"} {
		if _, err := StoredAllowedHosts(stored); !errors.Is(err, ErrStoredAllowedHosts) {
			t.Errorf("%q read with %v, want ErrStoredAllowedHosts", stored, err)
		}
	}
}

func TestAContextsListStaysWithinItsApplications(t *testing.T) {
	app := []string{"a.example", "b.example"}

	if got, err := ContextAllowedHosts(app, []string{"a.example"}); err != nil || !slices.Equal(got, []string{"a.example"}) {
		t.Fatalf("a narrower list: %v, %v", got, err)
	}

	if _, err := ContextAllowedHosts(app, []string{"a.example", "c.example"}); !errors.Is(err, ErrHostsWiden) {
		t.Fatalf("a wider list: %v, want ErrHostsWiden", err)
	}

	if got, err := ContextAllowedHosts(nil, []string{"c.example"}); err != nil || !slices.Equal(got, []string{"c.example"}) {
		t.Fatalf("a list under an application with none: %v, %v", got, err)
	}

	if got, err := ContextAllowedHosts(app, nil); err != nil || got != nil {
		t.Fatalf("no list of its own: %v, %v; want none", got, err)
	}
}

// A LIST OF NOTHING IS NEVER READ AS NO LIST, whichever list it is.
func TestAListOfNothingIsRefusedEverywhere(t *testing.T) {
	some := []string{"a.example"}

	for name, err := range map[string]error{
		"a context asking for nothing":        func() error { _, err := ContextAllowedHosts(some, []string{}); return err }(),
		"a context under an empty list":       func() error { _, err := ContextAllowedHosts([]string{}, some); return err }(),
		"a session asking for nothing":        func() error { _, err := SessionAllowedHosts(some, nil, []string{}); return err }(),
		"a session under an empty list":       func() error { _, err := SessionAllowedHosts([]string{}, nil, nil); return err }(),
		"a session of a context with nothing": func() error { _, err := SessionAllowedHosts(nil, []string{}, nil); return err }(),
	} {
		if !errors.Is(err, ErrNoHostListed) {
			t.Errorf("%s answered %v, want ErrNoHostListed", name, err)
		}
	}

	if HostsWithin([]string{}, some) {
		t.Error("a list of nothing was read as within a list")
	}
}

func TestASessionsListIsHeldToEveryListAboveIt(t *testing.T) {
	app := []string{"a.example", "b.example", "c.example"}
	ctx := []string{"b.example", "c.example", "d.example"}

	cases := []struct {
		name          string
		app, ctx, ask []string
		want          []string
		widens        bool
		disjoint      bool
	}{
		{name: "no list anywhere", want: nil},
		{name: "the application's alone", app: app, want: app},
		{name: "the context's alone", ctx: ctx, want: ctx},
		{name: "both, the hosts both name", app: app, ctx: ctx, want: []string{"b.example", "c.example"}},
		{name: "asked within both", app: app, ctx: ctx, ask: []string{"c.example"}, want: []string{"c.example"}},
		{name: "asked outside the application's", app: app, ask: []string{"d.example"}, widens: true},
		{name: "asked outside the context's", ctx: ctx, ask: []string{"a.example"}, widens: true},
		{name: "asked within the context's, outside the application's", app: app, ctx: ctx,
			ask: []string{"d.example"}, widens: true},
		{name: "asked under no list", ask: []string{"z.example"}, want: []string{"z.example"}},
		{name: "two lists naming nothing in common", app: []string{"a.example"}, ctx: []string{"d.example"},
			disjoint: true},
	}

	for _, c := range cases {
		got, err := SessionAllowedHosts(c.app, c.ctx, c.ask)

		switch {
		case c.disjoint && (!errors.Is(err, ErrHostsDisjoint) || errors.Is(err, ErrHostsWiden)):
			t.Errorf("%s: %v, %v; want ErrHostsDisjoint alone", c.name, got, err)
		case c.disjoint:
		case c.widens && !errors.Is(err, ErrHostsWiden):
			t.Errorf("%s: %v, %v; want ErrHostsWiden", c.name, got, err)
		case !c.widens && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case !c.widens && !slices.Equal(got, c.want):
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		case !c.widens && (got == nil) != (c.want == nil):
			t.Errorf("%s: no list and an empty list told apart wrongly: %#v, want %#v", c.name, got, c.want)
		}
	}
}
