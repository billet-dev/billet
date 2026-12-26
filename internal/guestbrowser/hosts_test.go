package guestbrowser

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// A LAUNCH HELD TO A LIST OF ALLOWED HOSTS IS STARTED UNDER A POLICY THAT HOLDS IT (#1031): every
// URL blocked but its hosts' (each exactly, by its leading dot) and the verification page's, QUIC
// off, WebRTC sending no UDP but through a proxy, the engine's own policies kept, and never
// DeveloperToolsAvailability; read back as written, the same list the same bytes.
func TestALaunchsListIsItsBrowsersPolicy(t *testing.T) {
	t.Parallel()

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(base, "policies", "managed")
	me := uint32(os.Getuid())

	if err := installPolicyFor(dir, me, browserAccountID, browserAccountID,
		[]string{"www.amazon.com", "amazon.com"}); err != nil {
		t.Fatalf("installPolicyFor: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, policyFile))
	if err != nil {
		t.Fatal(err)
	}

	var policy map[string]any
	if err := json.Unmarshal(data, &policy); err != nil {
		t.Fatal(err)
	}

	list := func(key string) []string {
		var out []string

		raw, ok := policy[key].([]any)
		if !ok {
			return nil
		}

		for _, v := range raw {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}

		return out
	}

	if got := list("URLBlocklist"); !slices.Equal(got, []string{"*"}) {
		t.Errorf("URLBlocklist is %q, want every URL", got)
	}

	want := []string{VerifyPageOrigin, PasskeyPageOrigin, ".www.amazon.com", ".amazon.com"}
	for _, scheme := range appSchemes {
		want = append(want, scheme+":*")
	}

	if got := list("URLAllowlist"); !slices.Equal(got, want) {
		t.Errorf("URLAllowlist is %q, want the engine's pages, each host exactly and the apps' schemes", got)
	}

	if policy["QuicAllowed"] != false || policy["WebRtcIPHandling"] != "disable_non_proxied_udp" {
		t.Errorf("QuicAllowed is %v and WebRtcIPHandling %v, want QUIC off and no UDP but a proxy's",
			policy["QuicAllowed"], policy["WebRtcIPHandling"])
	}

	// NO ENCRYPTED CLIENT HELLO, which would hide the server name the gateway holds a tunnel to.
	if policy["EncryptedClientHelloEnabled"] != false {
		t.Errorf("EncryptedClientHelloEnabled is %v, want off", policy["EncryptedClientHelloEnabled"])
	}

	if policy["PasswordManagerEnabled"] != false || policy["RestoreOnStartup"] != float64(1) {
		t.Errorf("the engine's own policies are not kept: %v", policy)
	}

	if _, ok := policy["DeveloperToolsAvailability"]; ok {
		t.Error("the policy sets DeveloperToolsAvailability, which the engine's verification needs off")
	}

	// THE SAME LIST IS THE SAME BYTES, and a launch with none goes back to the engine's own.
	again, _, err := policyFor([]string{"www.amazon.com", "amazon.com"})
	if err != nil || !bytes.Equal(again, data) {
		t.Errorf("the same list wrote other bytes: %v", err)
	}

	if err := installPolicy(dir, me, browserAccountID, browserAccountID); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(filepath.Join(dir, policyFile)); err != nil || !bytes.Equal(data, policyBytes(t)) {
		t.Errorf("a launch with no list after one with a list wrote %q, %v", data, err)
	} else {
		for _, key := range []string{"URLBlocklist", "URLAllowlist", "QuicAllowed", "WebRtcIPHandling", "EncryptedClientHelloEnabled"} {
			if strings.Contains(string(data), key) {
				t.Errorf("a launch with no list is still held to %s", key)
			}
		}
	}
}

// A LIST THAT IS NOT EXACT NAMES IS NEVER WRITTEN AS A FILTER (#1031): a `*`, a scheme, a path, a
// port, an address-free single label, upper case, a name twice or too many would each widen
// Chrome's filters or say something else, so the launch is refused before anything is made.
func TestAListThatIsNotExactNamesIsNeverWritten(t *testing.T) {
	t.Parallel()

	tooMany := make([]string, MaxHosts+1)
	for i := range tooMany {
		tooMany[i] = strings.Repeat("a", 1+i%60) + string(rune('a'+i/60)) + ".example"
	}

	for name, hosts := range map[string][]string{
		"empty":           {},
		"a star":          {"*"},
		"a wildcard":      {"*.amazon.com"},
		"a scheme":        {"https://amazon.com"},
		"a path":          {"amazon.com/x"},
		"a port":          {"amazon.com:443"},
		"a single label":  {"amazon"},
		"upper case":      {"Amazon.com"},
		"a leading dot":   {".amazon.com"},
		"an empty label":  {"amazon..com"},
		"a hyphen ending": {"amazon-.com"},
		"twice":           {"amazon.com", "amazon.com"},
		"too many":        tooMany,
	} {
		if err := checkHosts(hosts); !errors.Is(err, ErrRequestInvalid) {
			t.Errorf("%s: checkHosts = %v, want refused", name, err)
		}

		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		if err := installPolicyFor(dir, uint32(os.Getuid()), browserAccountID, browserAccountID, hosts); err == nil {
			t.Errorf("%s: a policy was installed", name)
		}

		if _, err := os.Stat(filepath.Join(dir, policyFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a refused list left a policy file: %v", name, err)
		}
	}

	if err := checkHosts(tooMany[:MaxHosts]); err != nil {
		t.Errorf("a list of %d hosts was refused: %v", MaxHosts, err)
	}
}

// ANOTHER POLICY FILE SETTING A LIST'S POLICY OTHERWISE IS REFUSED (#1031): Chrome merges every file,
// and which of two conflicting ones wins is not the engine's to know, so an allowlist wider than the
// launch's, or QUIC on, refuses the launch; agreeing with it does not.
func TestAnotherPolicyFileWideningAListIsRefused(t *testing.T) {
	t.Parallel()

	hosts := []string{"amazon.com"}

	for name, c := range map[string]struct {
		body string
		key  string
		ok   bool
	}{
		"a wider allowlist": {`{"URLAllowlist": ["*"]}`, "URLAllowlist", false},
		"no blocklist":      {`{"URLBlocklist": []}`, "URLBlocklist", false},
		"QUIC on":           {`{"QuicAllowed": true}`, "QuicAllowed", false},
		"WebRTC's default":  {`{"WebRtcIPHandling": "default"}`, "WebRtcIPHandling", false},
		// THE SAME LIST WRITTEN WITH OTHER SPACING is refused too: the check compares bytes, which
		// refuses more than it must, never less.
		"the same list spaced otherwise": {`{"URLBlocklist": [ "*" ]}`, "URLBlocklist", false},
		"agrees":                         {`{"QuicAllowed": false}`, "", true},
		"another policy":                 {`{"HomepageLocation": "https://amazon.com"}`, "", true},
	} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(dir, "zz-local-policy"), []byte(c.body), 0o644); err != nil {
			t.Fatal(err)
		}

		err = installPolicyFor(dir, uint32(os.Getuid()), browserAccountID, browserAccountID, hosts)
		if (err == nil) != c.ok || (!c.ok && !strings.Contains(err.Error(), "sets "+c.key+" otherwise")) {
			t.Errorf("%s: installPolicyFor = %v, want accepted %v", name, err, c.ok)
		}
	}
}

// A START'S LIST REACHES THE ENGINE, and only a start carries one (#1031): a status, a stop or a
// probe naming hosts is a request the engine refuses.
func TestAStartsListReachesTheEngineAndOnlyAStartCarriesOne(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{product: "Chrome/158.0.8127.88"}

	if _, err := StartHeld(t.Context(), answering(t, f), validIdentity(), false, []string{"amazon.com"}, false, nil,
		0); err != nil {
		t.Fatalf("StartHeld: %v", err)
	}

	f.mu.Lock()
	got := slices.Clone(f.hosts)
	f.mu.Unlock()

	if !slices.Equal(got, []string{"amazon.com"}) {
		t.Errorf("the engine was asked to hold its launch to %q, want the list", got)
	}

	for name, req := range map[string]controlRequest{
		"a status": {Op: opStatus, Hosts: []string{"amazon.com"}},
		"a stop":   {Op: opStop, Launch: strings.Repeat("a", 32), Hosts: []string{"amazon.com"}},
		"a probe": {Op: opProbe, Launch: strings.Repeat("a", 32), URL: "https://amazon.com/", SignedIn: "#a",
			SignedOut: "#b", Within: 1000, Hosts: []string{"amazon.com"}},
	} {
		conn := answering(t, &fakeBrowsers{})
		if err := sendRequest(conn, req); err != nil {
			t.Fatal(err)
		}

		if _, err := readReply(bufio.NewReader(conn), expect{refusals: []Code{CodeRequestInvalid}, resetEnds: true}); !errors.Is(err, ErrRequestInvalid) {
			t.Errorf("%s naming hosts = %v, want request_invalid", name, err)
		}
	}

	// A LIST THAT IS NOT ONE IS NEVER SENT.
	if _, err := StartHeld(t.Context(), answering(t, &fakeBrowsers{}), validIdentity(), false, []string{"*"}, false, nil,
		0); !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("StartHeld of a star = %v, want refused before it was sent", err)
	}
}

