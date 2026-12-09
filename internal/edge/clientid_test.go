package edge

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/schedule"
)

// THE LARGEST ID A REGISTRATION IS GIVEN IS ONE A SCHEDULE RECORDS (#1656): a name and four
// redirects at their bounds, each byte one JSON escapes, so no client the edge admits is refused
// a schedule for the length or the bytes of its id.
func TestTheLargestRegisteredClientIDIsRecordable(t *testing.T) {
	t.Parallel()

	// THE SHORTEST HOST A REDIRECT NAMES, so the most of it is bytes JSON escapes.
	const host = "https://a/"
	redirect := host + strings.Repeat("&", maxRedirectLength-len(host))

	reg := registration{Name: strings.Repeat("<", maxClientName), Redirects: make([]string, maxRedirects)}
	for i := range reg.Redirects {
		reg.Redirects[i] = redirect
	}

	if err := checkRegistration(reg); err != nil {
		t.Fatalf("the largest registration is refused: %v", err)
	}

	id, err := registeredClientID(reg)
	if err != nil {
		t.Fatal(err)
	}

	// EVERY BYTE ESCAPED, so this is the worst case and not an ordinary one.
	body, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, registeredPrefix))
	if err != nil || strings.Count(string(body), `\u003c`) != maxClientName ||
		strings.Count(string(body), `\u0026`) != maxRedirects*(maxRedirectLength-len(host)) {
		t.Fatalf("the registration was not encoded with every byte escaped (%v): %d bytes", err, len(body))
	}

	if len(id) > maxClientIDLength || maxClientIDLength != schedule.MaxAttributionClient {
		t.Errorf("an id of %d bytes against a bound of %d the edge reads and %d a schedule records", len(id),
			maxClientIDLength, schedule.MaxAttributionClient)
	}

	if err := (schedule.Attribution{Client: id}).Check(); err != nil {
		t.Errorf("the largest registered client's id (%d bytes) is not recordable: %v", len(id), err)
	}

	if c, ok := (&Server{}).clientNamed(id); !ok || c.Name != reg.Name {
		t.Errorf("the id is not read back as its registration: %+v, %t", c, ok)
	}
}

// THE EDGE READS BACK ONLY AN ID OF THE SHAPE IT ISSUES (#1656): one carrying a line break the
// decoder would skip, or longer than a schedule records, names no client, whatever it decodes to.
func TestAClientIDNotOfTheIssuedShapeNamesNoClient(t *testing.T) {
	t.Parallel()

	id, err := registeredClientID(registration{Name: "Claude", Redirects: []string{"https://claude.ai/cb"}})
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := (&Server{}).clientNamed(id); !ok {
		t.Fatalf("an issued id %q names no client", id)
	}

	raw := strings.TrimPrefix(id, registeredPrefix)

	// A REGISTRATION PADDED WITH A MEMBER IT DOES NOT HAVE, which the decoder ignores: every byte
	// base64url, so only the bound refuses it.
	padded := registeredPrefix + base64.RawURLEncoding.EncodeToString([]byte(`{"n":"Claude","r":["https://a/"],"p":"`+
		strings.Repeat("x", maxClientIDLength)+`"}`))

	for name, forged := range map[string]string{
		"a line break inside":   registeredPrefix + raw[:4] + "\r\n" + raw[4:],
		"padded past the bound": padded,
	} {
		if _, ok := (&Server{}).clientNamed(forged); ok {
			t.Errorf("%s: an id of %d bytes names a client", name, len(forged))
		}
	}
}
