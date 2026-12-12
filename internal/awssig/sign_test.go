package awssig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCredentialsNeverRenderTheirSecrets(t *testing.T) {
	t.Parallel()

	credentials := Credentials{
		AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret-access-key", SessionToken: "session-token",
	}
	jsonValue, err := json.Marshal(credentials)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	slog.New(slog.NewJSONHandler(&log, nil)).Info("credentials", "aws", credentials)
	outputs := []string{
		credentials.String(), fmt.Sprintf("%+v", credentials), fmt.Sprintf("%#v", credentials),
		string(jsonValue), log.String(),
	}
	for _, output := range outputs {
		if strings.Contains(output, credentials.SecretAccessKey) ||
			strings.Contains(output, credentials.SessionToken) {
			t.Fatalf("credential rendering exposed a secret: %s", output)
		}
		if !strings.Contains(output, "REDACTED") {
			t.Fatalf("credential rendering did not make redaction explicit: %s", output)
		}
	}
}

// S3 CHECKS AN UNSIGNED PAYLOAD ONLY AGAINST WHAT TLS CARRIED, so it never goes without.
func TestAnUnsignedPayloadIsOnlySentOverHTTPS(t *testing.T) {
	t.Parallel()
	creds := Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}
	plain, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://bucket.example/key", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if err := SignStream(plain, creds, "us-west-2", "s3", time.Unix(1, 0)); err == nil {
		t.Fatal("an unsigned payload was signed for plain http")
	}
	if got := plain.Header.Get("Authorization"); got != "" {
		t.Fatalf("the refused request was signed anyway: %q", got)
	}

	secure, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "https://bucket.example/key", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if err := SignStream(secure, creds, "us-west-2", "s3", time.Unix(1, 0)); err != nil {
		t.Fatalf("SignStream: %v", err)
	}
	if got := secure.Header.Get("X-Amz-Content-Sha256"); got != UnsignedPayload {
		t.Fatalf("x-amz-content-sha256 = %q", got)
	}
}

// A BODY HASHED BY ITS WRITER IS SIGNED AS SIGN SIGNS IT HELD: the same digest header and
// the same signature, so S3 checks it the same; and a digest that is not one is refused
// before anything is signed.
func TestAHashedPayloadIsSignedAsTheBodyItself(t *testing.T) {
	t.Parallel()

	creds := Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}
	body := []byte("a sealed context version")
	at := time.Unix(1_800_000_000, 0)

	request := func() *http.Request {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://127.0.0.1:9000/bucket/key",
			bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}

		r.ContentLength = int64(len(body))

		return r
	}

	held := request()
	held.Header.Set("X-Amz-Content-Sha256", SHA256Hex(body))

	if err := Sign(held, body, creds, "us-west-2", "s3", at); err != nil {
		t.Fatalf("Sign: %v", err)
	}

	hashed := request()
	if err := SignHashed(hashed, SHA256Hex(body), creds, "us-west-2", "s3", at); err != nil {
		t.Fatalf("SignHashed: %v", err)
	}

	if held.Header.Get("Authorization") != hashed.Header.Get("Authorization") ||
		hashed.Header.Get("X-Amz-Content-Sha256") != SHA256Hex(body) {
		t.Errorf("a hashed payload's signature %q is not the held body's %q", hashed.Header.Get("Authorization"),
			held.Header.Get("Authorization"))
	}

	for _, digest := range []string{"", UnsignedPayload, strings.ToUpper(SHA256Hex(body)), SHA256Hex(body)[1:]} {
		r := request()
		if err := SignHashed(r, digest, creds, "us-west-2", "s3", at); err == nil ||
			r.Header.Get("Authorization") != "" {
			t.Errorf("a digest of %q was signed", digest)
		}
	}
}

