package webpush

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

func b64(t *testing.T, s string) []byte {
	t.Helper()

	b, err := base64.RawURLEncoding.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}

	return b
}

// THE ENCRYPTION IS RFC 8291'S, BYTE FOR BYTE: its section 5 example, with the sender's key and salt the
// RFC gives, encrypts to the message the RFC shows.
func TestEncryptionIsRFC8291sExample(t *testing.T) {
	t.Parallel()

	sender, err := ecdh.P256().NewPrivateKey(b64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatalf("the sender's key: %v", err)
	}
	if !bytes.Equal(sender.PublicKey().Bytes(), b64(t, `BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIg
		Dll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8`)) {
		t.Fatal("the sender's public key is not the RFC's")
	}

	sub := Subscription{Endpoint: "https://push.example.net/push/JzLQ3raZJfFBR0aqvOMsLrt54w4rJUsV",
		P256dh: b64(t, `BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcx aOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4`),
		Auth:   b64(t, "BTBZMqHH6r4Tts7J_aSIgg")}

	got, err := encrypt(sub, []byte("When I grow up, I want to be a watermelon"), sender, b64(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}

	want := b64(t, `DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml
		mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT
		pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN`)
	if !bytes.Equal(got, want) {
		t.Errorf("encrypted to\n%x\nwant RFC 8291's\n%x", got, want)
	}
}

// A MESSAGE IS REFUSED BEFORE IT IS ENCRYPTED when its device's keys are not a P-256 point and a 16-byte
// secret, or it is longer than one record holds; and two encryptions of one message share no salt or key.
func TestEncryptRefusesWhatOneRecordCannotCarry(t *testing.T) {
	t.Parallel()

	device, err := ecdh.P256().GenerateKey(randReader{})
	if err != nil {
		t.Fatalf("the device's key: %v", err)
	}
	good := Subscription{Endpoint: "https://fcm.googleapis.com/fcm/send/x", P256dh: device.PublicKey().Bytes(),
		Auth: bytes.Repeat([]byte{7}, 16)}

	for name, sub := range map[string]Subscription{
		"a short secret":    {P256dh: good.P256dh, Auth: good.Auth[:15]},
		"no point":          {P256dh: nil, Auth: good.Auth},
		"a point off P-256": {P256dh: append([]byte{4}, bytes.Repeat([]byte{1}, 64)...), Auth: good.Auth},
	} {
		if _, err := Encrypt(sub, []byte("x")); err == nil {
			t.Errorf("%s: encrypted", name)
		}
		if err := sub.Check(); err == nil {
			t.Errorf("%s: checked", name)
		}
	}

	if _, err := Encrypt(good, make([]byte, MaxPlaintext+1)); err == nil {
		t.Error("a message past one record was encrypted")
	}
	one, err := Encrypt(good, make([]byte, MaxPlaintext))
	if err != nil {
		t.Fatalf("a message of one whole record: %v", err)
	}
	if len(one) != RecordSize {
		t.Errorf("a whole record is %d bytes, want %d", len(one), RecordSize)
	}
	two, err := Encrypt(good, make([]byte, MaxPlaintext))
	if err != nil {
		t.Fatal(err)
	}
	// EACH OF THE SALT AND THE SENDER'S KEY IS FRESH, apart: one fixed is hidden by the other changing.
	if bytes.Equal(one[:saltSize], two[:saltSize]) {
		t.Error("two encryptions share a salt")
	}
	if bytes.Equal(one[headerSize-pointSize:headerSize], two[headerSize-pointSize:headerSize]) {
		t.Error("two encryptions share the sender's key")
	}
}

type randReader struct{}

func (randReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(i*31 + 7)
	}

	return len(p), nil
}