// AN ENGINE THAT READS A LIST AND REFUSES IT is said so, never too old (#1031).
func TestAnEngineRefusingAListIsNotSaidTooOld(t *testing.T) {
	t.Parallel()

	_, err := StartHeld(t.Context(),
		replyFrom(t, `{"ok":false,"error":"request_invalid","field":"hosts"}`+"\n"), validIdentity(), false,
		[]string{"amazon.com"}, false, nil, 0)
	if !errors.Is(err, ErrHostsRefused) || errors.Is(err, ErrEngineTooOld) {
		t.Errorf("StartHeld refused for its list = %v, want ErrHostsRefused alone", err)
	}

	// THROUGH THE ENGINE'S OWN CONTROL SERVER, refusing the list as the engine does.
	_, err = StartHeld(t.Context(), answering(t, &fakeBrowsers{startErr: ErrHostsInvalid}), validIdentity(), false,
		[]string{"amazon.com"}, false, nil, 0)
	if !errors.Is(err, ErrHostsRefused) || errors.Is(err, ErrEngineTooOld) {
		t.Errorf("StartHeld refused by the engine's server for its list = %v, want ErrHostsRefused alone", err)
	}

	// A START THAT NAMED NO LIST is refused for none.
	if _, err := Start(t.Context(),
		replyFrom(t, `{"ok":false,"error":"request_invalid","field":"hosts"}`+"\n"), validIdentity(), nil,
		0); !errors.Is(err, ErrUnknown) {
		t.Errorf("a start with no list refused for its list = %v, want unknown", err)
	}

	// A REQUEST'S REFUSAL NAMING ANY OTHER FIELD is no refusal the engine makes.
	if _, err := StartHeld(t.Context(),
		replyFrom(t, `{"ok":false,"error":"request_invalid","field":"locale"}`+"\n"), validIdentity(), false,
		[]string{"amazon.com"}, false, nil, 0); !errors.Is(err, ErrUnknown) {
		t.Errorf("a request refused naming another field = %v, want unknown", err)
	}
}

