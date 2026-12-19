package awsinstance

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awssig"
)

const (
	instance = "i-0f3a9c2b7d1e4a5b6"
	secret   = "SECRETsecretSECRETsecret"
)

type fake struct {
	mu      sync.Mutex
	forms   []url.Values
	auths   []string
	methods []string
	paths   []string
	answers []func(http.ResponseWriter)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body) //nolint:errcheck // A test server.
	form, err := url.ParseQuery(string(body))
	if err != nil {
		form = url.Values{"unparsed": {string(body)}}
	}

	f.mu.Lock()
	f.forms = append(f.forms, form)
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	f.methods = append(f.methods, r.Method)
	f.paths = append(f.paths, r.URL.Path+"?"+r.URL.RawQuery)
	answer := f.answers[0]
	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	f.mu.Unlock()

	answer(w)
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.forms)
}

func answer(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body) //nolint:errcheck // A test server's write.
	}
}

// stopping is EC2's StopInstances answer for id moving from running to state.
func stopping(id, state string) func(http.ResponseWriter) {
	return answer(200, `<?xml version="1.0" encoding="UTF-8"?>
<StopInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>
<instancesSet><item><instanceId>`+id+`</instanceId><currentState><code>64</code><name>`+state+
		`</name></currentState><previousState><code>16</code><name>running</name></previousState></item>
</instancesSet></StopInstancesResponse>`)
}

// refuse is EC2's error document (measured 2026-12-19), its message naming the request's
// values.
func refuse(status int, code string) func(http.ResponseWriter) {
	return answer(status, `<?xml version="1.0" encoding="UTF-8"?>
<Response><Errors><Error><Code>`+code+`</Code><Message>The instance ID '`+instance+`' `+secret+
		`</Message></Error></Errors><RequestID>r</RequestID></Response>`)
}

func client(t *testing.T, f *fake) *Client {
	t.Helper()

	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c := New("us-west-2", srv.URL+"/", awscreds.Static(awssig.Credentials{
		AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: secret,
	}), srv.Client())
	c.sleep = func(context.Context, time.Duration) error { return nil }

	return c
}

// A STOP ASKS FOR ONE INSTANCE, SIGNED FOR EC2, AND ANSWERS THE STATE EC2 SAYS IT MOVED TO.
func TestAStopAsksForOneInstanceAndAnswersItsState(t *testing.T) {
	t.Parallel()

	for _, state := range []string{"stopping", "stopped"} {
		f := &fake{answers: []func(http.ResponseWriter){stopping(instance, state)}}

		got, err := client(t, f).Stop(t.Context(), instance)
		if err != nil || got != state {
			t.Fatalf("Stop: %q, %v; want %q", got, err, state)
		}

		want := url.Values{"Action": {"StopInstances"}, "Version": {"2016-11-15"}, "InstanceId.1": {instance}}
		if len(f.forms) != 1 || f.forms[0].Encode() != want.Encode() || f.methods[0] != http.MethodPost ||
			f.paths[0] != "/?" {
			t.Errorf("the requests were %v %v %v", f.methods, f.paths, f.forms)
		}

		if !strings.Contains(f.auths[0], "/us-west-2/ec2/aws4_request") {
			t.Errorf("the request was not signed for ec2 in us-west-2: %q", f.auths[0])
		}
	}
}

// AN ANSWER THAT IS NOT A STOP OF THE INSTANCE ASKED IS AN ERROR, never a stop.
func TestAnAnswerThatIsNotThisStopIsAnError(t *testing.T) {
	t.Parallel()

	for name, a := range map[string]func(http.ResponseWriter){
		"another instance": stopping("i-0f3a9c2b7d1e4a5b7", "stopping"),
		"still running":    stopping(instance, "running"),
		"not xml":          answer(200, "ok"),
		"no instances":     answer(200, `<StopInstancesResponse><instancesSet/></StopInstancesResponse>`),
		"two instances": answer(200, `<StopInstancesResponse><instancesSet><item><instanceId>`+instance+
			`</instanceId><currentState><name>stopping</name></currentState></item><item><instanceId>`+
			`i-0f3a9c2b7d1e4a5b7</instanceId><currentState><name>stopping</name></currentState></item>`+
			`</instancesSet></StopInstancesResponse>`),
		"another answer": answer(200, `<StartInstancesResponse><instancesSet><item><instanceId>`+instance+
			`</instanceId><currentState><name>stopping</name></currentState></item></instancesSet></StartInstancesResponse>`),
	} {
		f := &fake{answers: []func(http.ResponseWriter){a}}

		if _, err := client(t, f).Stop(t.Context(), instance); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%s: %v, want %v", name, err, ErrBadAnswer)
		}
	}
}

