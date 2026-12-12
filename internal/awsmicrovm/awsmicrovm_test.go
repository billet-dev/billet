package awsmicrovm

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awssig"
)

const (
	testID       = "microvm-0770a514-4e9f-3f6b-84f4-a2f57bab3762"
	testImage    = "arn:aws:lambda:us-west-2:701111310312:microvm-image:billet-browser"
	testEndpoint = "70d12a63-44dc-425b-6635-8b1328cf3ac0.lambda-microvm.us-west-2.on.aws"
)

// recorded is a GetMicrovm answer as Lambda wrote one (2026-12-08), nulls and fields
// billet does not read included.
const recorded = `{"addressInPeerGroup":null,"egressNetworkConnectors":["arn:aws:lambda:us-west-2:aws:network-connector:aws-network-connector:INTERNET_EGRESS"],"endpoint":"70d12a63-44dc-425b-6635-8b1328cf3ac0.lambda-microvm.us-west-2.on.aws","executionRoleArn":null,"idlePolicy":null,"imageArn":"arn:aws:lambda:us-west-2:701111310312:microvm-image:billet-browser","imageVersion":"3.0","ingressNetworkConnectors":["arn:aws:lambda:us-west-2:aws:network-connector:aws-network-connector:HTTP_INGRESS"],"kmsKeyIdentifier":null,"maximumDurationInSeconds":900,"microvmId":"microvm-0770a514-4e9f-3f6b-84f4-a2f57bab3762","peerGroupExpiresAt":null,"peerGroupId":null,"peerGroupNetworkConnectorArn":null,"startedAt":1.796718627299E9,"state":"TERMINATED","stateReason":"Success.","terminatedAt":1.796718631957E9,"terminationReasonCode":null}`

func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *atomic.Int32) {
	t.Helper()

	var n atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)

		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "/us-west-2/lambda/aws4_request") {
			t.Errorf("the request is not signed for lambda: %q", auth)
		}

		h(w, r)
	}))
	t.Cleanup(srv.Close)

	c := New("us-west-2", srv.URL, awscreds.Static(awssig.Credentials{AccessKeyID: "AKIDEXAMPLE",
		SecretAccessKey: "caller-secret"}), srv.Client())
	c.sleep = func(context.Context, time.Duration) error { return nil }

	return c, &n
}

// answering is a handler that writes body to every request.
func answering(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body) //nolint:errcheck // the client's reading is the assertion
	}
}

func refuse(w http.ResponseWriter, status int, errType, message string) {
	if errType != "" {
		w.Header().Set("X-Amzn-Errortype", errType+":http://internal.amazon.com/coral/com.amazonaws.lambda.microvms/")
	}

	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"message":%q,"resourceId":null,"resourceType":null}`, message)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func goodRun() RunInput {
	return RunInput{Image: testImage, ImageVersion: "3.0", Ingress: []string{"arn:in"}, Egress: []string{"arn:out"},
		Payload: NewHookPayload("digest"), MaximumDuration: 15 * time.Minute, ClientToken: "tok-1",
		Idle: &IdlePolicy{MaxIdle: 8 * time.Hour, Suspended: 0, AutoResume: false}}
}

// A RUN SENDS EXACTLY WHAT IT WAS GIVEN, under its client token and an idle policy that
// never suspends it, and never a role.
func TestRunSendsItsInputAndReadsTheAnswer(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   func() RunInput
		want string
	}{
		{name: "every field", in: goodRun,
			want: `{"clientToken":"tok-1","egressNetworkConnectors":["arn:out"],"idlePolicy":{"autoResumeEnabled":false,` +
				`"maxIdleDurationSeconds":28800,"suspendedDurationSeconds":0},"imageIdentifier":"` + testImage + `",` +
				`"imageVersion":"3.0","ingressNetworkConnectors":["arn:in"],"maximumDurationInSeconds":900,` +
				`"runHookPayload":"digest"}`},
		{name: "no connectors and no payload", in: func() RunInput {
			in := goodRun()
			in.Ingress, in.Egress, in.Payload = nil, nil, HookPayload{}

			return in
		}, want: `{"clientToken":"tok-1","egressNetworkConnectors":[],"idlePolicy":{"autoResumeEnabled":false,` +
			`"maxIdleDurationSeconds":28800,"suspendedDurationSeconds":0},"imageIdentifier":"` + testImage + `",` +
			`"imageVersion":"3.0","ingressNetworkConnectors":[],"maximumDurationInSeconds":900}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var sent map[string]any

			c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/2025-09-09/microvms" {
					t.Errorf("%s %s", r.Method, r.URL.Path)
				}

				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Errorf("the body is not JSON: %v", err)
				}

				_, _ = io.WriteString(w, strings.Replace(recorded, `"TERMINATED"`, `"PENDING"`, 1)) //nolint:errcheck // the client's answer is the assertion
			})

			m, err := c.Run(t.Context(), tc.in())
			if err != nil {
				t.Fatal(err)
			}

			if got := string(mustJSON(t, sent)); got != tc.want {
				t.Errorf("sent\n %s\nwant\n %s", got, tc.want)
			}

			if m.ID != testID || m.State != StatePending || m.Endpoint != testEndpoint ||
				m.MaximumDuration != 15*time.Minute || m.ImageARN != testImage || m.ImageVersion != "3.0" ||
				m.StartedAt.UnixMilli() != 1796718627299 || m.TerminatedAt.UnixMilli() != 1796718631957 ||
				m.StateReason != "Success." {
				t.Errorf("read %+v", m)
			}
		})
	}
}