// AN ENGINE OLDER THAN A LIST refuses the start it cannot read, and the node says the image
// predates it, never that a start went without its list (#1031).
func TestAnEngineThatCannotHoldAListIsSaidToPredateIt(t *testing.T) {
	t.Parallel()

	for _, learn := range []bool{false, true} {
		_, err := StartHeld(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n"),
			validIdentity(), learn, []string{"amazon.com"}, false, nil, 0)
		if !errors.Is(err, ErrEngineTooOld) || !errors.Is(err, ErrRequestInvalid) {
			t.Errorf("learn %v: StartHeld against an engine that cannot hold a list = %v, want ErrEngineTooOld",
				learn, err)
		}
	}
}

// policyBytes is the policy of a launch held to no list.
func policyBytes(t *testing.T) []byte {
	t.Helper()

	data, _, err := policyFor(nil)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// A LINK TO ANOTHER APP ASKS NOTHING IN ANY LAUNCH (#2452), from any site: each scheme spelled as
// Chrome reads one, lower case and with no "://", and named once.
func TestALinkToAnotherAppAsksNothing(t *testing.T) {
	t.Parallel()

	for _, hosts := range [][]string{nil, {"a.example"}} {
		data, _, err := policyFor(hosts)
		if err != nil {
			t.Fatal(err)
		}

		var written struct {
			Launches []map[string]any `json:"AutoLaunchProtocolsFromOrigins"`
		}
		if err := json.Unmarshal(data, &written); err != nil {
			t.Fatal(err)
		}

		seen := map[any]bool{}

		for _, l := range written.Launches {
			scheme, ok := l["protocol"].(string)
			if !ok || seen[scheme] || !regexp.MustCompile(`^[a-z][a-z0-9+.-]*$`).MatchString(scheme) ||
				!reflect.DeepEqual(l["allowed_origins"], []any{"*"}) {
				t.Errorf("held to %q, a link is let through as %v", hosts, l)
			}

			seen[scheme] = true
		}

		for _, scheme := range []string{"mailto", "tel", "zoommtg", "msteams", "slack"} {
			if !seen[scheme] {
				t.Errorf("held to %q, a %s link asks", hosts, scheme)
			}
		}

		// THE WEB'S OWN ARE NO APP'S: a page or a file is opened by the browser alone.
		for _, scheme := range []string{"http", "https", "file", "data", "javascript", "chrome", "blob"} {
			if seen[scheme] {
				t.Errorf("held to %q, %s is handed to an app", hosts, scheme)
			}
		}
	}
}

// WHAT TAKES A PAGE'S INPUT AND NO SCREENCAST SHOWS IS OFF IN EVERY LAUNCH (#2452), held to a list or
// not.
func TestNoLaunchPrintsOrSharesTheScreen(t *testing.T) {
	t.Parallel()

	for _, hosts := range [][]string{nil, {"a.example"}} {
		data, keys, err := policyFor(hosts)
		if err != nil {
			t.Fatal(err)
		}

		var written map[string]any
		if err := json.Unmarshal(data, &written); err != nil {
			t.Fatal(err)
		}

		for _, key := range []string{"PrintingEnabled", "ScreenCaptureAllowed"} {
			if written[key] != false || keys[key] != "false" {
				t.Errorf("held to %q, %s is written %v and read back as %q, want false", hosts, key, written[key], keys[key])
			}
		}
	}
}