// SignCanonical IS PRESIGN'S HMAC CHAIN OVER A CANONICAL REQUEST GIVEN WHOLE: the
// signature a presigned URL carries is SignCanonical's over the canonical request Presign
// built, so the two share one chain and differ only in what they sign.
func TestSignCanonicalIsTheSignersOwnChain(t *testing.T) {
	t.Parallel()

	creds := Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	now := time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.amazonaws.com/object",
		http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	signed, err := Presign(req, creds, "us-west-2", "s3", time.Hour, now)
	if err != nil {
		t.Fatalf("Presign: %v", err)
	}

	query, err := CanonicalQuery(req.URL)
	if err != nil {
		t.Fatal(err)
	}

	canonical := strings.Join([]string{http.MethodGet, "/object", query, "host:example.amazonaws.com\n", "host",
		"UNSIGNED-PAYLOAD"}, "\n")

	got, err := SignCanonical(creds, "us-west-2", "s3", now, canonical)
	if err != nil {
		t.Fatalf("SignCanonical: %v", err)
	}

	if want := signed[strings.LastIndex(signed, "=")+1:]; got != want {
		t.Errorf("SignCanonical = %s, Presign signed %s", got, want)
	}

	if want := "20261202/us-west-2/s3/aws4_request"; Scope("us-west-2", "s3", now) != want {
		t.Errorf("Scope = %s, want %s", Scope("us-west-2", "s3", now), want)
	}

	for name, c := range map[string]Credentials{"no key id": {SecretAccessKey: "s"}, "no secret": {AccessKeyID: "a"}} {
		if _, err := SignCanonical(c, "us-west-2", "s3", now, canonical); !errors.Is(err, ErrNoCredentials) {
			t.Errorf("%s: SignCanonical = %v, want ErrNoCredentials", name, err)
		}
	}
}

// A PATH IS SIGNED AS AWS'S OWN SIGNER SIGNS IT: for every service but S3 encoded once more than it is
// sent, so an ARN sent as arn%3Aaws is signed as arn%253Aaws (botocore's canonical request for
// lambda-microvms' GetMicrovmImage, measured 2026-12-12); for S3, as it is sent; and a path of
// unreserved characters alone the same either way.
func TestAPathIsSignedAsAWSsOwnSignerSignsIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		path, service, want string
	}{
		{
			"/2025-09-09/microvm-images/arn%3Aaws%3Alambda%3Aus-west-2%3A111122223333%3Amicrovm-image%3Awoei282-i-r", "lambda",
			"/2025-09-09/microvm-images/arn%253Aaws%253Alambda%253Aus-west-2%253A111122223333%253Amicrovm-image%253Awoei282-i-r",
		},
		{"/bucket/a%3Ab", "s3", "/bucket/a%3Ab"},
		{"/2015-02-01/access-points/fsap-0123", "elasticfilesystem", "/2015-02-01/access-points/fsap-0123"},
		{"", "sts", "/"},
	} {
		u, err := url.Parse("https://example.amazonaws.com" + tc.path)
		if err != nil {
			t.Fatal(err)
		}

		if got := canonicalURI(u, tc.service); got != tc.want {
			t.Errorf("%s %s is signed as %s, want %s", tc.service, tc.path, got, tc.want)
		}
	}
}

// A REQUEST WHOSE PATH CARRIES AN IMAGE'S ARN IS SIGNED AS AWS'S OWN SIGNER SIGNS IT, through Sign and
// its service: botocore's Authorization (the AWS CLI 2.38.4's vendored botocore, SigV4Auth for
// lambda in us-west-2, fake credentials, 2026-12-12T14:12:50Z) for this exact request.
func TestAnImagesPathIsSignedAsBotocoreSignsIt(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://lambda.us-west-2.amazonaws.com/2025-09-09/microvm-images/"+
		"arn%3Aaws%3Alambda%3Aus-west-2%3A111122223333%3Amicrovm-image%3Abillet-golden-1/versions/1.0", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	creds := Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}

	if err := Sign(req, nil, creds, "us-west-2", "lambda", time.Date(2026, 12, 12, 14, 12, 50, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	const want = "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261212/us-west-2/lambda/aws4_request, " +
		"SignedHeaders=host;x-amz-date, Signature=312762dcc8d312d132e49ee81eadb74101c6732d126545738ff109d6219e1169"

	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("billet signed\n%s\nwhere botocore signed\n%s", got, want)
	}
}
