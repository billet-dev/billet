// Package webpush is what the control plane sends a person's device when their workspace's agent finishes
// or waits for them (#519): one push message, encrypted for the subscription its browser made (RFC 8291),
// authorised by the deployment's own VAPID key (RFC 8292), and addressed only to a push service the operator
// allows. It encrypts in transit for one device, never at rest, which is internal/sealing's.
//
// A leaf of the standard library: the sender is its caller's, and the subscription's keys and the VAPID key
// are kept sealed by its caller.
package webpush

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The bounds of a push message.
const (
	// RecordSize is the one record's size, the size every push service must accept (RFC 8291, section 4).
	RecordSize = 4096
	// MaxPlaintext is the most a message may say: a record less its header, the padding delimiter and the
	// AEAD's tag.
	MaxPlaintext = RecordSize - headerSize - 1 - tagSize
	// MaxTTL is the longest a push service is asked to hold a message for a device that is away.
	MaxTTL = 24 * time.Hour
	// MaxVAPIDLifetime is the longest a VAPID token is valid, as RFC 8292 bounds it.
	MaxVAPIDLifetime = 24 * time.Hour
	// AuthSecretSize is the length of a subscription's authentication secret.
	AuthSecretSize = 16

	saltSize   = 16
	tagSize    = 16
	pointSize  = 65
	headerSize = saltSize + 4 + 1 + pointSize
)

// ErrSubscription is a subscription whose keys are not a P-256 point and a 16-byte secret.
var ErrSubscription = errors.New("webpush: the subscription's keys are not a P-256 public key and a 16-byte secret")

// Subscription is what a browser's Push API gave the page: where to send, and the keys a message is
// encrypted for. Its keys are the person's credential for that device, and render redacted.
type Subscription struct {
	Endpoint string
	// P256dh is the device's public key, an uncompressed P-256 point; Auth its 16-byte authentication secret.
	P256dh []byte
	Auth   []byte
}

// String is the subscription with its keys redacted.
func (s Subscription) String() string { return "webpush.Subscription{[redacted]}" }

// GoString is the subscription with its keys redacted.
func (s Subscription) GoString() string { return s.String() }

// Format renders the subscription redacted for every verb.
func (s Subscription) Format(f fmt.State, _ rune) { writeRedacted(f, s.String()) }

// MarshalJSON renders the subscription redacted, as encoding/json and slog's JSON handler would otherwise
// write its fields.
func (s Subscription) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

// LogValue renders the subscription redacted to slog.
func (s Subscription) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Check refuses a subscription whose keys are not a point on P-256 and a 16-byte secret.
func (s Subscription) Check() error {
	if len(s.Auth) != AuthSecretSize {
		return ErrSubscription
	}
	if _, err := ecdh.P256().NewPublicKey(s.P256dh); err != nil {
		return ErrSubscription
	}

	return nil
}

// Encrypt is plaintext as one aes128gcm record for the subscription's device (RFC 8291): its header (a
// fresh salt, the record size and a fresh ECDH public key) and the ciphertext.
func Encrypt(sub Subscription, plaintext []byte) ([]byte, error) {
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("webpush: make the message's key: %w", err)
	}
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("webpush: make the message's salt: %w", err)
	}

	return encrypt(sub, plaintext, sender, salt)
}

// encrypt is Encrypt with the sender's key and the salt given, so a test can hold it to the RFC's example.
func encrypt(sub Subscription, plaintext []byte, sender *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plaintext) > MaxPlaintext {
		return nil, fmt.Errorf("webpush: a message of %d bytes is over the %d one record holds", len(plaintext),
			MaxPlaintext)
	}
	if len(sub.Auth) != AuthSecretSize {
		return nil, ErrSubscription
	}
	device, err := ecdh.P256().NewPublicKey(sub.P256dh)
	if err != nil {
		return nil, ErrSubscription
	}

	shared, err := sender.ECDH(device)
	if err != nil {
		return nil, ErrSubscription
	}

	senderPublic := sender.PublicKey().Bytes()
	keyInfo := append(append([]byte("WebPush: info\x00"), sub.P256dh...), senderPublic...)
	ikm, err := hkdf.Key(sha256.New, shared, sub.Auth, string(keyInfo), 32)
	if err != nil {
		return nil, fmt.Errorf("webpush: derive the input key: %w", err)
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, fmt.Errorf("webpush: derive the content key: %w", err)
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, fmt.Errorf("webpush: derive the nonce: %w", err)
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, fmt.Errorf("webpush: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("webpush: %w", err)
	}

	out := make([]byte, 0, headerSize+len(plaintext)+1+tagSize)
	out = append(out, salt...)
	out = binary.BigEndian.AppendUint32(out, RecordSize)
	out = append(out, pointSize)
	out = append(out, senderPublic...)

	// ONE RECORD, ITS PADDING DELIMITER 0x02, the last record's.
	padded := append(append(make([]byte, 0, len(plaintext)+1), plaintext...), 0x02)

	return aead.Seal(out, nonce, padded, nil), nil
}