// A REFUSAL IS ITS CODE, AND NOTHING OF ITS MESSAGE; A CODE BILLET DOES NOT KNOW IS
// UNRECOGNIZED.
func TestARefusalIsItsCodeAndNothingItWrote(t *testing.T) {
	t.Parallel()

	for code, want := range map[string]error{
		"InvalidInstanceID.NotFound": ErrNotFound,
		"IncorrectInstanceState":     ErrIncorrectState,
		"UnauthorizedOperation":      ErrUnauthorized,
	} {
		f := &fake{answers: []func(http.ResponseWriter){refuse(400, code)}}

		_, err := client(t, f).Stop(t.Context(), instance)
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", code, err, want)
		}

		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), instance) {
			t.Errorf("%s: the refusal quotes its answer: %v", code, err)
		}

		if n := f.count(); n != 1 {
			t.Errorf("%s was asked %d times, want once", code, n)
		}
	}

	f := &fake{answers: []func(http.ResponseWriter){refuse(400, "Something.New")}}

	_, err := client(t, f).Stop(t.Context(), instance)

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "" || strings.Contains(err.Error(), "Something") {
		t.Errorf("an unknown code: %v, want it unrecognized and unquoted", err)
	}
}

// A THROTTLE OR A 5XX IS ASKED AGAIN WITHIN ITS BOUND.
func TestAThrottleIsAskedAgainWithinItsBound(t *testing.T) {
	t.Parallel()

	for name, first := range map[string]func(http.ResponseWriter){
		"a throttle":     refuse(400, "RequestLimitExceeded"),
		"a bare 429":     answer(http.StatusTooManyRequests, ""),
		"a 500":          refuse(500, "InternalError"),
		"an unknown 5xx": refuse(503, "Something.New"),
	} {
		f := &fake{answers: []func(http.ResponseWriter){first, stopping(instance, "stopping")}}

		if got, err := client(t, f).Stop(t.Context(), instance); err != nil || got != "stopping" {
			t.Errorf("%s, then a stop: %q, %v", name, got, err)
		}

		if n := f.count(); n != 2 {
			t.Errorf("%s: asked %d times, want 2", name, n)
		}
	}

	always := &fake{answers: []func(http.ResponseWriter){refuse(500, "InternalError")}}

	if _, err := client(t, always).Stop(t.Context(), instance); err == nil {
		t.Fatal("a stop never answered was taken as one")
	}

	if n := always.count(); n != 3 {
		t.Errorf("asked %d times, want 3", n)
	}
}

