package awsmicrovm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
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
		Payload: "digest", MaximumDuration: 15 * time.Minute, ClientToken: "tok-1",
		Idle: &IdlePolicy{MaxIdle: 8 * time.Hour, Suspended: 0, AutoResume: false}}
}

// A RUN SENDS EXACTLY WHAT IT WAS GIVEN, under its client token, and never a role.
func TestRunSendsItsInputAndReadsTheAnswer(t *testing.T) {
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

	m, err := c.Run(t.Context(), goodRun())
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"imageIdentifier": testImage, "imageVersion": "3.0", "maximumDurationInSeconds": float64(900),
		"clientToken": "tok-1", "ingressNetworkConnectors": []any{"arn:in"}, "egressNetworkConnectors": []any{"arn:out"},
		"runHookPayload": "digest",
		"idlePolicy": map[string]any{"maxIdleDurationSeconds": float64(28800), "suspendedDurationSeconds": float64(0),
			"autoResumeEnabled": false},
	}

	got, exp := mustJSON(t, sent), mustJSON(t, want)

	if !bytes.Equal(got, exp) {
		t.Errorf("sent\n %s\nwant\n %s", got, exp)
	}

	if m.ID != testID || m.State != StatePending || m.Endpoint != testEndpoint || m.MaximumDuration != 15*time.Minute ||
		m.ImageVersion != "3.0" || m.StartedAt.UnixMilli() != 1796718627299 || m.TerminatedAt.UnixMilli() != 1796718631957 ||
		m.StateReason != "Success." {
		t.Errorf("read %+v", m)
	}
}

// A RUN THE SERVICE WOULD NOT TAKE, OR BILLET WOULD NOT ASK, IS REFUSED BEFORE IT IS
// SENT: no version, no client token, a payload or a duration past the model's bounds.
func TestARunIsCheckedBeforeItIsSent(t *testing.T) {
	t.Parallel()

	c, n := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, recorded) //nolint:errcheck // nothing should reach here
	})

	for name, mutate := range map[string]func(*RunInput){
		"no image":            func(in *RunInput) { in.Image = "" },
		"no version":          func(in *RunInput) { in.ImageVersion = "" },
		"a spaced version":    func(in *RunInput) { in.ImageVersion = "3 .0" },
		"no client token":     func(in *RunInput) { in.ClientToken = "" },
		"a long client token": func(in *RunInput) { in.ClientToken = strings.Repeat("t", MaxClientToken+1) },
		"a long payload":      func(in *RunInput) { in.Payload = strings.Repeat("p", MaxPayload+1) },
		"no duration":         func(in *RunInput) { in.MaximumDuration = 0 },
		"past eight hours":    func(in *RunInput) { in.MaximumDuration = MaxDuration + time.Second },
		"a fraction":          func(in *RunInput) { in.MaximumDuration = 90*time.Second + time.Millisecond },
		"eleven connectors":   func(in *RunInput) { in.Egress = make([]string, 11) },
		"a short idle":        func(in *RunInput) { in.Idle.MaxIdle = 59 * time.Second },
		"a negative suspend":  func(in *RunInput) { in.Idle.Suspended = -time.Second },
	} {
		in := goodRun()
		mutate(&in)

		if _, err := c.Run(t.Context(), in); err == nil {
			t.Errorf("%s: the run was taken", name)
		}
	}

	if got := n.Load(); got != 0 {
		t.Errorf("%d requests were sent", got)
	}

	in := goodRun()
	in.MaximumDuration = MaxDuration
	in.Payload = strings.Repeat("p", MaxPayload)
	in.ClientToken = strings.Repeat("t", MaxClientToken)

	if _, err := c.Run(t.Context(), in); err != nil {
		t.Errorf("the bounds themselves were refused: %v", err)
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

// A REFUSAL IS ITS STATUS AND ITS CODE, never its message; a code the model does not
// name is said as unrecognized.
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
		{name: "an unknown code", status: 400, header: "PwnedException", code: ""},
		{name: "a throttle, asked three times", status: 429, header: "ThrottlingException", want: ErrThrottled,
			code: "ThrottlingException", retried: true},
		{name: "no capacity, asked three times", status: 500, header: "InsufficientCapacityException",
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

			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("%v is not %v", err, tc.want)
			}

			if tc.want == nil && (errors.Is(err, ErrNotFound) || errors.Is(err, &APIError{})) {
				t.Errorf("an unknown code matched a sentinel")
			}

			if msg := err.Error(); strings.Contains(msg, "guest") || strings.Contains(msg, "secret") ||
				strings.Contains(msg, "Pwned") {
				t.Errorf("the error quotes the answer: %q", msg)
			}

			want := int32(1)
			if tc.retried {
				want = maxAttempts
			}

			if got := n.Load(); got != want {
				t.Errorf("asked %d times, want %d", got, want)
			}
		})
	}
}