// Key is the deployment's VAPID key, an ECDSA P-256 key pair: what a push service knows the deployment's
// messages by. It renders redacted.
type Key struct{ private *ecdsa.PrivateKey }

// NewKey makes a VAPID key.
func NewKey() (Key, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Key{}, fmt.Errorf("webpush: make a VAPID key: %w", err)
	}

	return Key{private: k}, nil
}

// ParseKey reads a VAPID key from its private scalar, as Bytes wrote it.
func ParseKey(scalar []byte) (Key, error) {
	k, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), scalar)
	if err != nil {
		return Key{}, errors.New("webpush: not a P-256 private key")
	}

	return Key{private: k}, nil
}

// Bytes is the key's private scalar, which its caller seals and never writes elsewhere.
func (k Key) Bytes() ([]byte, error) {
	if k.private == nil {
		return nil, errors.New("webpush: no VAPID key")
	}

	return k.private.Bytes()
}

// Public is the key's public half as the Push API's applicationServerKey takes it: an uncompressed P-256
// point.
func (k Key) Public() ([]byte, error) {
	if k.private == nil {
		return nil, errors.New("webpush: no VAPID key")
	}

	return k.private.PublicKey.Bytes()
}

// String is the key redacted.
func (k Key) String() string { return "webpush.Key{[redacted]}" }

// GoString is the key redacted.
func (k Key) GoString() string { return k.String() }

// Format renders the key redacted for every verb.
func (k Key) Format(f fmt.State, _ rune) { writeRedacted(f, k.String()) }

// MarshalJSON renders the key redacted.
func (k Key) MarshalJSON() ([]byte, error) { return json.Marshal(k.String()) }

// LogValue renders the key redacted to slog.
func (k Key) LogValue() slog.Value { return slog.StringValue(k.String()) }

// writeRedacted writes a redacted rendering; a writer that refuses it has nothing else to be told.
func writeRedacted(w io.Writer, s string) {
	if _, err := io.WriteString(w, s); err != nil {
		return
	}
}

// Authorization is the Authorization header for a message to endpoint (RFC 8292): a JWT signed with the key,
// its audience the endpoint's origin, its subject who to contact, valid until exp, and the key's public half.
func (k Key) Authorization(endpoint, subject string, exp time.Time, now time.Time) (string, error) {
	if k.private == nil {
		return "", errors.New("webpush: no VAPID key")
	}
	host, err := dnsHost(endpoint)
	if err != nil {
		return "", err
	}
	if !exp.After(now) || exp.Sub(now) > MaxVAPIDLifetime {
		return "", fmt.Errorf("webpush: a VAPID token is valid for at most %s", MaxVAPIDLifetime)
	}
	if !strings.HasPrefix(subject, "mailto:") && !strings.HasPrefix(subject, "https://") {
		return "", errors.New("webpush: a VAPID subject is a mailto: or an https: URL")
	}

	header, err := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}{Aud: "https://" + host, Exp: exp.Unix(), Sub: subject})
	if err != nil {
		return "", err
	}

	b64 := base64.RawURLEncoding
	signing := b64.EncodeToString(header) + "." + b64.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))

	r, s, err := ecdsa.Sign(rand.Reader, k.private, digest[:])
	if err != nil {
		return "", fmt.Errorf("webpush: sign the VAPID token: %w", err)
	}
	// ES256 IS r AND s, EACH 32 BYTES BIG-ENDIAN, never the DER a Go signature marshals to (RFC 7518, 3.4).
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])

	public, err := k.Public()
	if err != nil {
		return "", err
	}

	return "vapid t=" + signing + "." + b64.EncodeToString(sig) + ", k=" + b64.EncodeToString(public), nil
}

// Urgency is how soon a device should be woken for a message (RFC 8030, section 5.3).
type Urgency string

// The urgencies billet sends.
const (
	UrgencyNormal Urgency = "normal"
	UrgencyHigh   Urgency = "high"
)

// Message is one push to one device: who it is for, what it says (encrypted before it is sent), how long a
// push service holds it, how urgent it is, and the VAPID claims it is sent under.
type Message struct {
	Subscription Subscription
	Payload      []byte
	TTL          time.Duration
	Urgency      Urgency
	// Topic, when set, replaces an undelivered message of the same topic on the push service (RFC 8030,
	// section 5.4): at most 32 base64url characters.
	Topic string
}

