//go:build linux

package firecracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// realHostsIdentity is the identity the lock-down's sessions learn from.
var realHostsIdentity = guestbrowser.Identity{
	Locale: "en-US", Languages: []string{"en-US", "en"}, Timezone: "UTC",
	Screen: guestbrowser.Size{Width: 1920, Height: 1080}, Window: guestbrowser.Size{Width: 1280, Height: 800},
	Scale: 1,
}

// A BROWSER SESSION'S LIST OF ALLOWED HOSTS HOLDS IT, IN A REAL GUEST (#1031), at both of its layers.
//
// The host's: a session restored under example.com and google.com, its engine started WITHOUT the
// list so its Chrome tries everything, reaches example.com, is refused a name the list does not
// name (its resolver answers it nothing) and an address no listed name answered (its chain resets
// the connect and records it), and its UDP to 443 on example.com's own address (a STUN request,
// QUIC's port) is refused too and recorded, since a session's list admits TCP alone.
//
// Chrome's: a second session, restored under a full workspace's egress so that nothing but its
// browser can refuse it, its engine started held to the same list, verifies its identity on its own
// loopback page (the allowlist names it), loads example.com, and is blocked by policy (Chrome's own
// ERR_BLOCKED_BY_ADMINISTRATOR, never a failed load) from an unlisted host, from a listed host's
// subdomain (www.example.com: each host exactly, never a name below it), from google.com's redirect
// to www.google.com, a host the list does not name, and from example.com's own address by its IP.
// What its policy does to a page's own requests (a fetch of an unlisted host) is logged as measured.
//
// It skips wherever requireRealBrowserHost does, and runs in its sandbox, never beside a
// production node in the host's network namespace (#1257). Its golden image's engine is this
// build's: an older one refuses a start naming hosts (ErrEngineTooOld).
func TestRealFirecrackerHoldsABrowserSessionToItsAllowedHosts(t *testing.T) {
	env, pool, ok := requireRealBrowserHost(t)
	if !ok {
		return
	}

	hosts := []string{"example.com", "google.com"}

	policy, err := egress.CompileHosts(hosts)
	if err != nil {
		t.Fatal(err)
	}

	p, snapshot, evidence := newRealBrowserGolden(t.Context(), t, env, pool, "selftest-hosts-")

	t.Run("the host's rules", func(t *testing.T) {
		s := restoreRealSessionUnder(t.Context(), t, p, env, snapshot, evidence, policy)

		realEngineCall(t.Context(), t, p, s.name, s.session, func(conn net.Conn) error {
			_, err := guestbrowser.StartLearning(t.Context(), conn, realHostsIdentity, nil, 0)

			return err
		})

		pg := s.page(t, p)
		defer pg.close()

		// THE POSITIVE CONTROL: a listed host is reached, so the refusals below are the list's.
		if outcome, took := pg.fetch(t, "https://example.com/"); outcome != "reached" {
			t.Fatalf("the session fetched its listed host: %s after %s, want reached", outcome, took)
		}

		admitted := admittedSet(t, s.name)
		if len(admitted) == 0 {
			t.Fatal("example.com loaded and its session's admitted set is empty")
		}

		listedAddr := admitted[0]

		before := egressDenied(t, s.name)

		// A NAME THE LIST DOES NOT NAME: its resolver answers nothing, so the fetch fails at once.
		if outcome, took := pg.fetch(t, "https://www.iana.org/"); outcome != "refused" {
			t.Errorf("the session fetched an unlisted name: %s after %s, want refused", outcome, took)
		}

		// AN ADDRESS NO LISTED NAME ANSWERED: refused by its chain, not timed out, and recorded.
		if outcome, took := pg.fetch(t, "https://9.9.9.9/"); outcome != "refused" {
			t.Errorf("the session fetched an unlisted address: %s after %s, want refused", outcome, took)
		}

		// UDP TO A LISTED HOST'S OWN ADDRESS ON QUIC'S PORT: a STUN request, refused and recorded. Its
		// server answers no STUN either way, so the record below is the proof, not the candidates.
		if got := pg.stunCandidates(t, listedAddr, 443); got != "0" {
			t.Errorf("a STUN request to %s:443 over UDP gathered %s server-reflexive candidates, want none", listedAddr,
				got)
		}

		if after := egressDenied(t, s.name); after < before+2 {
			t.Errorf("the session's own refusals counted %d, then %d: its chain did not refuse both", before, after)
		}

		recorded := deniedSet(t, s.name)
		for _, want := range []string{"9.9.9.9 . tcp . 443", listedAddr + " . udp . 443"} {
			if !strings.Contains(recorded, want) {
				t.Errorf("the session's refusals do not record %q:\n%s", want, recorded)
			}
		}

		s.destroy(t, p)
	})

	t.Run("its browser's policy", func(t *testing.T) {
		s := restoreRealSessionUnder(t.Context(), t, p, env, snapshot, evidence, egress.Public())

		realEngineCall(t.Context(), t, p, s.name, s.session, func(conn net.Conn) error {
			_, err := guestbrowser.StartHeld(t.Context(), conn, realHostsIdentity, true, hosts, false, nil, 0)

			return err
		})

		pg := s.page(t, p)
		defer pg.close()

		addrs, err := net.DefaultResolver.LookupNetIP(t.Context(), "ip4", "example.com")
		if err != nil || len(addrs) == 0 {
			t.Fatalf("resolve example.com on the host: %v", err)
		}

		// A PAGE'S OWN REQUEST to an unlisted host, measured: whatever Chrome's URL filters do to
		// it is logged, since the node's rules, not these, are what refuse it in a listed session.
		outcome, took := pg.fetch(t, "https://www.iana.org/")
		t.Logf("a held page's fetch of an unlisted host: %s after %s", outcome, took)

		for _, url := range []string{"https://www.iana.org/", "https://www.example.com/", "https://google.com/",
			"https://" + addrs[0].String() + "/"} {
			if outcome := pg.navigate(t, url); !strings.Contains(outcome, "ERR_BLOCKED_BY_ADMINISTRATOR") {
				t.Errorf("the held session navigated to %s and came to %q, want it blocked by policy", url, outcome)
			}
		}

		if outcome := pg.navigate(t, "https://example.com/"); !strings.HasPrefix(outcome, "https://example.com/") {
			t.Errorf("the held session navigated to example.com and came to %q", outcome)
		}

		s.destroy(t, p)
	})
}