// A RUN THE SERVICE WOULD NOT TAKE, OR BILLET WOULD NOT ASK, IS REFUSED BEFORE IT IS
// SENT: no version, no client token, a payload or a duration past the model's bounds,
// and an idle policy that would let Lambda suspend or resume it.
func TestARunIsCheckedBeforeItIsSent(t *testing.T) {
	t.Parallel()

	c, n := newTestClient(t, answering(recorded))

	for name, mutate := range map[string]func(*RunInput){
		"no image":            func(in *RunInput) { in.Image = "" },
		"a long image":        func(in *RunInput) { in.Image = testImage + strings.Repeat("x", 257-len(testImage)) },
		"an image not UTF-8":  func(in *RunInput) { in.Image = testImage + "\xff" },
		"a version escaped":   func(in *RunInput) { in.ImageVersion = "3\u202e" },
		"a version nbsp":      func(in *RunInput) { in.ImageVersion = "3\u00a0" },
		"a connector escaped": func(in *RunInput) { in.Egress = []string{"arn:out\u202e"} },
		"no version":          func(in *RunInput) { in.ImageVersion = "" },
		"a long version":      func(in *RunInput) { in.ImageVersion = strings.Repeat("3", 2049) },
		"a spaced version":    func(in *RunInput) { in.ImageVersion = "3 .0" },
		"no client token":     func(in *RunInput) { in.ClientToken = "" },
		"a long client token": func(in *RunInput) { in.ClientToken = strings.Repeat("t", MaxClientToken+1) },
		"a token not UTF-8":   func(in *RunInput) { in.ClientToken = "tok\xff" },
		"a long payload":      func(in *RunInput) { in.Payload = NewHookPayload(strings.Repeat("p", MaxPayload+1)) },
		"a payload not UTF-8": func(in *RunInput) { in.Payload = NewHookPayload("digest\xff") },
		"no duration":         func(in *RunInput) { in.MaximumDuration = 0 },
		"past eight hours": func(in *RunInput) {
			in.MaximumDuration, in.Idle.MaxIdle = MaxDuration+time.Second, MaxDuration+time.Second
		},
		"a fraction":             func(in *RunInput) { in.MaximumDuration = 90*time.Second + time.Millisecond },
		"eleven connectors in":   func(in *RunInput) { in.Ingress = slices.Repeat([]string{"arn:in"}, 11) },
		"eleven connectors out":  func(in *RunInput) { in.Egress = slices.Repeat([]string{"arn:out"}, 11) },
		"an empty connector in":  func(in *RunInput) { in.Ingress = []string{""} },
		"an empty connector out": func(in *RunInput) { in.Egress = []string{"arn:out", ""} },
		"no idle policy":         func(in *RunInput) { in.Idle = nil },
		"an idle resume":         func(in *RunInput) { in.Idle.AutoResume = true },
		"an idle bound short":    func(in *RunInput) { in.Idle.MaxIdle = in.MaximumDuration - time.Second },
		"a short idle":           func(in *RunInput) { in.MaximumDuration, in.Idle.MaxIdle = time.Second, 59*time.Second },
		"an idle fraction":       func(in *RunInput) { in.Idle.MaxIdle = 8*time.Hour + time.Millisecond },
		"a negative suspend":     func(in *RunInput) { in.Idle.Suspended = -time.Second },
		"a suspend fraction":     func(in *RunInput) { in.Idle.Suspended = time.Millisecond },
		"an idle past int32":     func(in *RunInput) { in.Idle.MaxIdle = (1 << 31) * time.Second },
		"a suspend past int32":   func(in *RunInput) { in.Idle.Suspended = (1 << 31) * time.Second },
		"an image by its name":   func(in *RunInput) { in.Image = "billet-browser" },
		"an image escaped":       func(in *RunInput) { in.Image = testImage + "\u202e" },
	} {
		in := goodRun()
		mutate(&in)

		if _, err := c.Run(t.Context(), in); !errors.Is(err, ErrInvalidRun) {
			t.Errorf("%s: %v", name, err)
		}
	}

	if got := n.Load(); got != 0 {
		t.Errorf("%d requests were sent", got)
	}

	in := goodRun()
	in.MaximumDuration = MaxDuration
	in.Idle.MaxIdle = MaxDuration
	in.Payload = NewHookPayload(strings.Repeat("p", MaxPayload))
	in.ClientToken = strings.Repeat("t", MaxClientToken)
	in.Image = testImage + strings.Repeat("x", 256-len(testImage))
	in.Ingress = slices.Repeat([]string{"arn:in"}, 10)

	bounds, _ := newTestClient(t, answering(strings.Replace(strings.Replace(recorded, `"maximumDurationInSeconds":900`,
		`"maximumDurationInSeconds":28800`, 1), `"imageArn":"`+testImage+`"`, `"imageArn":"`+in.Image+`"`, 1)))

	if _, err := bounds.Run(t.Context(), in); err != nil {
		t.Errorf("the bounds themselves were refused: %v", err)
	}
}

// A RUN'S INPUT NEVER RENDERS ITS PAYLOAD, whether rendered itself, written as JSON or
// held in a caller's unexported field.
func TestARunsInputRendersOnlyItsImage(t *testing.T) {
	t.Parallel()

	in := goodRun()
	in.Payload = NewHookPayload("payload-secret")

	var logged bytes.Buffer

	slog.New(slog.NewJSONHandler(&logged, nil)).Info("run", "in", in)

	want := "awsmicrovm.RunInput{image=" + testImage + " version=3.0}"

	for _, verb := range verbs {
		if rendered := fmt.Sprintf(verb, in); rendered != want {
			t.Errorf("%s rendered %q", verb, rendered)
		}
	}

	if !strings.Contains(logged.String(), `"in":"`+want+`"`) || strings.Contains(logged.String(), "secret") {
		t.Errorf("logged %s", logged.String())
	}

	if got := string(mustJSON(t, in)); got != `"`+want+`"` {
		t.Errorf("marshalled %s", got)
	}

	type record struct {
		in RunInput
		P  HookPayload
	}

	for _, rendered := range []string{fmt.Sprintf("%+v", record{in: in, P: in.Payload}),
		fmt.Sprintf("%#v", record{in: in}), string(mustJSON(t, record{in: in, P: in.Payload}))} {
		if strings.Contains(rendered, "payload-secret") {
			t.Errorf("rendered %s", rendered)
		}
	}

	if in.Payload.reveal() != "payload-secret" || (HookPayload{}).reveal() != "" {
		t.Errorf("revealed %q", in.Payload.reveal())
	}
}

// AN ID NOT IN LAMBDA'S SHAPE IS NEVER ASKED: Lambda answers it ResourceNotFound
// (measured), which would read as AWS's word about a real MicroVM.
func TestAMalformedIDIsNeverAsked(t *testing.T) {
	t.Parallel()

	c, n := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		refuse(w, http.StatusNotFound, "ResourceNotFoundException", "MicroVM not found: <invalid-microvm-id>")
	})

	for _, id := range []string{"", "bad id!", "microvm-0770A514-4e9f-3f6b-84f4-a2f57bab3762",
		testID + "/auth-token", "../" + testID, "microvm-0770a514-4e9f-3f6b-84f4-a2f57bab376"} {
		if _, err := c.Get(t.Context(), id); !errors.Is(err, ErrBadID) {
			t.Errorf("Get(%q) = %v", id, err)
		}

		if err := c.Terminate(t.Context(), id); !errors.Is(err, ErrBadID) {
			t.Errorf("Terminate(%q) = %v", id, err)
		}

		if _, err := c.AuthToken(t.Context(), id, 8080, time.Hour); !errors.Is(err, ErrBadID) {
			t.Errorf("AuthToken(%q) = %v", id, err)
		}
	}

	if got := n.Load(); got != 0 {
		t.Errorf("%d requests were sent", got)
	}
}

// verbs are the renderings a redacting value is held to.
var verbs = []string{"%v", "%+v", "%#v", "%s"}

