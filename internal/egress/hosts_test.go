package egress

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/guestbrowser"
)

func mustHosts(t *testing.T, hosts ...string) *Policy {
	t.Helper()

	p, err := CompileHosts(hosts)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func mustCompile(t *testing.T, allow ...string) *Policy {
	t.Helper()

	p, err := Compile(allow)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// A SESSION'S LIST IS ITS HOSTS AND NOTHING ELSE (#1031): no GitHub endpoint a workspace's list
// carries, no name below a listed one, and listed, so its guest is never open.
func TestASessionsListAdmitsItsExactHostsAlone(t *testing.T) {
	t.Parallel()

	p := mustHosts(t, "www.example.com", "example.com")

	if !p.Listed() || !p.IsHosts() || p.IsPublic() {
		t.Fatalf("a session's list is listed %t, hosts %t, public %t; want listed hosts, not public", p.Listed(),
			p.IsHosts(), p.IsPublic())
	}

	if got, want := p.Hosts(), []string{"example.com", "www.example.com"}; !slices.Equal(got, want) {
		t.Errorf("its hosts are %q, want %q", got, want)
	}

	for _, name := range []string{"example.com", "www.example.com"} {
		if !p.AllowsName(name) {
			t.Errorf("%s, listed, is not allowed", name)
		}
	}

	refused := append([]string{"api.example.com", "example.org", "wwwexample.com", "com"}, gitHubEndpointNames()...)

	for _, name := range refused {
		if p.AllowsName(name) {
			t.Errorf("%s, not listed, is allowed", name)
		}
	}

	if len(p.prefixes) > 0 || len(p.below) > 0 {
		t.Errorf("a session's list admits prefixes %v and names below %v; want neither", p.prefixes, p.below)
	}

	// A WORKSPACE'S LIST OF THE SAME NAMES IS ANOTHER POLICY: it carries GitHub's endpoints.
	if p.Same(mustCompile(t, "example.com", "www.example.com")) {
		t.Error("a session's list is the same as a workspace's list of the same names")
	}

	if Public().IsHosts() || mustCompile(t, "example.com").IsHosts() || Observe().IsHosts() {
		t.Error("a policy other than a session's list says it is one")
	}

	if Public().Hosts() != nil {
		t.Error("a public policy names hosts")
	}
}

// gitHubEndpointNames is every exact or wildcard name a workspace's list adds, as a name
// a guest could ask for.
func gitHubEndpointNames() []string {
	var names []string

	for _, raw := range mustGitHub() {
		names = append(names, strings.Replace(raw, "*.", "x.", 1))
	}

	return names
}

func mustGitHub() []string {
	p, err := Compile(nil)
	if err != nil {
		panic(err)
	}

	out := make([]string, 0, len(p.exact)+len(p.below))
	for name := range p.exact {
		out = append(out, name)
	}

	for _, suffix := range p.below {
		out = append(out, "*"+suffix)
	}

	return out
}

// A LIST THAT DOES NOT READ IS REFUSED, never compiled into less than it says nor run open.
func TestASessionsListThatDoesNotReadIsRefused(t *testing.T) {
	t.Parallel()

	tooMany := make([]string, MaxHosts+1)
	for i := range tooMany {
		tooMany[i] = "h" + strings.Repeat("a", i%50) + string(rune('a'+i%26)) + ".example.com"
	}

	for name, hosts := range map[string][]string{
		"none":             nil,
		"empty":            {},
		"an empty entry":   {"example.com", ""},
		"a wildcard":       {"*.example.com"},
		"an address":       {"203.0.113.7"},
		"a prefix":         {"203.0.113.0/24"},
		"upper case":       {"Example.com"},
		"a root dot":       {"example.com."},
		"twice":            {"example.com", "example.com"},
		"more than it may": tooMany,
		"a space":          {"example .com"},
	} {
		if p, err := CompileHosts(hosts); err == nil {
			t.Errorf("%s: compiled %v, want it refused", name, p.Hosts())
		}
	}

	ok := tooMany[:MaxHosts]
	if _, err := CompileHosts(ok); err != nil {
		t.Errorf("a list of %d hosts is refused: %v", MaxHosts, err)
	}
}

// EVERY LIST THE API ADMITS COMPILES ON THE NODE (#1031): the two grammars are written apart, the
// API's by application.ParseAllowedHost and the node's by config.ParseEgressEntry, and a list the
// first takes that the second refuses is a session admitted that fails at every launch.
func TestEveryAllowedHostTheAPIAdmitsCompilesOnTheNode(t *testing.T) {
	t.Parallel()

	if MaxHosts != application.MaxAllowedHosts || guestbrowser.MaxHosts != application.MaxAllowedHosts {
		t.Fatalf("the node takes %d allowed hosts, its engine %d and the API %d", MaxHosts, guestbrowser.MaxHosts,
			application.MaxAllowedHosts)
	}

	// THE ENGINE'S GRAMMAR TOO, which the node asks before it restores anything.
	compiles := func(host string) error {
		if _, err := CompileHosts([]string{host}); err != nil {
			return err
		}

		return guestbrowser.CheckHosts([]string{host})
	}

	seeds := []string{
		"example.com", "www.example.com", "a-b.example.co.uk", "xn--bcher-kva.example", "xn--mnchen-3ya.de",
		"sub.xn--bcher-kva.example", "0a.example", "a.b.c.d.e.f.example", "x1.io",
		strings.Repeat("a", 63) + ".example",
		strings.Repeat(strings.Repeat("a", 61)+".", 4) + "exam", // 252 bytes
	}

	for _, raw := range seeds {
		got, err := application.ParseAllowedHost(raw)
		if err != nil {
			t.Errorf("the API refuses its own seed %q: %v", raw, err)

			continue
		}

		if err := compiles(got); err != nil {
			t.Errorf("the API admits %q and the node or its engine refuses it: %v", got, err)
		}
	}

	// AND WHATEVER ELSE IT ADMITS: names drawn from the characters both grammars read.
	rng := rand.New(rand.NewPCG(1031, 1031))
	alphabet := "abcxz019-."
	admitted := 0

	for range 200000 {
		var b strings.Builder
		if rng.IntN(4) == 0 {
			b.WriteString("xn--")
		}

		for range 1 + rng.IntN(24) {
			b.WriteByte(alphabet[rng.IntN(len(alphabet))])
		}

		got, err := application.ParseAllowedHost(b.String())
		if err != nil {
			continue
		}

		admitted++

		if err := compiles(got); err != nil {
			t.Fatalf("the API admits %q and the node or its engine refuses it: %v", got, err)
		}
	}

	if admitted < 1000 {
		t.Fatalf("only %d drawn names were admitted by the API; the draw proves too little", admitted)
	}
}