// navigate navigates the page to url and says where it came to: Chrome's error for a navigation
// refused at once, or the page's location once it has loaded.
func (pg *realPage) navigate(t *testing.T, url string) string {
	t.Helper()

	var navigated struct {
		ErrorText string `json:"errorText"`
	}

	pg.cdp.call(t, pg.session, "Page.navigate", map[string]any{"url": url}, &navigated)

	if navigated.ErrorText != "" {
		return navigated.ErrorText
	}

	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if href := pg.eval(t, "document.readyState === 'complete' ? location.href : ''"); href != "" {
			return href
		}
	}

	return "no load within 30s"
}

// stunCandidates asks the page for a STUN binding to addr:port over UDP and answers how many
// server-reflexive candidates it gathered in three seconds.
func (pg *realPage) stunCandidates(t *testing.T, addr string, port int) string {
	t.Helper()

	var evaluated struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}

	pg.cdp.call(t, pg.session, "Runtime.evaluate", map[string]any{"expression": fmt.Sprintf(`(async () => {
  const pc = new RTCPeerConnection({iceServers: [{urls: %s}]});
  pc.createDataChannel("x");
  await pc.setLocalDescription(await pc.createOffer());
  await new Promise(r => setTimeout(r, 3000));
  const found = (pc.localDescription.sdp.match(/typ srflx/g) || []).length;
  pc.close();
  return String(found);
})()`, strconv.Quote(fmt.Sprintf("stun:%s:%d", addr, port))), "returnByValue": true, "awaitPromise": true}, &evaluated)

	return evaluated.Result.Value
}

// admittedSet is the addresses the session's names answered and its chain admits, as nft lists them.
func admittedSet(t *testing.T, key string) []string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, "nft", "-j", "list", "set", "inet", "billet_egress_routed",
		"allow_"+key).Output()
	if err != nil {
		t.Fatalf("list the session's admitted addresses: %v", err)
	}

	var listed struct {
		Nftables []struct {
			Set *struct {
				Elem []json.RawMessage `json:"elem"`
			} `json:"set"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatalf("read the session's admitted addresses: %v", err)
	}

	var addrs []string

	for _, entry := range listed.Nftables {
		if entry.Set == nil {
			continue
		}

		for _, raw := range entry.Set.Elem {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				if _, err := netip.ParseAddr(s); err == nil {
					addrs = append(addrs, s)
				}
			}
		}
	}

	return addrs
}