// A RETRY THAT SUCCEEDS IS THE ANSWER, and a redirect is never followed.
func TestAThrottleIsAskedAgainAndARedirectIsRefused(t *testing.T) {
	t.Parallel()

	c, n := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		refuse(w, http.StatusTooManyRequests, "ThrottlingException", "slow down")
	})

	c2, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, recorded) //nolint:errcheck // the client's answer is the assertion
	})

	var calls atomic.Int32

	c3, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			refuse(w, http.StatusInternalServerError, "InternalServerException", "")

			return
		}

		_, _ = io.WriteString(w, recorded) //nolint:errcheck // the client's answer is the assertion
	})

	if _, err := c.Get(t.Context(), testID); !errors.Is(err, ErrThrottled) || n.Load() != maxAttempts {
		t.Errorf("a throttle: %v after %d", err, n.Load())
	}

	if _, err := c2.Get(t.Context(), testID); err != nil {
		t.Errorf("an answer: %v", err)
	}

	if m, err := c3.Get(t.Context(), testID); err != nil || m.State != StateTerminated || calls.Load() != 2 {
		t.Errorf("a 500 then an answer: %+v %v after %d", m, err, calls.Load())
	}

	r, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusTemporaryRedirect)
	})

	if _, err := r.Run(t.Context(), goodRun()); !errors.Is(err, ErrRedirected) {
		t.Errorf("a redirect: %v", err)
	}
}

// AN ANSWER NOT IN LAMBDA'S SHAPE IS COULD-NOT-TELL, never a MicroVM: above all an
// endpoint elsewhere, since a token is sent there.
func TestAnAnswerNotInLambdasShapeIsRefused(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]string{
		"not JSON":              "<html>",
		"another region":        strings.Replace(recorded, "lambda-microvm.us-west-2", "lambda-microvm.us-east-1", 1),
		"an endpoint elsewhere": strings.Replace(recorded, testEndpoint, "attacker.example", 1),
		"an endpoint suffixed":  strings.Replace(recorded, testEndpoint, testEndpoint+".attacker.example", 1),
		"no endpoint":           strings.Replace(recorded, `"endpoint":"`+testEndpoint+`",`, "", 1),
		"an unknown state":      strings.Replace(recorded, `"TERMINATED"`, `"ZOMBIE"`, 1),
		"another id":            strings.Replace(recorded, testID, "microvm-00000000-0000-0000-0000-000000000000", 1),
		"a malformed id":        strings.Replace(recorded, testID, "i-0123", 1),
		"no start":              strings.Replace(recorded, `"startedAt":1.796718627299E9,`, "", 1),
		"no maximum":            strings.Replace(recorded, `"maximumDurationInSeconds":900,`, "", 1),
		"a maximum past 8 h":    strings.Replace(recorded, `"maximumDurationInSeconds":900`, `"maximumDurationInSeconds":28801`, 1),
		"an image elsewhere":    strings.Replace(recorded, testImage, "arn:aws:s3:::bucket", 1),
		"no version":            strings.Replace(recorded, `"imageVersion":"3.0",`, "", 1),
	} {
		c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, answer) //nolint:errcheck // the client's answer is the assertion
		})

		if m, err := c.Get(t.Context(), testID); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}

	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Replace(recorded, `"Success."`, `"line\nbreak\u0000"`, 1)) //nolint:errcheck // the client's answer is the assertion
	})

	if m, err := c.Get(t.Context(), testID); err != nil || m.StateReason != "line break " {
		t.Errorf("a reason with control characters: %q %v", m.StateReason, err)
	}
}

func item(id string) string {
	return `{"imageArn":"` + testImage + `","imageVersion":"3.0","microvmId":"` + id +
		`","peerGroupId":null,"startedAt":1.796718627299E9,"state":"RUNNING"}`
}

func idAt(i int) string { return fmt.Sprintf("microvm-%08x-0000-0000-0000-000000000000", i) }