// THE VAPID TOKEN IS RFC 8292'S: an ES256 JWT whose signature is r and s raw, 64 bytes, verifying under the
// public key the header names, its audience the endpoint's origin and its expiry at most a day away.
func TestTheVAPIDTokenIsAnES256JWTForTheEndpointsOrigin(t *testing.T) {
	t.Parallel()

	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	auth, err := key.Authorization("https://Web.Push.Apple.com:443/QGuQyavXutnMH0?x=1", "mailto:ops@example.com",
		now.Add(12*time.Hour), now)
	if err != nil {
		t.Fatalf("Authorization: %v", err)
	}

	token, public, ok := strings.Cut(strings.TrimPrefix(auth, "vapid t="), ", k=")
	if !ok || !strings.HasPrefix(auth, "vapid t=") {
		t.Fatalf("the header is %q, want vapid t=..., k=...", auth)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("the token has %d parts", len(parts))
	}

	var header map[string]string
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(b64(t, parts[0]), &header); err != nil || header["alg"] != "ES256" || header["typ"] != "JWT" {
		t.Errorf("the header is %v (%v)", header, err)
	}
	if err := json.Unmarshal(b64(t, parts[1]), &claims); err != nil || claims.Aud != "https://web.push.apple.com" ||
		claims.Exp != now.Add(12*time.Hour).Unix() || claims.Sub != "mailto:ops@example.com" {
		t.Errorf("the claims are %+v (%v)", claims, err)
	}

	sig := b64(t, parts[2])
	if len(sig) != 64 {
		t.Fatalf("the signature is %d bytes, want r and s raw, 64", len(sig))
	}
	pub := b64(t, public)
	wantPub, err := key.Public()
	if err != nil || !bytes.Equal(pub, wantPub) || len(pub) != 65 || pub[0] != 4 {
		t.Fatalf("the header's key is %x, want the key's uncompressed point %x", pub, wantPub)
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), pub) //nolint:staticcheck // the test reads the point as a verifier would
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, digest[:],
		new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the signature does not verify under the key the header names")
	}

	for name, c := range map[string]struct {
		endpoint, subject string
		exp               time.Time
	}{
		"http":            {"http://web.push.apple.com/x", "mailto:a@b", now.Add(time.Hour)},
		"no host":         {"https:///x", "mailto:a@b", now.Add(time.Hour)},
		"over a day":      {"https://web.push.apple.com/x", "mailto:a@b", now.Add(25 * time.Hour)},
		"already expired": {"https://web.push.apple.com/x", "mailto:a@b", now},
		"no subject":      {"https://web.push.apple.com/x", "ops@example.com", now.Add(time.Hour)},
	} {
		if _, err := key.Authorization(c.endpoint, c.subject, c.exp, now); err == nil {
			t.Errorf("%s: authorised", name)
		}
	}
}

// A VAPID KEY READ BACK FROM ITS SCALAR IS THE SAME KEY, and a key renders redacted everywhere.
func TestAVAPIDKeyRoundTripsAndRendersRedacted(t *testing.T) {
	t.Parallel()

	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	scalar, err := key.Bytes()
	if err != nil || len(scalar) != 32 {
		t.Fatalf("the scalar is %d bytes (%v)", len(scalar), err)
	}
	back, err := ParseKey(scalar)
	if err != nil {
		t.Fatal(err)
	}
	a, errA := key.Public()
	b, errB := back.Public()
	if errA != nil || errB != nil || !bytes.Equal(a, b) {
		t.Error("the key read back is another key")
	}
	if _, err := ParseKey(make([]byte, 32)); err == nil {
		t.Error("a zero scalar was read as a key")
	}

	sub := Subscription{Endpoint: "https://x", P256dh: []byte("secret-point"), Auth: []byte("secret-auth")}
	for _, v := range []any{key, sub} {
		b, err := json.Marshal(v)
		if err != nil || strings.Contains(string(b), "secret") || !strings.Contains(string(b), "[redacted]") {
			t.Errorf("as JSON %s (%v)", b, err)
		}
		var logged bytes.Buffer
		slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "v", v)
		if strings.Contains(logged.String(), "secret") || !strings.Contains(logged.String(), "[redacted]") {
			t.Errorf("logged %s", logged.String())
		}
	}
	for _, rendered := range []string{fmt.Sprintf("%v %+v %#v %s %x %q", key, key, key, key, key, key),
		fmt.Sprintf("%v %+v %#v %s %x %q", sub, sub, sub, sub, sub, sub), fmt.Sprint([]any{key, sub}),
		fmt.Sprintf("%v", map[string]any{"k": key, "s": &sub})} {
		if strings.Contains(rendered, "secret") || strings.Contains(rendered, fmt.Sprintf("%x", scalar)) ||
			!strings.Contains(rendered, "[redacted]") {
			t.Errorf("rendered %q", rendered)
		}
	}
}