// A THROTTLE WHOSE BODY BREAKS OFF IS STILL A THROTTLE, asked again.
func TestAThrottleWhoseBodyBreaksOffIsAskedAgain(t *testing.T) {
	t.Parallel()

	broken := func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<Resp`) //nolint:errcheck // A test server's write.

		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}

	f := &fake{answers: []func(http.ResponseWriter){broken, stopping(instance, "stopping")}}

	if got, err := client(t, f).Stop(t.Context(), instance); err != nil || got != "stopping" {
		t.Fatalf("a 503 whose body broke off, then a stop: %q, %v", got, err)
	}

	if n := f.count(); n != 2 {
		t.Errorf("asked %d times, want 2", n)
	}
}

// AN ID THAT IS NOT AN INSTANCE'S IS NEVER SENT, so a stop names one instance and only one.
func TestAnIDThatIsNotAnInstancesIsNeverSent(t *testing.T) {
	t.Parallel()

	f := &fake{answers: []func(http.ResponseWriter){stopping(instance, "stopping")}}
	c := client(t, f)

	for _, id := range []string{"", "i-", "i-0F3A9C2B", "i-0f3a9c2b&InstanceId.2=i-0f3a9c2b7d1e4a5b7", "vol-0f3a9c2b"} {
		if _, err := c.Stop(t.Context(), id); !errors.Is(err, ErrBadID) {
			t.Errorf("%q: %v, want %v", id, err, ErrBadID)
		}
	}

	if n := f.count(); n != 0 {
		t.Errorf("%d requests were sent", n)
	}
}

// A REDIRECT IS NEVER FOLLOWED.
func TestARedirectIsNeverFollowed(t *testing.T) {
	t.Parallel()

	var followed bool

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	t.Cleanup(elsewhere.Close)

	f := &fake{answers: []func(http.ResponseWriter){func(w http.ResponseWriter) {
		w.Header().Set("Location", elsewhere.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}}}

	if _, err := client(t, f).Stop(t.Context(), instance); !errors.Is(err, ErrRedirected) || followed {
		t.Fatalf("Stop: %v (followed %t), want %v", err, followed, ErrRedirected)
	}
}

// THE CLIENT RENDERS ITS ENDPOINT ALONE.
func TestTheClientRendersItsEndpointAlone(t *testing.T) {
	t.Parallel()

	c := New("us-west-2", "", awscreds.Static(awssig.Credentials{AccessKeyID: "AKID", SecretAccessKey: secret}), nil)

	for _, got := range []string{c.String(), fmt.Sprintf("%#v", *c), fmt.Sprintf("%+v", *c)} {
		if strings.Contains(got, secret) || strings.Contains(got, "AKID") || !strings.Contains(got, "ec2.us-west-2") {
			t.Errorf("a rendering is %s", got)
		}
	}

	// THE VERBS A CLIENT DOES NOT KNOW, given as data so vet does not refuse them: Go's fallback
	// for one prints the value's fields without asking it to render itself.
	for _, verb := range []string{"%p", "%w", "%x", "%t", "%q"} {
		for _, got := range []string{fmt.Sprintf(verb, *c), fmt.Sprintf(verb, c)} {
			if strings.Contains(got, secret) || strings.Contains(got, "AKID") {
				t.Errorf("%s renders the credential: %s", verb, got)
			}
		}
	}
}

// THE DEFAULT CLIENT KEEPS NO IDLE CONNECTION, which the transport would otherwise read
// unasked and log, quoting what arrived.
func TestTheDefaultClientKeepsNoIdleConnection(t *testing.T) {
	t.Parallel()

	tr, ok := New("us-west-2", "", awscreds.Static(awssig.Credentials{}), nil).http.Transport.(*http.Transport)
	if !ok || !tr.DisableKeepAlives {
		t.Fatalf("the default client's transport is %T, keep-alives off %t; want them off", tr, ok && tr.DisableKeepAlives)
	}

	if tr.DialContext == nil || tr.TLSHandshakeTimeout != dialTimeout || tr.ResponseHeaderTimeout != timeout {
		t.Errorf("the default transport's dial is set %t, handshake bound %s, header bound %s; want both bounded",
			tr.DialContext != nil, tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout)
	}
}

// A CREDENTIAL SOURCE'S FAILURE IS SAID IN FIXED WORDS, keeping only a cancellation, and
// nothing is sent.
func TestACredentialFailureIsSaidInFixedWords(t *testing.T) {
	t.Parallel()

	for name, failure := range map[string]error{
		"a refusal it quoted": errors.New("sts said: " + secret),
		"a cancellation":      fmt.Errorf("%s: %w", secret, context.Canceled),
	} {
		f := &fake{answers: []func(http.ResponseWriter){stopping(instance, "stopping")}}
		c := client(t, f)
		c.credentials = func(context.Context) (awssig.Credentials, error) { return awssig.Credentials{}, failure }

		_, err := c.Stop(t.Context(), instance)
		if !errors.Is(err, ErrCredentials) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v, want %v quoting nothing", name, err, ErrCredentials)
		}

		if errors.Is(failure, context.Canceled) != errors.Is(err, context.Canceled) {
			t.Errorf("%s: the cancellation was not kept: %v", name, err)
		}

		if n := f.count(); n != 0 {
			t.Errorf("%s: %d requests were sent", name, n)
		}
	}
}

// THE INSTANCE ASKED IS THE ONE STOPPED, whichever it is.
func TestTheInstanceAskedIsTheOneStopped(t *testing.T) {
	t.Parallel()

	const other = "i-0a1b2c3d"

	f := &fake{answers: []func(http.ResponseWriter){stopping(other, "stopping")}}

	if got, err := client(t, f).Stop(t.Context(), other); err != nil || got != "stopping" {
		t.Fatalf("Stop(%s): %q, %v", other, got, err)
	}

	want := url.Values{"Action": {"StopInstances"}, "Version": {"2016-11-15"}, "InstanceId.1": {other}}
	if f.forms[0].Encode() != want.Encode() {
		t.Errorf("a stop of %s sent %v", other, f.forms[0])
	}
}