// A LISTING IS EVERY PAGE OR AN ERROR, never a short answer.
func TestAListingIsEveryPageOrAnError(t *testing.T) {
	t.Parallel()

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/2025-09-09/microvms" || q.Get("imageIdentifier") != testImage ||
			q.Get("imageVersion") != "3.0" || q.Get("maxResults") != "50" {
			t.Errorf("%s %s", r.Method, r.URL)
		}

		switch q.Get("nextToken") {
		case "":
			_, _ = io.WriteString(w, `{"items":[`+item(idAt(1))+`,`+item(idAt(2))+`],"nextToken":"p2"}`) //nolint:errcheck // the answer is the assertion
		case "p2":
			_, _ = io.WriteString(w, `{"items":[`+item(idAt(3))+`],"nextToken":null}`) //nolint:errcheck // the answer is the assertion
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

		if m.Endpoint != "" || m.State != StateRunning {
			t.Errorf("listed %+v", m)
		}
	}

	if !slices.Equal(ids, []string{idAt(1), idAt(2), idAt(3)}) {
		t.Errorf("listed %v", ids)
	}

	for name, page := range map[string]func(token string) string{
		"no items":           func(string) string { return `{"nextToken":null}` },
		"a token repeated":   func(string) string { return `{"items":[],"nextToken":"same"}` },
		"an id twice":        func(string) string { return `{"items":[` + item(idAt(1)) + `,` + item(idAt(1)) + `]}` },
		"a bad item":         func(string) string { return `{"items":[` + item("i-0123") + `]}` },
		"past the last page": func(tok string) string { return `{"items":[],"nextToken":"n` + tok + `"}` },
	} {
		c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, page(r.URL.Query().Get("nextToken"))) //nolint:errcheck // the answer is the assertion
		})

		if all, err := c.List(t.Context(), testImage, "3.0"); err == nil {
			t.Errorf("%s: listed %d", name, len(all))
		}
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

// A TOKEN IS FOR ONE PORT, AND IT IS NEVER RENDERED.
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

	got := mustJSON(t, sent)
	if string(got) != `{"allowedPorts":[{"port":8443}],"expirationInMinutes":10}` {
		t.Errorf("sent %s", got)
	}

	if tok.Reveal() != value || tok.Header() != "X-aws-proxy-auth" {
		t.Errorf("revealed %q in %q", tok.Reveal(), tok.Header())
	}

	var logged bytes.Buffer

	slog.New(slog.NewJSONHandler(&logged, nil)).Info("t", "token", tok)

	asJSON := mustJSON(t, struct{ T Token }{tok})

	for _, rendered := range []string{fmt.Sprintf("%v %+v %#v %s %q", tok, tok, tok, tok, tok),
		fmt.Sprintf("%v", struct{ T Token }{tok}), logged.String(), string(asJSON)} {
		if strings.Contains(rendered, "secret-token") {
			t.Errorf("rendered %q", rendered)
		}
	}

	for _, bad := range []struct {
		port int
		ttl  time.Duration
	}{{0, time.Hour}, {65536, time.Hour}, {8080, 0}, {8080, 90 * time.Second}} {
		if _, err := c.AuthToken(t.Context(), testID, bad.port, bad.ttl); err == nil {
			t.Errorf("a token for port %d for %s was asked", bad.port, bad.ttl)
		}
	}

	for name, answer := range map[string]string{
		"no token":         `{"authToken":{}}`,
		"another header":   `{"authToken":{"Authorization":"x"}}`,
		"a token spaced":   `{"authToken":{"X-aws-proxy-auth":"a b"}}`,
		"a token newlined": `{"authToken":{"X-aws-proxy-auth":"a\r\nX-Evil: 1"}}`,
	} {
		c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, answer) //nolint:errcheck // the answer is the assertion
		})

		if _, err := c.AuthToken(t.Context(), testID, 8080, time.Hour); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// THE GRANT IS WHAT IS CALLED, AND NEVER A SUSPEND OR A RESUME: no spare is offered, so
// a node is never the one that suspends a session.
func TestTheActionsAreWhatIsCalledAndNeverASuspend(t *testing.T) {
	t.Parallel()

	got := IAMActions()
	want := []string{"lambda:RunMicrovm", "lambda:GetMicrovm", "lambda:ListMicrovms", "lambda:TerminateMicrovm",
		"lambda:CreateMicrovmAuthToken"}

	if !slices.Equal(got, want) {
		t.Errorf("IAMActions() = %v", got)
	}

	for _, a := range got {
		if strings.Contains(a, "Suspend") || strings.Contains(a, "Resume") {
			t.Errorf("%s is granted", a)
		}
	}

	if Endpoint("us-west-2") != "https://lambda.us-west-2.amazonaws.com" {
		t.Errorf("Endpoint = %s", Endpoint("us-west-2"))
	}
}

// THE CLIENT NEVER RENDERS ITS CREDENTIALS.
func TestTheClientRendersOnlyItsEndpoint(t *testing.T) {
	t.Parallel()

	c := New("us-west-2", "", awscreds.Static(awssig.Credentials{AccessKeyID: "AKID", SecretAccessKey: "caller-secret"}), nil)

	for _, s := range []string{fmt.Sprintf("%v %#v %+v", c, c, *c)} {
		if strings.Contains(s, "caller-secret") || !strings.Contains(s, "lambda.us-west-2.amazonaws.com") {
			t.Errorf("rendered %q", s)
		}
	}
}
