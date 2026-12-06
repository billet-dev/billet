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
	} {
		if h, err := ParseAllowedHost(raw); err == nil {
			t.Errorf("%q was read as %q, want a refusal", raw, h)
		} else if raw != "" && strings.Contains(err.Error(), raw) {
			t.Errorf("the refusal of %q quotes it: %v", raw, err)
		}
	}
}

func TestParseAllowedHostsBoundsTheList(t *testing.T) {
	if _, err := ParseAllowedHosts(nil); err == nil {
		t.Fatal("an empty list was read; no list is written as none")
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

func TestASessionsListIsHeldToEveryListAboveIt(t *testing.T) {
	app := []string{"a.example", "b.example", "c.example"}
	ctx := []string{"b.example", "c.example", "d.example"}

	cases := []struct {
		name          string
		app, ctx, ask []string
		want          []string
		widens        bool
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
			widens: true},
	}

	for _, c := range cases {
		got, err := SessionAllowedHosts(c.app, c.ctx, c.ask)

		switch {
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