// ONLY AN HTTPS ENDPOINT ON AN ALLOWED SERVICE IS SENT TO: the exact hosts and a wildcard's hosts below it,
// never the wildcard's own domain, another port, user information, or a lookalike.
func TestOnlyAnAllowedServiceIsSentTo(t *testing.T) {
	t.Parallel()

	for endpoint, ok := range map[string]bool{
		"https://fcm.googleapis.com/fcm/send/abc":              true,
		"https://FCM.googleapis.com/fcm/send/abc":              true,
		"https://fcm.googleapis.com:443/fcm/send/abc":          true,
		"https://wns2-by3p.notify.windows.com/w/?token=x":      true,
		"https://a.b.notify.windows.com/w/":                    true,
		"https://notify.windows.com/w/":                        false,
		"https://evilnotify.windows.com/w/":                    false,
		"https://fcm.googleapis.com.evil.example/fcm/send/abc": false,
		"https://evilfcm.googleapis.com/x":                     false,
		"http://fcm.googleapis.com/fcm/send/abc":               false,
		"https://fcm.googleapis.com:8443/fcm/send/abc":         false,
		"https://user@fcm.googleapis.com/fcm/send/abc":         false,
		"https://fcm.googleapis.com/x#frag":                    false,
		"https://evil.example/x":                               false,
		"https://127.0.0.1/x":                                  false,
		"https://[::1]/x":                                      false,
		"https://[fe80::1%25.notify.windows.com]/x":            false,
		"https://xn--fcm-googleapis.com/x":                     false,
		"https://fcm.googleapis.com\u3002com/x":                false,
		"https://fcm.googleapis.com./x":                        false,
		"https://1.2.3.4/x":                                    false,
		"https://a_b.notify.windows.com/x":                     false,
		"https://\u00e9.notify.windows.com/x":                  false,
		"https://-a.notify.windows.com/x":                      false,
		"":                                                     false,
	} {
		if got := testServices.Check(endpoint) == nil; got != ok {
			t.Errorf("%q allowed %t, want %t", endpoint, got, ok)
		}
	}

	// AN EMPTY PATH IS THE ROOT: one device, one spelling, its query kept.
	if got, err := testServices.Endpoint("https://fcm.googleapis.com?id=x"); err != nil ||
		got != "https://fcm.googleapis.com/?id=x" {
		t.Errorf("an empty path is sent to as %q (%v)", got, err)
	}

	// THE ENDPOINT SENT TO IS THE ONE CHECKED, spelled once: lower case, no port.
	if got, err := testServices.Endpoint("https://FCM.GoogleAPIs.com:443/fcm/send/abc?x=1"); err != nil ||
		got != "https://fcm.googleapis.com/fcm/send/abc?x=1" {
		t.Errorf("the endpoint sent to is %q (%v)", got, err)
	}

	if (Services{}).Check("https://fcm.googleapis.com/x") == nil {
		t.Error("an empty list allowed a service")
	}
}

// testServices are a sample list of push services, in the shapes a deployment names them: exact hosts and a
// suffix. The deployment's own defaults are config's, which internal/app's tests hold to the endpoints browsers
// were measured subscribing at.
var testServices = Services{"fcm.googleapis.com", "updates.push.services.mozilla.com", "web.push.apple.com",
	"*.notify.windows.com"}

// THE REQUEST CARRIES WHAT A PUSH SERVICE READS: the encrypted body as one record, its coding, its TTL,
// urgency and topic, and the VAPID authorisation for the endpoint; anything else is refused before it is
// built, an endpoint off the list first.
func TestTheRequestCarriesWhatAPushServiceReads(t *testing.T) {
	t.Parallel()

	device, err := ecdh.P256().GenerateKey(randReader{})
	if err != nil {
		t.Fatal(err)
	}
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	m := Message{Subscription: Subscription{Endpoint: "https://fcm.googleapis.com/fcm/send/abc",
		P256dh: device.PublicKey().Bytes(), Auth: bytes.Repeat([]byte{9}, 16)}, Payload: []byte(`{"e":"finished"}`),
		TTL: time.Hour, Urgency: UrgencyHigh, Topic: "ws-0123456789abcdef"}

	req, err := Request(t.Context(), m, key, "mailto:ops@example.com", now, testServices)
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if req.Method != http.MethodPost || req.URL.String() != m.Subscription.Endpoint ||
		req.Header.Get("Content-Encoding") != "aes128gcm" || req.Header.Get("TTL") != "3600" ||
		req.Header.Get("Urgency") != "high" || req.Header.Get("Topic") != m.Topic ||
		!strings.HasPrefix(req.Header.Get("Authorization"), "vapid t=") {
		t.Errorf("the request is %s %s %v", req.Method, req.URL, req.Header)
	}
	if req.ContentLength != int64(headerSize+len(m.Payload)+1+tagSize) {
		t.Errorf("the body is %d bytes, want the payload as one record", req.ContentLength)
	}

	for name, adjust := range map[string]func(*Message){
		"an endpoint off the list":    func(m *Message) { m.Subscription.Endpoint = "https://evil.example/x" },
		"a TTL past a day":            func(m *Message) { m.TTL = 25 * time.Hour },
		"an urgency billet sends not": func(m *Message) { m.Urgency = "very-low" },
		"a topic too long":            func(m *Message) { m.Topic = strings.Repeat("a", 33) },
		"a topic not base64url":       func(m *Message) { m.Topic = "a b" },
	} {
		bad := m
		adjust(&bad)
		if _, err := Request(t.Context(), bad, key, "mailto:ops@example.com", now, testServices); err == nil {
			t.Errorf("%s: built", name)
		}
	}
}

// WHAT A PUSH SERVICE ANSWERED MEANS ONE THING FOR THE SUBSCRIPTION: a 404 or 410 forgets it, a 403 does not.
func TestAnAnswerIsReadAsTheProtocolSays(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]Outcome{201: Delivered, 200: Failed, 404: Gone, 410: Gone, 403: Refused,
		400: Refused, 413: Refused, 429: Throttled, 500: Failed, 503: Failed, 0: Failed} {
		if got := OutcomeOf(status); got != want {
			t.Errorf("%d read %d, want %d", status, got, want)
		}
	}
}