var sentinels = []error{ErrNotFound, ErrConflict, ErrValidation, ErrAccessDenied, ErrQuota, ErrNoCapacity,
	ErrThrottled, ErrInternalError}

// A REFUSAL IS ITS STATUS AND ITS CODE, never its message; a code the model does not
// name is said as unrecognized, and only a throttle or a 5xx is asked again, three
// times in all.
func TestARefusalIsItsCodeAndNeverItsMessage(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		status  int
		header  string
		body    string
		want    error
		code    string
		retried bool
	}{
		{name: "not found, in the header", status: 404, header: "ResourceNotFoundException", want: ErrNotFound,
			code: "ResourceNotFoundException"},
		{name: "a conflict", status: 409, header: "ConflictException", want: ErrConflict, code: "ConflictException"},
		{name: "the code in the body's type", status: 400,
			body: `{"__type":"com.amazonaws.lambda#ValidationException","message":"secret-ish"}`, want: ErrValidation,
			code: "ValidationException"},
		{name: "the body's type with the header's suffix", status: 400,
			body: `{"__type":"ThrottlingException:http://internal.amazon.com/coral/com.amazonaws.lambda.microvms/"}`,
			want: ErrThrottled, code: "ThrottlingException", retried: true},
		{name: "the code in the body's code", status: 409, body: `{"code":"ConflictException","message":"m"}`,
			want: ErrConflict, code: "ConflictException"},
		{name: "an unknown code", status: 400, header: "PwnedException", code: ""},
		{name: "a throttle", status: 429, header: "ThrottlingException", want: ErrThrottled,
			code: "ThrottlingException", retried: true},
		{name: "a 429 without a code", status: 429, header: "", code: "", retried: true},
		{name: "a throttle answered 400", status: 400, header: "ThrottlingException", want: ErrThrottled,
			code: "ThrottlingException", retried: true},
		{name: "no capacity", status: 500, header: "InsufficientCapacityException",
			want: ErrNoCapacity, code: "InsufficientCapacityException", retried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, n := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.body != "" {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body) //nolint:errcheck // the client's answer is the assertion

					return
				}

				refuse(w, tc.status, tc.header, "the guest wrote this: caller-secret")
			})

			_, err := c.Get(t.Context(), testID)

			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != tc.status || apiErr.Code != tc.code {
				t.Fatalf("err = %#v", err)
			}

			for _, s := range sentinels {
				want := tc.want != nil && s.Error() == tc.want.Error()
				if errors.Is(err, s) != want {
					t.Errorf("errors.Is(%v, %v) = %t", err, s, !want)
				}
			}

			if errors.Is(err, &APIError{Status: tc.status, Code: tc.code}) && tc.code != "" {
				t.Errorf("a target with a status matched as a sentinel")
			}

			var nilTarget *APIError
			if errors.Is(err, nilTarget) {
				t.Errorf("a nil target matched")
			}

			if msg := err.Error(); strings.Contains(msg, "guest") || strings.Contains(msg, "secret") ||
				strings.Contains(msg, "Pwned") {
				t.Errorf("the error quotes the answer: %q", msg)
			}

			want := int32(1)
			if tc.retried {
				want = 3
			}

			if got := n.Load(); got != want {
				t.Errorf("asked %d times, want %d", got, want)
			}
		})
	}
}

// A RETRY WAITS A SECOND, THEN TWO, AND STOPS WHEN ITS CONTEXT ENDS; one that succeeds
// is the answer, and a redirect is never followed.
func TestARetryWaitsAndARedirectIsRefused(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	c, n := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			refuse(w, http.StatusInternalServerError, "InternalServerException", "")

			return
		}

		_, _ = io.WriteString(w, recorded) //nolint:errcheck // the client's answer is the assertion
	})

	var waits []time.Duration

	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)

		return nil
	}

	if m, err := c.Get(t.Context(), testID); err != nil || m.State != StateTerminated || n.Load() != 3 {
		t.Errorf("two 500s then an answer: %+v %v after %d", m, err, n.Load())
	}

	if !slices.Equal(waits, []time.Duration{time.Second, 2 * time.Second}) {
		t.Errorf("waited %v", waits)
	}

	stopped, asked := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		refuse(w, http.StatusTooManyRequests, "ThrottlingException", "")
	})

	ctx, cancel := context.WithCancel(t.Context())
	stopped.sleep = func(ctx context.Context, _ time.Duration) error {
		cancel()

		return sleepCtx(ctx, time.Hour)
	}

	if _, err := stopped.Get(ctx, testID); !errors.Is(err, context.Canceled) || asked.Load() != 1 {
		t.Errorf("a cancelled wait: %v after %d", err, asked.Load())
	}

	r, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusTemporaryRedirect)
	})

	if _, err := r.Run(t.Context(), goodRun()); !errors.Is(err, ErrRedirected) {
		t.Errorf("a redirect: %v", err)
	}
}