// Request is the request that sends m, signed with key under subject and valid for a VAPID lifetime from
// now; its endpoint must be one Allowed admits.
func Request(ctx context.Context, m Message, key Key, subject string, now time.Time, allowed Services,
) (*http.Request, error) {
	// THE ENDPOINT DIALLED IS THE ONE CHECKED, normalised once: never a spelling another layer reads as
	// another host.
	endpoint, err := allowed.Endpoint(m.Subscription.Endpoint)
	if err != nil {
		return nil, err
	}
	if m.TTL < 0 || m.TTL > MaxTTL {
		return nil, fmt.Errorf("webpush: a TTL is 0 to %s", MaxTTL)
	}
	if m.Urgency != UrgencyNormal && m.Urgency != UrgencyHigh {
		return nil, fmt.Errorf("webpush: urgency %q is not one billet sends", m.Urgency)
	}
	if m.Topic != "" && !ValidTopic(m.Topic) {
		return nil, errors.New("webpush: a topic is 1 to 32 base64url characters")
	}

	body, err := Encrypt(m.Subscription, m.Payload)
	if err != nil {
		return nil, err
	}
	auth, err := key.Authorization(endpoint, subject, now.Add(12*time.Hour), now)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("webpush: %w", err)
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.FormatInt(int64(m.TTL/time.Second), 10))
	req.Header.Set("Urgency", string(m.Urgency))
	if m.Topic != "" {
		req.Header.Set("Topic", m.Topic)
	}

	return req, nil
}

// ValidTopic says t can be a message's topic: 1 to 32 base64url characters.
func ValidTopic(t string) bool {
	if t == "" || len(t) > 32 {
		return false
	}
	for i := range len(t) {
		c := t[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}

	return true
}

// Outcome is what a push service's answer means for the subscription it was sent to (RFC 8030, section 6).
type Outcome int

// The outcomes, a closed set.
const (
	// Delivered is a 201: the push service took the message.
	Delivered Outcome = iota + 1
	// Gone is a 404 or 410: the subscription no longer exists, and is forgotten.
	Gone
	// Refused is any other 4xx, 413 and 403 among them: this message or this key was refused, and the
	// subscription is kept, since a key the push service doubts is not a device that left.
	Refused
	// Throttled is a 429: ask again later.
	Throttled
	// Failed is a 5xx or anything else: the service could not tell.
	Failed
)

// OutcomeOf reads a push service's status.
func OutcomeOf(status int) Outcome {
	switch {
	case status == http.StatusCreated:
		return Delivered
	case status == http.StatusNotFound || status == http.StatusGone:
		return Gone
	case status == http.StatusTooManyRequests:
		return Throttled
	case status >= 400 && status < 500:
		return Refused
	default:
		return Failed
	}
}

// Services is the push services the operator allows a subscription's endpoint to name: each an exact host,
// or "*." and a domain for any host below it (a service whose hosts vary by region, such as Windows'), as
// server.edge.push.services names them and internal/config checks them.
type Services []string

// ErrEndpoint is an endpoint that is not https on an allowed push service.
var ErrEndpoint = errors.New("webpush: the endpoint is not an https URL on an allowed push service")

// Check refuses an endpoint that is not an https URL whose host the services allow.
func (s Services) Check(endpoint string) error {
	_, err := s.Endpoint(endpoint)

	return err
}

// Endpoint is endpoint as billet sends to it, or ErrEndpoint: an https URL, with no user information,
// fragment or port but 443, whose host is a DNS name of ASCII letters, digits and hyphens (never an address,
// a zone or a name another layer would read as another host) that the services allow, spelled in lower case
// with no port, its path and query kept.
func (s Services) Endpoint(endpoint string) (string, error) {
	host, err := dnsHost(endpoint)
	if err != nil {
		return "", err
	}
	for _, allowed := range s {
		allowed = strings.ToLower(allowed)
		if domain, ok := strings.CutPrefix(allowed, "*."); ok {
			if strings.HasSuffix(host, "."+domain) && len(host) > len(domain)+1 {
				return normalised(endpoint, host), nil
			}

			continue
		}
		if host == allowed {
			return normalised(endpoint, host), nil
		}
	}

	return "", ErrEndpoint
}

// dnsHost is endpoint's host in lower case where endpoint is an https URL with no user information, fragment
// or port but 443, and its host is ASCII DNS labels of letters, digits and hyphens, at least two of them, the
// last not all digits; anything else is ErrEndpoint.
func dnsHost(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Fragment != "" ||
		(u.Port() != "" && u.Port() != "443") {
		return "", ErrEndpoint
	}
	host := u.Hostname()
	labels := strings.Split(host, ".")
	if len(labels) < 2 || len(host) > 253 {
		return "", ErrEndpoint
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return "", ErrEndpoint
		}
		for i := range len(l) {
			c := l[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return "", ErrEndpoint
			}
		}
	}
	if last := labels[len(labels)-1]; strings.Trim(last, "0123456789") == "" {
		return "", ErrEndpoint
	}

	return strings.ToLower(host), nil
}

// normalised is endpoint with its host spelled as host and no port: the one spelling billet sends to, signs
// for and knows a device by.
func normalised(endpoint, host string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	u.Host = host
	// AN EMPTY PATH IS THE ROOT, as a request for it says: one device, one spelling.
	if u.Path == "" && u.RawPath == "" {
		u.Path = "/"
	}

	return u.String()
}
