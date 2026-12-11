package edge

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/webauth"
)

// A TOKEN IS ITS PERSON'S OWN HAND ONLY AS BILLET'S COMMAND LINE'S (#1623), as the edge reads it
// from the token's record at each request: one minted to billet-cli through the device grant is,
// one minted to a client that registered itself is not, though both were approved for the API;
// and a session is.
func TestATokenIsItsPersonsOwnHandOnlyAsBilletsCommandLines(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	b := r.signIn()

	who := func(send func(*http.Request)) (bool, string) {
		t.Helper()

		rec := r.do(http.MethodGet, "/api/v1/x", send)

		var got struct {
			OwnHand     bool   `json:"own_hand"`
			TokenClient string `json:"token_client"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("the API answered %d %s", rec.Code, rec.Body)
		}

		return got.OwnHand, got.TokenClient
	}

	if own, _ := who(b.send); !own {
		t.Error("a session is not its person's own hand")
	}

	// ANOTHER CLIENT, approved for the API.
	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", origin+resourceAPI)

	status, tok := r.exchange(a, r.approve(b, a))
	if status != http.StatusOK || tok.Access == "" {
		t.Fatalf("another client's token: %d %+v", status, tok)
	}

	if own, named := who(bearer(tok.Access)); own || named != client {
		t.Errorf("another client's token for the API: own hand %t, client %q", own, named)
	}

	// BILLET'S COMMAND LINE, through the device grant.
	rec := r.form("/oauth/device_authorization", url.Values{"client_id": {cliClientID}}, nil)

	var d struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || d.DeviceCode == "" {
		t.Fatalf("a device grant: %d %s", rec.Code, rec.Body)
	}

	lookup := consentFields(t, r.do(http.MethodGet, "/oauth/device", b.send).Body.String())
	page := r.form("/oauth/device", url.Values{"step": {"lookup"}, "form_token": {lookup.Get("form_token")},
		"user_code": {d.UserCode}}, func(req *http.Request) { b.send(req); req.Header.Set("Origin", origin) })

	fields := consentFields(t, page.Body.String())
	fields.Set("decision", "approve")

	if rec := r.form("/oauth/device", fields, func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
	}); rec.Code >= http.StatusBadRequest {
		t.Fatalf("the device approval: %d %s", rec.Code, rec.Body)
	}

	_, cli := r.token(url.Values{"grant_type": {grantDevice}, "device_code": {d.DeviceCode},
		"client_id": {cliClientID}})
	if cli.Access == "" {
		t.Fatal("no token for billet's command line")
	}

	if own, named := who(bearer(cli.Access)); !own || named != webauth.CLIClientID {
		t.Errorf("billet's command line's token: own hand %t, client %q", own, named)
	}
}

// A DEVICE CODE'S PAGE SAYS WHERE IT WAS ASKED FROM, THREE WAYS (#1623): from another address
// than the approving browser's, it warns; from the same, it says nothing; from this host's own
// loopback (a proxy's or a tunnel's), it says it cannot tell, never that it is the same. And
// billet's command line's own consent page says what its sign-in may do.
func TestADeviceCodesPageSaysWhereItWasAskedFrom(t *testing.T) {
	t.Parallel()

	const (
		warning = "asked for from another address than this browser's"
		unsure  = "cannot tell where the code was asked from"
		power   = "resumes and fires a schedule in auto or acceptEdits"
	)

	for name, tc := range map[string]struct {
		asker         string
		warns, unsure bool
	}{
		"another address": {asker: "198.51.100.7:4000", warns: true},
		"the same":        {asker: "192.0.2.1:4000"},
		"a loopback":      {asker: "127.0.0.1:4000", unsure: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newTokenRig(t, nil)
			b := r.signIn()

			rec := r.form("/oauth/device_authorization", url.Values{"client_id": {cliClientID}},
				func(req *http.Request) { req.RemoteAddr = tc.asker })

			var d struct {
				UserCode string `json:"user_code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || d.UserCode == "" {
				t.Fatalf("a device grant: %d %s", rec.Code, rec.Body)
			}

			lookup := consentFields(t, r.do(http.MethodGet, "/oauth/device", b.send).Body.String())
			page := r.form("/oauth/device", url.Values{"step": {"lookup"}, "form_token": {lookup.Get("form_token")},
				"user_code": {d.UserCode}}, func(req *http.Request) {
				b.send(req)
				req.Header.Set("Origin", origin)
				req.RemoteAddr = "192.0.2.1:5000"
			}).Body.String()

			if got := strings.Contains(page, warning); got != tc.warns {
				t.Errorf("the page warns %t, want %t:\n%s", got, tc.warns, page)
			}

			if got := strings.Contains(page, unsure); got != tc.unsure {
				t.Errorf("the page says it cannot tell %t, want %t", got, tc.unsure)
			}

			if !strings.Contains(page, power) {
				t.Error("the device page does not say what the sign-in may do")
			}
		})
	}

	r := newTokenRig(t, nil)
	b := r.signIn()
	a := newAuthorization(t, cliClientID, "http://127.0.0.1:43210/callback", "")

	page := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), b.send)
	if body := page.Body.String(); page.Code != http.StatusOK || !strings.Contains(body, power) ||
		!strings.Contains(body, "any program on your computer") {
		t.Errorf("billet's command line's consent page: %d\n%s", page.Code, body)
	}
}