// THE CLIENT'S OWN TIMEOUT IS A DEADLINE, said as one, and not asked again.
func TestTheClientsTimeoutIsADeadline(t *testing.T) {
	t.Parallel()

	var n atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		n.Add(1)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	hc := srv.Client()
	hc.Timeout = time.Second

	c := New("us-west-2", srv.URL, awscreds.Static(awssig.Credentials{AccessKeyID: "AKID", SecretAccessKey: "s"}), hc)

	if _, err := c.Get(t.Context(), testID); !errors.Is(err, context.DeadlineExceeded) || n.Load() != 1 {
		t.Errorf("%v after %d", err, n.Load())
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"microvmId":`) //nolint:errcheck // the client's reading is the assertion
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)

	shc := slow.Client()
	shc.Timeout = time.Second

	reading := New("us-west-2", slow.URL, awscreds.Static(awssig.Credentials{AccessKeyID: "AKID", SecretAccessKey: "s"}), shc)

	if _, err := reading.Get(t.Context(), testID); !errors.Is(err, context.DeadlineExceeded) ||
		!strings.Contains(err.Error(), "reading the answer") {
		t.Errorf("a timeout while reading: %v", err)
	}
}

// A FAILURE BEFORE LAMBDA ANSWERED IS SAID BY ITS KIND, quoting nothing of it.
func TestATransportFailureIsSaidByItsKind(t *testing.T) {
	t.Parallel()

	refusing := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}}}

	c := New("us-west-2", "http://127.0.0.1:1/?secret-query", awscreds.Static(awssig.Credentials{AccessKeyID: "AKID",
		SecretAccessKey: "s"}), refusing)

	_, err := c.Get(t.Context(), testID)
	if err == nil || !strings.HasSuffix(err.Error(), "the connection was refused") || strings.Contains(err.Error(), "secret") ||
		strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("a refused connection: %v", err)
	}

	for want, cause := range map[string]error{
		"the endpoint's name did not resolve":         &net.DNSError{Err: "no such host", Name: "lambda.example"},
		"the endpoint's certificate was not verified": &tls.CertificateVerificationError{Err: errors.New("x")},
		"a transport error":                           errors.New("anything at all"),
	} {
		if got := transportClass(fmt.Errorf("wrapped: %w", cause)); got != want {
			t.Errorf("%v: %q, want %q", cause, got, want)
		}
	}

	for _, cause := range []error{x509.UnknownAuthorityError{}, x509.HostnameError{Host: "lambda.example"}} {
		if got := transportClass(fmt.Errorf("wrapped: %w", cause)); got != "the endpoint's certificate was not verified" {
			t.Errorf("%T: %q", cause, got)
		}
	}

	for _, cause := range []error{io.ErrUnexpectedEOF, io.EOF, syscall.ECONNRESET} {
		if got := transportClass(&net.OpError{Op: "read", Err: cause}); got != "the connection was reset" {
			t.Errorf("%v: %q", cause, got)
		}
	}

	if got := transportClass(&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}); got != "the connection was refused" {
		t.Errorf("a refused dial: %q", got)
	}
}

// AN ANSWER IS READ ON ITS ID AND ITS STATE: a MicroVM whose answer leaves out what its
// state does not need is still read, since TERMINATED is the one proof it is gone.
func TestAnAnswerIsReadOnItsIDAndState(t *testing.T) {
	t.Parallel()

	sparse := `{"microvmId":"` + testID + `","state":"TERMINATED","endpoint":null,"startedAt":null,` +
		`"maximumDurationInSeconds":null,"imageArn":null,"imageVersion":null,"terminatedAt":null,"stateReason":null}`

	c, _ := newTestClient(t, answering(sparse))

	m, err := c.Get(t.Context(), testID)
	if err != nil || m != (MicroVM{ID: testID, State: StateTerminated}) {
		t.Errorf("a sparse TERMINATED answer: %+v %v", m, err)
	}

	long, _ := newTestClient(t, answering(strings.Replace(recorded, `"Success."`, `"`+strings.Repeat("r", 300)+`"`, 1)))

	if m, err := long.Get(t.Context(), testID); err != nil || m.StateReason != strings.Repeat("r", 256)+"..." {
		t.Errorf("a long reason: %q %v", m.StateReason, err)
	}

	ctl, _ := newTestClient(t, answering(strings.Replace(recorded, `"Success."`,
		`"line\nbreak\u0000\u007f\u009b\u202e\u2028end"`, 1)))

	if m, err := ctl.Get(t.Context(), testID); err != nil || m.StateReason != "line break     end" {
		t.Errorf("a reason with control characters: %q %v", m.StateReason, err)
	}

	cut, _ := newTestClient(t, answering(strings.Replace(recorded, `"Success."`, `"`+strings.Repeat("r", 255)+`é tail"`, 1)))

	if m, err := cut.Get(t.Context(), testID); err != nil || m.StateReason != strings.Repeat("r", 255)+"..." {
		t.Errorf("a reason cut inside a rune: %q %v", m.StateReason, err)
	}
}

// A FIELD OUT OF LAMBDA'S SHAPE IS NEVER KEPT. On a MicroVM ending or gone it is left
// empty, and the MicroVM is still read TERMINATED; on one that is not, it is
// could-not-tell, refused beside the MicroVM's id, never read as no endpoint yet.
func TestAFieldOutOfShapeIsDroppedOnlyAtTheEnd(t *testing.T) {
	t.Parallel()

	live := strings.Replace(recorded, `"TERMINATED"`, `"RUNNING"`, 1)
	longARN := testImage + strings.Repeat("x", 2049-len(testImage))

	for _, state := range []State{StatePending, StateRunning, StateSuspending, StateSuspended} {
		at := strings.Replace(recorded, `"TERMINATED"`, `"`+string(state)+`"`, 1)

		for name, answer := range map[string]string{
			"an endpoint elsewhere": strings.Replace(at, testEndpoint, "attacker.example", 1),
			"another region":        strings.Replace(at, "lambda-microvm.us-west-2", "lambda-microvm.us-east-1", 1),
			"an endpoint object":    strings.Replace(at, `"`+testEndpoint+`"`, `{"host":"x"}`, 1),
			"a spaced version":      strings.Replace(at, `"imageVersion":"3.0"`, `"imageVersion":"3 .0"`, 1),
			"a version escaped":     strings.Replace(at, `"imageVersion":"3.0"`, `"imageVersion":"3\u001b[2J"`, 1),
			"a version number":      strings.Replace(at, `"imageVersion":"3.0"`, `"imageVersion":3`, 1),
			"an image elsewhere":    strings.Replace(at, testImage, "arn:aws:s3:::bucket", 1),
			"an image escaped":      strings.Replace(at, testImage, testImage+`\u202e`, 1),
			"an image too long":     strings.Replace(at, testImage, longARN, 1),
			"a maximum of zero":     strings.Replace(at, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":0`, 1),
			"a fractional maximum":  strings.Replace(at, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":900.5`, 1),
			"a maximum string":      strings.Replace(at, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":"900"`, 1),
		} {
			c, _ := newTestClient(t, answering(answer))

			if m, err := c.Get(t.Context(), testID); !errors.Is(err, ErrBadAnswer) || m != (MicroVM{ID: testID}) {
				t.Errorf("a %s MicroVM's %s: %+v %v", state, name, m, err)
			}
		}
	}

	// The bounds themselves are in shape.
	widest, _ := newTestClient(t, answering(strings.Replace(live, testImage, testImage+strings.Repeat("x", 2048-len(testImage)), 1)))

	if m, err := widest.Get(t.Context(), testID); err != nil || len(m.ImageARN) != 2048 {
		t.Errorf("a live MicroVM's 2048-byte image: %d %v", len(m.ImageARN), err)
	}

	// Another MicroVM's answer, out of shape too, names no id of this one's.
	other := strings.Replace(strings.Replace(live, testID, "microvm-00000000-0000-0000-0000-000000000000", 1),
		testEndpoint, "attacker.example", 1)
	oc, _ := newTestClient(t, answering(other))

	if m, err := oc.Get(t.Context(), testID); !errors.Is(err, ErrBadAnswer) || m != (MicroVM{}) {
		t.Errorf("another MicroVM's answer, out of shape: %+v %v", m, err)
	}

	for name, answer := range map[string]string{
		"an empty endpoint": strings.Replace(live, `"endpoint":"`+testEndpoint+`"`, `"endpoint":""`, 1),
		"a null endpoint":   strings.Replace(live, `"endpoint":"`+testEndpoint+`"`, `"endpoint":null`, 1),
		"no endpoint":       strings.Replace(live, `"endpoint":"`+testEndpoint+`",`, "", 1),
		"a start string":    strings.Replace(live, `"startedAt":1.796718627299E9`, `"startedAt":"2026-12-08T08:30:27Z"`, 1),
		"a reason object":   strings.Replace(live, `"stateReason":"Success."`, `"stateReason":{"x":1}`, 1),
	} {
		c, _ := newTestClient(t, answering(answer))

		if m, err := c.Get(t.Context(), testID); err != nil || m.State != StateRunning {
			t.Errorf("a live MicroVM's %s: %+v %v", name, m, err)
		}
	}

	for name, tc := range map[string]struct {
		answer string
		check  func(MicroVM) bool
	}{
		"ending, an endpoint elsewhere": {strings.Replace(strings.Replace(recorded, testEndpoint, "attacker.example", 1),
			`"TERMINATED"`, `"TERMINATING"`, 1), func(m MicroVM) bool { return m.Endpoint == "" && m.State == StateTerminating }},
		"an endpoint elsewhere": {strings.Replace(recorded, testEndpoint, "attacker.example", 1),
			func(m MicroVM) bool { return m.Endpoint == "" }},
		"an endpoint suffixed": {strings.Replace(recorded, testEndpoint, testEndpoint+".attacker.example", 1),
			func(m MicroVM) bool { return m.Endpoint == "" }},
		"an endpoint prefixed": {strings.Replace(recorded, testEndpoint, "attacker.example."+testEndpoint, 1),
			func(m MicroVM) bool { return m.Endpoint == "" }},
		"another region": {strings.Replace(recorded, "lambda-microvm.us-west-2", "lambda-microvm.us-east-1", 1),
			func(m MicroVM) bool { return m.Endpoint == "" }},
		"an empty endpoint": {strings.Replace(recorded, `"endpoint":"`+testEndpoint+`"`, `"endpoint":""`, 1),
			func(m MicroVM) bool { return m.Endpoint == "" }},
		"a start of zero": {strings.Replace(recorded, `"startedAt":1.796718627299E9`, `"startedAt":0`, 1),
			func(m MicroVM) bool { return m.StartedAt.IsZero() }},
		"a start past range": {strings.Replace(recorded, `"startedAt":1.796718627299E9`, `"startedAt":1e300`, 1),
			func(m MicroVM) bool { return m.StartedAt.IsZero() }},
		"an end of zero": {strings.Replace(recorded, `"terminatedAt":1.796718631957E9`, `"terminatedAt":0`, 1),
			func(m MicroVM) bool { return m.TerminatedAt.IsZero() }},
		"a maximum of zero": {strings.Replace(recorded, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":0`, 1),
			func(m MicroVM) bool { return m.MaximumDuration == 0 }},
		"a maximum past 8 h": {strings.Replace(recorded, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":28801`, 1),
			func(m MicroVM) bool { return m.MaximumDuration == 0 }},
		"an image elsewhere": {strings.Replace(recorded, testImage, "arn:aws:s3:::bucket", 1),
			func(m MicroVM) bool { return m.ImageARN == "" }},
		"an image prefixed": {strings.Replace(recorded, testImage, "x"+testImage, 1),
			func(m MicroVM) bool { return m.ImageARN == "" }},
		"a spaced version": {strings.Replace(recorded, `"imageVersion":"3.0"`, `"imageVersion":"3 .0"`, 1),
			func(m MicroVM) bool { return m.ImageVersion == "" }},
		"a long version": {strings.Replace(recorded, `"imageVersion":"3.0"`, `"imageVersion":"`+strings.Repeat("3", 2049)+`"`, 1),
			func(m MicroVM) bool { return m.ImageVersion == "" }},
		"a long image": {strings.Replace(recorded, testImage, testImage+strings.Repeat("x", 2049-len(testImage)), 1),
			func(m MicroVM) bool { return m.ImageARN == "" }},
		"an image escaped": {strings.Replace(recorded, testImage, testImage+`\u001b[2J`, 1),
			func(m MicroVM) bool { return m.ImageARN == "" }},
		"an endpoint object": {strings.Replace(recorded, `"`+testEndpoint+`"`, `{"host":"x"}`, 1),
			func(m MicroVM) bool { return m.Endpoint == "" }},
		"a maximum string": {strings.Replace(recorded, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":"900"`, 1),
			func(m MicroVM) bool { return m.MaximumDuration == 0 }},
		"a start string": {strings.Replace(recorded, `"startedAt":1.796718627299E9`, `"startedAt":"2026-12-08T08:30:27Z"`, 1),
			func(m MicroVM) bool { return m.StartedAt.IsZero() }},
		"a version number": {strings.Replace(recorded, `"imageVersion":"3.0"`, `"imageVersion":3`, 1),
			func(m MicroVM) bool { return m.ImageVersion == "" }},
		"a reason object": {strings.Replace(recorded, `"stateReason":"Success."`, `"stateReason":{"x":1}`, 1),
			func(m MicroVM) bool { return m.StateReason == "" }},
	} {
		c, _ := newTestClient(t, answering(tc.answer))

		m, err := c.Get(t.Context(), testID)
		if err != nil || !m.State.terminal() || m.ID != testID || !tc.check(m) {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}
}

// A FIELD THAT IS THERE IS HELD TO LAMBDA'S SHAPE, and an answer with one outside it is
// could-not-tell: no id, an id not this one's or not in shape, or no state it names.
func TestAnAnswerNotInLambdasShapeIsRefused(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]string{
		"not JSON":         "<html>",
		"an unknown state": strings.Replace(recorded, `"TERMINATED"`, `"ZOMBIE"`, 1),
		"no state":         strings.Replace(recorded, `"state":"TERMINATED",`, "", 1),
		"another id":       strings.Replace(recorded, testID, "microvm-00000000-0000-0000-0000-000000000000", 1),
		"a malformed id":   strings.Replace(recorded, testID, "i-0123", 1),
	} {
		c, _ := newTestClient(t, answering(answer))

		if m, err := c.Get(t.Context(), testID); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}

	bigRefusal, asked := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		refuse(w, http.StatusServiceUnavailable, "ThrottlingException", strings.Repeat("p", maxBody))
	})

	if _, err := bigRefusal.Get(t.Context(), testID); !errors.Is(err, ErrThrottled) || asked.Load() != 3 {
		t.Errorf("a refusal over the bound: %v after %d", err, asked.Load())
	}

	huge, _ := newTestClient(t, answering(`{"microvmId":"`+testID+`","pad":"`+strings.Repeat("p", maxBody)+`"}`))

	if _, err := huge.Get(t.Context(), testID); !errors.Is(err, ErrBadAnswer) || !strings.Contains(err.Error(), "over 1048576 bytes") {
		t.Errorf("an answer over the bound: %v", err)
	}
}

// A RUN'S ANSWER REFUSED FOR ITS SHAPE KEEPS THE ID IT NAMED: the run may be there. One
// naming another image, version or maximum is another run's, ErrNotThisRun beside its
// id, which is looked up and never adopted.
func TestARefusedRunAnswerKeepsItsID(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, answering(strings.Replace(recorded, `"TERMINATED"`, `"ZOMBIE"`, 1)))

	if m, err := c.Run(t.Context(), goodRun()); !errors.Is(err, ErrBadAnswer) || m != (MicroVM{ID: testID}) {
		t.Errorf("%+v %v", m, err)
	}

	bad, _ := newTestClient(t, answering(strings.Replace(recorded, testID, "i-0123", 1)))

	if m, err := bad.Run(t.Context(), goodRun()); !errors.Is(err, ErrBadAnswer) || m != (MicroVM{}) {
		t.Errorf("an answer with no id: %+v %v", m, err)
	}

	// Another run's answer keeps its id: the MicroVM is real, to be looked up, and is
	// not adopted. Its fields count in whatever shape, though one ending reads without
	// them.
	for name, answer := range map[string]string{
		"another version":           strings.Replace(recorded, `"imageVersion":"3.0"`, `"imageVersion":"4.0"`, 1),
		"another version, spaced":   strings.Replace(recorded, `"imageVersion":"3.0"`, `"imageVersion":"4.0 "`, 1),
		"another maximum":           strings.Replace(recorded, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":901`, 1),
		"another maximum, too long": strings.Replace(recorded, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":99999`, 1),
		"another image":             strings.Replace(recorded, testImage, strings.Replace(testImage, "billet-browser", "other", 1), 1),
	} {
		other, _ := newTestClient(t, answering(answer))

		if m, err := other.Run(t.Context(), goodRun()); !errors.Is(err, ErrNotThisRun) || m != (MicroVM{ID: testID}) {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}

	// IDENTITY BEFORE SHAPE: another run's answer, out of shape too, is said another run's,
	// and a field of another type naming it counts.
	for name, answer := range map[string]string{
		"another version, live and out of shape": strings.Replace(strings.Replace(strings.Replace(recorded, `"TERMINATED"`,
			`"RUNNING"`, 1), testEndpoint, "attacker.example", 1), `"imageVersion":"3.0"`, `"imageVersion":"4.0"`, 1),
		"a version of another type": strings.Replace(recorded, `"imageVersion":"3.0"`, `"imageVersion":4`, 1),
		"an image of another type":  strings.Replace(recorded, `"imageArn":"`+testImage+`"`, `"imageArn":123`, 1),
	} {
		other, _ := newTestClient(t, answering(answer))

		if m, err := other.Run(t.Context(), goodRun()); !errors.Is(err, ErrNotThisRun) || m != (MicroVM{ID: testID}) {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}

	// An answer naming nothing but its id and state is this run's: nothing in it says it
	// is another's.
	sparse, _ := newTestClient(t, answering(`{"microvmId":"`+testID+`","state":"PENDING","imageVersion":""}`))

	if m, err := sparse.Run(t.Context(), goodRun()); err != nil || m != (MicroVM{ID: testID, State: StatePending}) {
		t.Errorf("a sparse answer: %+v %v", m, err)
	}

	// Its maximum written as a float is the same maximum.
	float, _ := newTestClient(t, answering(strings.Replace(recorded, `"maximumDurationInSeconds":900`,
		`"maximumDurationInSeconds":9e2`, 1)))

	if m, err := float.Run(t.Context(), goodRun()); err != nil || m.MaximumDuration != 15*time.Minute {
		t.Errorf("a maximum written 9e2: %+v %v", m, err)
	}
}

// AN ERROR AFTER A RUN WAS SENT IS NEVER "NOT SENT": a caller that read it so would let
// its token go while a MicroVM may run.
func TestASentRunIsNeverSaidUnsent(t *testing.T) {
	t.Parallel()

	for name, h := range map[string]http.HandlerFunc{
		"a validation": func(w http.ResponseWriter, _ *http.Request) {
			refuse(w, http.StatusBadRequest, "ValidationException", "")
		},
		"a conflict": func(w http.ResponseWriter, _ *http.Request) {
			refuse(w, http.StatusConflict, "ConflictException", "")
		},
		"5xx three times": func(w http.ResponseWriter, _ *http.Request) {
			refuse(w, http.StatusInternalServerError, "InternalServerException", "")
		},
		"a redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example/", http.StatusTemporaryRedirect)
		},
		"an answer out of shape": answering(strings.Replace(recorded, `"TERMINATED"`, `"ZOMBIE"`, 1)),
		"another run's answer":   answering(strings.Replace(recorded, `"imageVersion":"3.0"`, `"imageVersion":"4.0"`, 1)),
	} {
		c, n := newTestClient(t, h)

		if _, err := c.Run(t.Context(), goodRun()); err == nil || errors.Is(err, ErrInvalidRun) || n.Load() == 0 {
			t.Errorf("%s: %v after %d", name, err, n.Load())
		}
	}
}

func item(id string) string { return itemOf(id, testImage, "3.0") }

func itemOf(id, image, version string) string {
	return `{"imageArn":"` + image + `","imageVersion":"` + version + `","microvmId":"` + id +
		`","peerGroupId":null,"startedAt":1.796718627299E9,"state":"RUNNING"}`
}

func idAt(i int) string { return fmt.Sprintf("microvm-%08x-0000-0000-0000-000000000000", i) }

// A LISTING IS EVERY PAGE OF THE ONE IMAGE VERSION IT ASKED FOR.
func TestAListingIsEveryPageOfItsImageVersion(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/2025-09-09/microvms" || q.Get("imageIdentifier") != testImage ||
			q.Get("imageVersion") != "3.0" || q.Get("maxResults") != "50" {
			t.Errorf("%s %s", r.Method, r.URL)
		}

		// The second page repeats the first's last item, as a page token kept as an
		// offset would under churn: it is kept once.
		switch q.Get("nextToken") {
		case "":
			// A key of another case names nothing: the page goes on.
			_, _ = io.WriteString(w, `{"items":[`+item(idAt(1))+`,`+item(idAt(2))+`],"nextToken":"p2","NextToken":null}`) //nolint:errcheck // the answer is the assertion
		case "p2":
			_, _ = io.WriteString(w, `{"items":[`+item(idAt(2))+`,`+item(idAt(3))+`],"nextToken":null}`) //nolint:errcheck // the answer is the assertion
		default:
			t.Errorf("token %q", q.Get("nextToken"))
		}
	})

	all, err := c.List(t.Context(), testImage, "3.0")
	if err != nil {
		t.Fatal(err)
	}

	ids := make([]string, 0, len(all))
	for _, m := range all {
		ids = append(ids, m.ID)

		if m.Endpoint != "" || m.State != StateRunning || m.ImageARN != testImage || m.ImageVersion != "3.0" {
			t.Errorf("listed %+v", m)
		}
	}

	if !slices.Equal(ids, []string{idAt(1), idAt(2), idAt(3)}) {
		t.Errorf("listed %v", ids)
	}
}

// A LISTING IS NEVER SHORT: an item of another image or version, a page past its size,
// an id twice, a page token again or a refused page is an error, never what was read.
func TestAListingIsEveryPageOrAnError(t *testing.T) {
	t.Parallel()

	fifty := make([]string, 51)
	for i := range fifty {
		fifty[i] = item(idAt(i))
	}

	for _, tc := range []struct {
		name  string
		page  func(token string) string
		want  error
		asked int32
	}{
		{name: "no items", page: func(string) string { return `{"nextToken":null}` }, want: ErrBadAnswer, asked: 1},
		{name: "a page of 51", page: func(string) string { return `{"items":[` + strings.Join(fifty, ",") + `]}` },
			want: ErrBadAnswer, asked: 1},
		{name: "another version", page: func(string) string { return `{"items":[` + itemOf(idAt(1), testImage, "4.0") + `]}` },
			want: ErrBadAnswer, asked: 1},
		{name: "another image", page: func(string) string {
			return `{"items":[` + itemOf(idAt(1), strings.Replace(testImage, "billet-browser", "other", 1), "3.0") + `]}`
		}, want: ErrBadAnswer, asked: 1},
		{name: "an item with no image", page: func(string) string {
			return `{"items":[{"microvmId":"` + idAt(1) + `","state":"RUNNING"}]}`
		}, want: ErrBadAnswer, asked: 1},
		{name: "an id twice", page: func(string) string { return `{"items":[` + item(idAt(1)) + `,` + item(idAt(1)) + `]}` },
			want: ErrBadAnswer, asked: 1},
		{name: "a bad item", page: func(string) string { return `{"items":[` + item("i-0123") + `]}` },
			want: ErrBadAnswer, asked: 1},
		{name: "a token repeated", page: func(string) string { return `{"items":[],"nextToken":"same"}` },
			want: ErrBadAnswer, asked: 2},
		{name: "a pager that does not advance", page: func(tok string) string {
			return `{"items":[` + item(idAt(1)) + `],"nextToken":"n` + tok + `"}`
		}, want: ErrBadAnswer, asked: 2},
		{name: "a token of another type", page: func(string) string { return `{"items":[],"nextToken":5}` },
			want: ErrBadAnswer, asked: 1},
		{name: "items of another type", page: func(string) string { return `{"items":{"a":1}}` },
			want: ErrBadAnswer, asked: 1},
		{name: "a token cycle", page: func(tok string) string {
			next := map[string]string{"": "a", "a": "b", "b": "a"}[tok]

			return `{"items":[],"nextToken":"` + next + `"}`
		}, want: ErrBadAnswer, asked: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, n := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, tc.page(r.URL.Query().Get("nextToken"))) //nolint:errcheck // the answer is the assertion
			})

			if all, err := c.List(t.Context(), testImage, "3.0"); !errors.Is(err, tc.want) || all != nil ||
				n.Load() != tc.asked {
				t.Errorf("listed %d: %v after %d", len(all), err, n.Load())
			}
		})
	}

	endless, n := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"items":[],"nextToken":"n`+r.URL.Query().Get("nextToken")+`"}`) //nolint:errcheck // the answer is the assertion
	})

	if all, err := endless.List(t.Context(), testImage, "3.0"); !errors.Is(err, ErrListingTooLong) ||
		!strings.Contains(err.Error(), "past 200 pages") || all != nil || n.Load() != maxPages {
		t.Errorf("an endless listing: %d %v after %d", len(all), err, n.Load())
	}

	failing, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("nextToken") == "" {
			_, _ = io.WriteString(w, `{"items":[`+item(idAt(1))+`],"nextToken":"p2"}`) //nolint:errcheck // the answer is the assertion

			return
		}

		refuse(w, http.StatusForbidden, "AccessDeniedException", "")
	})

	if all, err := failing.List(t.Context(), testImage, "3.0"); !errors.Is(err, ErrAccessDenied) || all != nil {
		t.Errorf("a refused second page: %v %v", all, err)
	}

	unasked, asked := newTestClient(t, answering(`{"items":[]}`))

	for _, args := range [][2]string{{"billet-browser", "3.0"}, {"x" + testImage, "3.0"}, {testImage, ""},
		{testImage, "3 .0"}, {testImage + strings.Repeat("x", 257-len(testImage)), "3.0"},
		{testImage, strings.Repeat("3", 2049)}, {testImage + "\u202e", "3.0"}, {testImage, "3\u00a0"}} {
		if _, err := unasked.List(t.Context(), args[0], args[1]); err == nil {
			t.Errorf("List(%q, %q) was asked", args[0], args[1])
		}
	}

	if asked.Load() != 0 {
		t.Errorf("%d listings were sent", asked.Load())
	}
}

// TERMINATE IS A DELETE OF THE ONE MICROVM.
func TestTerminateDeletesTheMicroVM(t *testing.T) {
	t.Parallel()

	c, n := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/2025-09-09/microvms/"+testID || r.ContentLength != 0 {
			t.Errorf("%s %s %d", r.Method, r.URL.Path, r.ContentLength)
		}

		_, _ = io.WriteString(w, "{}") //nolint:errcheck // the answer is the assertion
	})

	if err := c.Terminate(t.Context(), testID); err != nil || n.Load() != 1 {
		t.Errorf("%v after %d", err, n.Load())
	}
}

// A TOKEN IS FOR ONE PORT, FOR AT MOST A MICROVM'S LIFE, AND IT IS NEVER RENDERED.
func TestATokenIsForOnePortAndRedactsItself(t *testing.T) {
	t.Parallel()

	const value = "eyJhbGciOiJkaXIiLCJlbmMiOiJBMjU2R0NNIn0.secret-token"

	var sent map[string]any

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/2025-09-09/microvms/"+testID+"/auth-token" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}

		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("the body is not JSON: %v", err)
		}

		_, _ = io.WriteString(w, `{"authToken":{"X-aws-proxy-auth":"`+value+`"}}`) //nolint:errcheck // the answer is the assertion
	})

	tok, err := c.AuthToken(t.Context(), testID, 8443, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if got := string(mustJSON(t, sent)); got != `{"allowedPorts":[{"port":8443}],"expirationInMinutes":10}` {
		t.Errorf("sent %s", got)
	}

	if tok.Reveal() != value || tok.Header() != "X-aws-proxy-auth" {
		t.Errorf("revealed %q in %q", tok.Reveal(), tok.Header())
	}

	for _, verb := range append(slices.Clone(verbs), "%q", "%x") {
		if rendered := fmt.Sprintf(verb, tok); rendered != "[redacted]" {
			t.Errorf("%s rendered %q", verb, rendered)
		}
	}

	if got := fmt.Sprintf("%v", struct{ T Token }{tok}); got != "{[redacted]}" {
		t.Errorf("rendered in a struct %q", got)
	}

	if got := string(mustJSON(t, struct{ T Token }{tok})); got != `{"T":"[redacted]"}` {
		t.Errorf("marshalled %s", got)
	}

	var logged bytes.Buffer

	slog.New(slog.NewJSONHandler(&logged, nil)).Info("t", "token", tok)

	if !strings.Contains(logged.String(), `"token":"[redacted]"`) {
		t.Errorf("logged %s", logged.String())
	}

	if _, err := c.AuthToken(t.Context(), testID, 8443, MaxDuration); err != nil {
		t.Errorf("a token for a MicroVM's whole life: %v", err)
	}

	for _, bad := range []struct {
		port int
		ttl  time.Duration
	}{{0, time.Hour}, {65536, time.Hour}, {8080, 0}, {8080, 90 * time.Second}, {8080, MaxDuration + time.Minute}} {
		if _, err := c.AuthToken(t.Context(), testID, bad.port, bad.ttl); err == nil {
			t.Errorf("a token for port %d for %s was asked", bad.port, bad.ttl)
		}
	}

	for name, answer := range map[string]string{
		"no token":         `{"authToken":{}}`,
		"another header":   `{"authToken":{"Authorization":"x"}}`,
		"a token spaced":   `{"authToken":{"X-aws-proxy-auth":"a b"}}`,
		"a token newlined": `{"authToken":{"X-aws-proxy-auth":"a\r\nX-Evil: 1"}}`,
		"a token with DEL": `{"authToken":{"X-aws-proxy-auth":"a\u007fb"}}`,
		"a token too long": `{"authToken":{"X-aws-proxy-auth":"` + strings.Repeat("t", 8193) + `"}}`,
	} {
		c, _ := newTestClient(t, answering(answer))

		if _, err := c.AuthToken(t.Context(), testID, 8080, time.Hour); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// THE GRANT IS WHAT IS CALLED, AND NEVER A SUSPEND OR A RESUME: no spare is offered, so
// a node is never the one that suspends a session.
func TestTheActionsAreWhatIsCalled(t *testing.T) {
	t.Parallel()

	want := []string{"lambda:RunMicrovm", "lambda:GetMicrovm", "lambda:ListMicrovms", "lambda:TerminateMicrovm",
		"lambda:CreateMicrovmAuthToken"}

	if got := IAMActions(); !slices.Equal(got, want) {
		t.Errorf("IAMActions() = %v", got)
	}

	// THE SPLIT A GRANT IS WRITTEN FROM IS THE WHOLE, each action once, and the denied pair is
	// none of it.
	split := append(VMIAMActions(), ListIAMActions()...)
	slices.Sort(split)
	whole := slices.Clone(want)
	slices.Sort(whole)

	if !slices.Equal(split, whole) {
		t.Errorf("VMIAMActions and ListIAMActions are %v, want %v", split, whole)
	}

	if never := NeverIAMActions(); !slices.Equal(never, []string{"lambda:SuspendMicrovm", "lambda:ResumeMicrovm"}) {
		t.Errorf("NeverIAMActions() = %v", never)
	}

	images := slices.Concat(ImageReadIAMActions(), ImageListIAMActions(), ImageCreateIAMActions(),
		ImageTagIAMActions(), ImageDeleteIAMActions())
	slices.Sort(images)
	all := ImageIAMActions()
	slices.Sort(all)

	if !slices.Equal(images, all) || slices.Contains(all, ActionUpdateImage) ||
		slices.Contains(all, ActionDeleteImageVersion) {
		t.Errorf("the image actions are %v, split %v: want one set, without an update or a version's delete",
			all, images)
	}

	if Endpoint("us-west-2") != "https://lambda.us-west-2.amazonaws.com" {
		t.Errorf("Endpoint = %s", Endpoint("us-west-2"))
	}
}

// THE CLIENT RENDERS ONLY ITS ENDPOINT, never its credentials.
func TestTheClientRendersOnlyItsEndpoint(t *testing.T) {
	t.Parallel()

	c := New("us-west-2", "", awscreds.Static(awssig.Credentials{AccessKeyID: "AKID", SecretAccessKey: "caller-secret"}), nil)
	want := "awsmicrovm.Client{endpoint=https://lambda.us-west-2.amazonaws.com}"

	for _, verb := range verbs {
		for _, v := range []any{c, *c} {
			if rendered := fmt.Sprintf(verb, v); rendered != want {
				t.Errorf("%s rendered %q", verb, rendered)
			}
		}
	}

	var logged bytes.Buffer

	slog.New(slog.NewJSONHandler(&logged, nil)).Info("c", "client", *c)

	if !strings.Contains(logged.String(), `"client":"`+want+`"`) {
		t.Errorf("logged %s", logged.String())
	}
}

// AN ENDPOINT'S LABEL IS LAMBDA'S TO CHOOSE: a UUID (measured 2026-12-05) and 28 lower-case letters
// and digits (measured 2026-12-12) are each a MicroVM's endpoint; anything but one label under
// lambda-microvm in the client's region, on.aws, is not.
func TestAnEndpointIsOneLabelUnderLambdaMicroVM(t *testing.T) {
	t.Parallel()

	for host, want := range map[string]bool{
		testEndpoint: true,
		"abcdefghijklmnopqrstuvwxyz23.lambda-microvm.us-west-2.on.aws": true,
		"a.b.lambda-microvm.us-west-2.on.aws":                          false,
		"evil.example.com":                                             false,
		"abc.lambda-microvm.us-west-2.on.aws.example.com":              false,
		"-abc.lambda-microvm.us-west-2.on.aws":                         false,
		"ABC.lambda-microvm.us-west-2.on.aws":                          false,
		".lambda-microvm.us-west-2.on.aws":                             false,
		strings.Repeat("a", 64) + ".lambda-microvm.us-west-2.on.aws":   false,
		strings.Repeat("a", 63) + ".lambda-microvm.us-west-2.on.aws":   true,
		"abc.lambda-microvm.us-west-2.evil.on.aws":                     false,
	} {
		sub := endpointRe.FindStringSubmatch(host)
		if got := len(sub) == 2 && sub[1] == "us-west-2"; got != want {
			t.Errorf("%s read as an endpoint: %v, want %v", host, got, want)
		}
	}
}
