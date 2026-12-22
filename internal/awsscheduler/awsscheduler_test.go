package awsscheduler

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
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awssig"
)

const (
	// arnBody is a create's or an update's answer for aWake.
	arnBody  = `{"ScheduleArn":"arn:aws:scheduler:us-west-2:123456789012:schedule/billet/billet-wake"}`
	roleARN  = "arn:aws:iam::123456789012:role/billet-wake"
	queueARN = "arn:aws:sqs:us-west-2:123456789012:billet-wake-dlq"
	secret   = "SECRETsecretSECRETsecret"
)

func aWake() Wake {
	return Wake{
		Name: "billet-wake", Group: "billet", At: time.Date(2026, 12, 20, 6, 30, 15, 900_000_000, time.UTC),
		Instance: "i-0f3a9c2b7d1e4a5b6", RoleARN: roleARN, DeadLetterARN: queueARN, Retries: 10,
		MaxAge: time.Hour,
	}
}

// request is one request the fake took.
type request struct {
	method, path, query, auth string
	body                      []byte
}

// fake answers each request with the next of answers, recording what it took.
type fake struct {
	mu      sync.Mutex
	taken   []request
	answers []func(http.ResponseWriter)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body) //nolint:errcheck // A test server.

	f.mu.Lock()
	f.taken = append(f.taken, request{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), body})
	answer := f.answers[0]
	if len(f.answers) > 1 {
		f.answers = f.answers[1:]
	}
	f.mu.Unlock()

	answer(w)
}

func (f *fake) requests() []request {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]request(nil), f.taken...)
}

func answerJSON(body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body) //nolint:errcheck // A test server's write.
	}
}

// refuse answers as Scheduler refuses (measured 2026-12-19): the code, a colon and a URL
// in X-Amzn-ErrorType, and a message naming the request's own values.
func refuse(status int, code string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("X-Amzn-Errortype", code+":http://internal.amazon.com/coral/com.amazonaws.chronos/")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"Message":"Schedule billet-wake does not exist. `+secret+`"}`) //nolint:errcheck // A test server's write.
	}
}

func client(t *testing.T, f *fake) *Client {
	t.Helper()

	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	c := New("us-west-2", srv.URL, awscreds.Static(awssig.Credentials{
		AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: secret, SessionToken: "token-" + secret,
	}), srv.Client())
	c.sleep = func(context.Context, time.Duration) error { return nil }

	return c
}

// getBody is the measured GetSchedule answer (2026-12-19) for aWake, with its nulls and its
// dates as floating seconds.
func getBody(w Wake) string {
	return `{"ActionAfterCompletion":"DELETE","Arn":"arn:aws:scheduler:us-west-2:123456789012:schedule/` +
		w.Group + `/` + w.Name + `","CreationDate":1.7665382e9,"Description":null,"EndDate":null,` +
		`"FlexibleTimeWindow":{"MaximumWindowInMinutes":null,"Mode":"OFF"},"GroupName":"` + w.Group +
		`","KmsKeyArn":null,"LastModificationDate":1.7665382e9,"Name":"` + w.Name +
		`","ScheduleExpression":"at(2026-12-20T06:30:15)","ScheduleExpressionTimezone":"UTC","StartDate":null,` +
		`"State":"ENABLED","Target":{"Arn":"arn:aws:scheduler:::aws-sdk:ec2:startInstances",` +
		`"DeadLetterConfig":{"Arn":"` + queueARN + `"},"EcsParameters":null,"EventBridgeParameters":null,` +
		`"Input":"{\"InstanceIds\":[\"` + w.Instance + `\"]}","KinesisParameters":null,` +
		`"RetryPolicy":{"MaximumEventAgeInSeconds":3600,"MaximumRetryAttempts":10},"RoleArn":"` + roleARN +
		`","SageMakerPipelineParameters":null,"SqsParameters":null}}`
}

// A CREATE IS ONE ONE-TIME SCHEDULE THAT STARTS ONE INSTANCE: signed for scheduler, at the
// wake's second in UTC, no flexible window, deleted once it has run, enabled, its target
// StartInstances on that instance alone through the wake's role, retried as it says and
// landing in its dead-letter queue.
func TestACreateIsOneOneTimeScheduleThatStartsOneInstance(t *testing.T) {
	t.Parallel()

	f := &fake{answers: []func(http.ResponseWriter){answerJSON(
		`{"ScheduleArn":"arn:aws:scheduler:us-west-2:123456789012:schedule/billet/billet-wake"}`)}}

	arn, err := client(t, f).Create(t.Context(), aWake())
	if err != nil || !strings.HasSuffix(arn, "schedule/billet/billet-wake") {
		t.Fatalf("Create: %q, %v", arn, err)
	}

	got := f.requests()
	if len(got) != 1 || got[0].method != http.MethodPost || got[0].path != "/schedules/billet-wake" ||
		got[0].query != "" {
		t.Fatalf("the request was %+v", got)
	}

	if !strings.Contains(got[0].auth, "/us-west-2/scheduler/aws4_request") {
		t.Errorf("the request was not signed for scheduler in us-west-2: %q", got[0].auth)
	}

	var body map[string]any
	if err := json.Unmarshal(got[0].body, &body); err != nil {
		t.Fatal(err)
	}

	if token, ok := body["ClientToken"].(string); !ok || len(token) != 32 {
		t.Errorf("the create carried client token %q, want one of 32 characters", token)
	}

	delete(body, "ClientToken")

	want := `{"ActionAfterCompletion":"DELETE","FlexibleTimeWindow":{"Mode":"OFF"},"GroupName":"billet",` +
		`"ScheduleExpression":"at(2026-12-20T06:30:15)","ScheduleExpressionTimezone":"UTC","State":"ENABLED",` +
		`"Target":{"Arn":"arn:aws:scheduler:::aws-sdk:ec2:startInstances","DeadLetterConfig":{"Arn":"` +
		queueARN + `"},"Input":"{\"InstanceIds\":[\"i-0f3a9c2b7d1e4a5b6\"]}","RetryPolicy":` +
		`{"MaximumEventAgeInSeconds":3600,"MaximumRetryAttempts":10},"RoleArn":"` + roleARN + `"}}`

	var wantBody map[string]any
	if err := json.Unmarshal([]byte(want), &wantBody); err != nil {
		t.Fatal(err)
	}

	gotJSON, _ := json.Marshal(body)      //nolint:errcheck,errchkjson // A map decoded from JSON.
	wantJSON, _ := json.Marshal(wantBody) //nolint:errcheck,errchkjson // As above.

	if !bytes.Equal(gotJSON, wantJSON) {
		t.Errorf("the body was\n%s\nwant\n%s", gotJSON, wantJSON)
	}
}

// A WAKE SCHEDULER WOULD REFUSE, OR THAT COULD START ANYTHING BUT ONE INSTANCE, IS NEVER SENT.
func TestAWakeOffItsShapeIsNeverSent(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*Wake){
		"no name":             func(w *Wake) { w.Name = "" },
		"a name with a slash": func(w *Wake) { w.Name = "a/b" },
		"a long name":         func(w *Wake) { w.Name = strings.Repeat("a", 65) },
		"a bad group":         func(w *Wake) { w.Group = "a b" },
		"no time":             func(w *Wake) { w.At = time.Time{} },
		"no instance":         func(w *Wake) { w.Instance = "" },
		"two instances":       func(w *Wake) { w.Instance = `i-0f3a9c2b7d1e4a5b6","i-0f3a9c2b7d1e4a5b7` },
		"not a role":          func(w *Wake) { w.RoleARN = "billet-wake" },
		"a user, not a role":  func(w *Wake) { w.RoleARN = "arn:aws:iam::123456789012:user/billet" },
		"not a queue":         func(w *Wake) { w.DeadLetterARN = "arn:aws:sns:us-west-2:123456789012:t" },
		"negative retries":    func(w *Wake) { w.Retries = -1 },
		"too many retries":    func(w *Wake) { w.Retries = MaxRetries + 1 },
		"too young":           func(w *Wake) { w.MaxAge = 59 * time.Second },
		"too old":             func(w *Wake) { w.MaxAge = 25 * time.Hour },
		"a fractional age":    func(w *Wake) { w.MaxAge = 90*time.Second + time.Millisecond },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			w := aWake()
			change(&w)

			f := &fake{answers: []func(http.ResponseWriter){answerJSON(arnBody)}}
			c := client(t, f)

			if _, err := c.Create(t.Context(), w); !errors.Is(err, ErrInvalidWake) {
				t.Errorf("Create: %v, want %v", err, ErrInvalidWake)
			}

			if err := c.Update(t.Context(), w); !errors.Is(err, ErrInvalidWake) {
				t.Errorf("Update: %v, want %v", err, ErrInvalidWake)
			}

			if n := len(f.requests()); n != 0 {
				t.Errorf("%d requests were sent", n)
			}
		})
	}
}

// A SCHEDULE IS THE WAKE ONLY WHEN EVERY FIELD THAT DECIDES WHAT FIRES IS THE WAKE'S: read
// from the measured answer it is, and a change to any one of those fields is not.
func TestAScheduleIsTheWakeOnlyWhenEveryFieldIs(t *testing.T) {
	t.Parallel()

	w := aWake()

	read := func(t *testing.T, body string) (Schedule, error) {
		t.Helper()

		f := &fake{answers: []func(http.ResponseWriter){answerJSON(body)}}

		s, err := client(t, f).Get(t.Context(), w.Name, w.Group)

		if got := f.requests(); len(got) != 1 || got[0].method != http.MethodGet ||
			got[0].path != "/schedules/billet-wake" || got[0].query != "groupName=billet" {
			t.Fatalf("the request was %+v", got)
		}

		return s, err
	}

	if s, err := read(t, getBody(w)); err != nil || !s.Is(w) {
		t.Fatalf("the measured answer for the wake is %+v, %v, which is not the wake", s, err)
	}

	for name, edit := range map[string][2]string{
		"another time":          {`at(2026-12-20T06:30:15)`, `at(2026-12-20T06:30:16)`},
		"another timezone":      {`"ScheduleExpressionTimezone":"UTC"`, `"ScheduleExpressionTimezone":"America/Los_Angeles"`},
		"disabled":              {`"State":"ENABLED"`, `"State":"DISABLED"`},
		"kept after it runs":    {`"ActionAfterCompletion":"DELETE"`, `"ActionAfterCompletion":"NONE"`},
		"a flexible window":     {`"MaximumWindowInMinutes":null,"Mode":"OFF"`, `"MaximumWindowInMinutes":15,"Mode":"FLEXIBLE"`},
		"flexible alone":        {`"MaximumWindowInMinutes":null,"Mode":"OFF"`, `"MaximumWindowInMinutes":null,"Mode":"FLEXIBLE"`},
		"a window left set":     {`"MaximumWindowInMinutes":null`, `"MaximumWindowInMinutes":15`},
		"another target":        {`aws-sdk:ec2:startInstances`, `aws-sdk:ec2:terminateInstances`},
		"another role":          {`role/billet-wake"`, `role/other"`},
		"another instance":      {`i-0f3a9c2b7d1e4a5b6`, `i-0f3a9c2b7d1e4a5b7`},
		"a second instance":     {`[\"i-0f3a9c2b7d1e4a5b6\"]`, `[\"i-0f3a9c2b7d1e4a5b6\",\"i-0f3a9c2b7d1e4a5b7\"]`},
		"another queue":         {`billet-wake-dlq`, `other-dlq`},
		"no queue":              {`"DeadLetterConfig":{"Arn":"` + queueARN + `"}`, `"DeadLetterConfig":null`},
		"fewer retries":         {`"MaximumRetryAttempts":10`, `"MaximumRetryAttempts":0`},
		"another age":           {`"MaximumEventAgeInSeconds":3600`, `"MaximumEventAgeInSeconds":60`},
		"no retry policy":       {`"RetryPolicy":{"MaximumEventAgeInSeconds":3600,"MaximumRetryAttempts":10}`, `"RetryPolicy":null`},
		"no retry attempts":     {`"MaximumRetryAttempts":10`, `"MaximumRetryAttempts":null`},
		"a dry run":             {`\"]}","KinesisParameters"`, `\"],\"DryRun\":true}","KinesisParameters"`},
		"a customer key":        {`"KmsKeyArn":null`, `"KmsKeyArn":"arn:aws:kms:us-west-2:123456789012:key/k"`},
		"an age past the model": {`"MaximumEventAgeInSeconds":3600`, `"MaximumEventAgeInSeconds":36028797018967568`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			body := getBody(w)
			if !strings.Contains(body, edit[0]) {
				t.Fatalf("the answer has no %q to change", edit[0])
			}

			if s, err := read(t, strings.Replace(body, edit[0], edit[1], 1)); err == nil && s.Is(w) {
				t.Errorf("a schedule with %s reads as the wake", name)
			}
		})
	}
}

// SCHEDULEOF IS WHAT SCHEDULER ANSWERS FOR A WAKE IT TOOK, field for field the measured Get's
// answer but for the ARN Scheduler assigns, so a stand-in that answers it answers as Scheduler
// does, and Is holds it to its wake and to no other.
func TestScheduleOfIsWhatSchedulerAnswersForAWake(t *testing.T) {
	t.Parallel()

	w := aWake()
	f := &fake{answers: []func(http.ResponseWriter){answerJSON(getBody(w))}}

	read, err := client(t, f).Get(t.Context(), w.Name, w.Group)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	read.ARN = ""
	if got := ScheduleOf(w); !reflect.DeepEqual(got, read) {
		t.Fatalf("ScheduleOf is\n  %+v\nScheduler answered\n  %+v", got, read)
	}

	if !ScheduleOf(w).Is(w) {
		t.Error("ScheduleOf a wake is not that wake")
	}

	other := w
	other.At = w.At.Add(time.Second)

	if ScheduleOf(other).Is(w) {
		t.Error("ScheduleOf another wake is this one")
	}
}

// NOTHING IS A WAKE ITS OWN CHECK REFUSES, whatever Scheduler answered: a wake naming two
// instances, or the read's own sentinel for no retry policy, matches nothing.
func TestNothingIsAWakeItsOwnCheckRefuses(t *testing.T) {
	t.Parallel()

	two := aWake()
	two.Instance = `i-0f3a9c2b7d1e4a5b6","i-0f3a9c2b7d1e4a5b7`

	s := Schedule{ARN: "a", Name: two.Name, Group: two.Group, Expression: two.expression(), Timezone: "UTC",
		State: "ENABLED", ActionAfterCompletion: "DELETE", FlexibleMode: "OFF", TargetARN: StartInstancesTarget,
		RoleARN: two.RoleARN, Input: two.input(), DeadLetterARN: two.DeadLetterARN, Retries: two.Retries,
		MaxAge: two.MaxAge}

	if s.Is(two) {
		t.Error("a schedule starting two instances reads as a wake naming them")
	}

	none := aWake()
	none.Retries, none.MaxAge = -1, 0

	s = Schedule{ARN: "a", Name: none.Name, Group: none.Group, Expression: none.expression(), Timezone: "UTC",
		State: "ENABLED", ActionAfterCompletion: "DELETE", FlexibleMode: "OFF", TargetARN: StartInstancesTarget,
		RoleARN: none.RoleARN, Input: none.input(), DeadLetterARN: none.DeadLetterARN, Retries: -1}

	if s.Is(none) {
		t.Error("a schedule with no retry policy reads as a wake of the read's own sentinel")
	}
}

// A SCHEDULE ANSWERED WITH NO RETRY ATTEMPTS IS NOT A WAKE OF NONE: a field Scheduler
// answered null is not the zero a wake asked for.
func TestARetryPolicyScheduledAnsweredWithoutAttemptsIsNoWakesOfNone(t *testing.T) {
	t.Parallel()

	w := aWake()
	w.Retries = 0

	read := func(attempts string) Schedule {
		body := strings.Replace(getBody(aWake()), `"MaximumRetryAttempts":10`, `"MaximumRetryAttempts":`+attempts, 1)

		f := &fake{answers: []func(http.ResponseWriter){answerJSON(body)}}

		s, err := client(t, f).Get(t.Context(), w.Name, w.Group)
		if err != nil {
			t.Fatal(err)
		}

		return s
	}

	if !read("0").Is(w) {
		t.Fatal("a schedule answered with no retries, explicitly, is not a wake of none")
	}

	if read("null").Is(w) {
		t.Error("a schedule answered with no retry attempts reads as a wake of none")
	}
}

// AN ANSWER NAMING NO SCHEDULE, OR ANOTHER, IS NOT A READ, and an update answered without
// its schedule's ARN is not an update.
func TestAnAnswerNamingNoScheduleIsNotARead(t *testing.T) {
	t.Parallel()

	another := func(o, n string) string { return strings.Replace(getBody(aWake()), o, n, 1) }

	for _, body := range []string{
		`{}`, `null`,
		another(`"Arn":"arn:aws:scheduler`, `"Arn":"","x":"`),
		another(`"Name":"billet-wake"`, `"Name":"other"`),
		another(`"GroupName":"billet"`, `"GroupName":"default"`),
		another(`schedule/billet/billet-wake"`, `schedule/other/billet-wake"`),
		another(`schedule/billet/billet-wake"`, `schedule/billet/other"`),
		another(`"Arn":"arn:aws:scheduler:us-west-2:123456789012:`, `"Arn":"x:`),
	} {
		f := &fake{answers: []func(http.ResponseWriter){answerJSON(body)}}

		if s, err := client(t, f).Get(t.Context(), "billet-wake", "billet"); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("%.40s: %+v, %v; want %v", body, s, err, ErrBadAnswer)
		}
	}

	for _, body := range []string{`{}`, `{"ScheduleArn":"x"}`,
		strings.Replace(arnBody, "schedule/billet/billet-wake", "schedule/billet/other", 1),
		strings.Replace(arnBody, "schedule/billet/billet-wake", "schedule/default/billet-wake", 1),
	} {
		f := &fake{answers: []func(http.ResponseWriter){answerJSON(body)}}
		if err := client(t, f).Update(t.Context(), aWake()); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("an update answered %s: %v, want %v", body, err, ErrBadAnswer)
		}

		g := &fake{answers: []func(http.ResponseWriter){answerJSON(body)}}
		if _, err := client(t, g).Create(t.Context(), aWake()); !errors.Is(err, ErrBadAnswer) {
			t.Errorf("a create answered %s: %v, want %v", body, err, ErrBadAnswer)
		}
	}
}

// A WAKE IN SCHEDULER'S DEFAULT GROUP IS READ BACK AS "default", which Scheduler answers for
// a schedule made without a group (measured 2026-12-19).
func TestAWakeInTheDefaultGroupReadsBackAsDefault(t *testing.T) {
	t.Parallel()

	w := aWake()
	w.Group = ""

	body := strings.ReplaceAll(getBody(aWake()), `"GroupName":"billet"`, `"GroupName":"default"`)
	body = strings.Replace(body, `schedule/billet/billet-wake`, `schedule/default/billet-wake`, 1)

	f := &fake{answers: []func(http.ResponseWriter){answerJSON(body)}}

	s, err := client(t, f).Get(t.Context(), w.Name, "")
	if err != nil || !s.Is(w) {
		t.Fatalf("Get: %+v, %v; want the wake", s, err)
	}

	if got := f.requests(); got[0].query != "" {
		t.Errorf("a schedule in the default group was asked with %q", got[0].query)
	}
}

// A REFUSAL IS ITS STATUS AND A CODE SCHEDULER'S MODEL NAMES, read from its header as
// Scheduler sends it, and nothing of its message: a code outside the model is unrecognized.
func TestARefusalIsItsCodeAndNothingItWrote(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		status int
		code   string
		want   error
	}{
		{404, "ResourceNotFoundException", ErrNotFound},
		{409, "ConflictException", ErrConflict},
		{400, "ValidationException", ErrValidation},
		{403, "AccessDeniedException", ErrAccessDenied},
		{402, "ServiceQuotaExceededException", ErrQuota},
	} {
		f := &fake{answers: []func(http.ResponseWriter){refuse(tc.status, tc.code)}}

		err := client(t, f).Delete(t.Context(), "billet-wake", "billet")

		var apiErr *APIError
		if !errors.Is(err, tc.want) || !errors.As(err, &apiErr) || apiErr.Status != tc.status {
			t.Errorf("a %d %s: %v, want %v", tc.status, tc.code, err, tc.want)
		}

		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "does not exist") {
			t.Errorf("the refusal quotes its answer: %v", err)
		}

		if n := len(f.requests()); n != 1 {
			t.Errorf("a %d %s was asked %d times, want once", tc.status, tc.code, n)
		}
	}

	f := &fake{answers: []func(http.ResponseWriter){refuse(400, "SomethingNewException")}}

	err := client(t, f).Delete(t.Context(), "billet-wake", "")

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "" || strings.Contains(err.Error(), "SomethingNew") {
		t.Errorf("an unknown code: %v, want it unrecognized and unquoted", err)
	}
}

// A THROTTLE OR A 5XX IS ASKED AGAIN, AT MOST THREE TIMES; A REFUSAL IS NOT. Each way of
// being a throttle is asked again on its own: a 429, a 400 ThrottlingException and a 5xx.
func TestAThrottleIsAskedAgainWithinItsBound(t *testing.T) {
	t.Parallel()

	for name, first := range map[string]func(http.ResponseWriter){
		"a bare 429":     answerJSON429(),
		"a throttle":     refuse(400, "ThrottlingException"),
		"a 500":          refuse(500, "InternalServerException"),
		"an unknown 5xx": refuse(502, "SomethingNew"),
	} {
		f := &fake{answers: []func(http.ResponseWriter){first, answerJSON("")}}

		if err := client(t, f).Delete(t.Context(), "billet-wake", "billet"); err != nil {
			t.Errorf("%s, then a success: %v", name, err)
		}

		if n := len(f.requests()); n != 2 {
			t.Errorf("%s: asked %d times, want 2", name, n)
		}
	}

	always := &fake{answers: []func(http.ResponseWriter){refuse(503, "ServiceUnavailableException")}}

	if err := client(t, always).Delete(t.Context(), "billet-wake", "billet"); err == nil {
		t.Fatal("a schedule never answered was deleted")
	}

	if n := len(always.requests()); n != 3 {
		t.Errorf("asked %d times, want 3", n)
	}
}

// A THROTTLE WHOSE BODY BREAKS OFF IS STILL A THROTTLE, asked again.
func TestAThrottleWhoseBodyBreaksOffIsAskedAgain(t *testing.T) {
	t.Parallel()

	f := &fake{answers: []func(http.ResponseWriter){truncated(http.StatusServiceUnavailable), answerJSON("")}}

	if err := client(t, f).Delete(t.Context(), "billet-wake", "billet"); err != nil {
		t.Fatalf("a 503 whose body broke off, then a success: %v", err)
	}

	if n := len(f.requests()); n != 2 {
		t.Errorf("asked %d times, want 2", n)
	}
}

// truncated is a status whose body promises more than it sends, then the connection ends.
func truncated(status int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"Mess`) //nolint:errcheck // A test server's write.

		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}
}

// answerJSON429 is a bare 429 with no code.
func answerJSON429() func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) }
}

// A REDIRECT IS NEVER FOLLOWED, since the signed request would be replayed to it.
func TestARedirectIsNeverFollowed(t *testing.T) {
	t.Parallel()

	var followed bool

	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	t.Cleanup(elsewhere.Close)

	f := &fake{answers: []func(http.ResponseWriter){func(w http.ResponseWriter) {
		w.Header().Set("Location", elsewhere.URL+"/schedules/billet-wake")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}}}

	if _, err := client(t, f).Get(t.Context(), "billet-wake", "billet"); !errors.Is(err, ErrRedirected) {
		t.Fatalf("Get: %v, want %v", err, ErrRedirected)
	}

	if followed {
		t.Error("the redirect was followed")
	}
}

// A 2XX THAT IS NOT SCHEDULER'S ANSWER IS AN ERROR, never an empty schedule or ARN.
func TestAnAnswerThatIsNotSchedulersIsAnError(t *testing.T) {
	t.Parallel()

	f := &fake{answers: []func(http.ResponseWriter){answerJSON(`{}`)}}
	if _, err := client(t, f).Create(t.Context(), aWake()); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("a create answered with no ARN: %v, want %v", err, ErrBadAnswer)
	}

	g := &fake{answers: []func(http.ResponseWriter){answerJSON(`not json`)}}
	if _, err := client(t, g).Get(t.Context(), "billet-wake", "billet"); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("a get answered with no JSON: %v, want %v", err, ErrBadAnswer)
	}
}

// AN UPDATE REPLACES THE NAMED SCHEDULE WHOLE, WITH A CREATE'S BODY.
func TestAnUpdateReplacesTheScheduleWhole(t *testing.T) {
	t.Parallel()

	create := &fake{answers: []func(http.ResponseWriter){answerJSON(arnBody)}}
	if _, err := client(t, create).Create(t.Context(), aWake()); err != nil {
		t.Fatal(err)
	}

	update := &fake{answers: []func(http.ResponseWriter){answerJSON(arnBody)}}
	if err := client(t, update).Update(t.Context(), aWake()); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got := update.requests()
	if len(got) != 1 || got[0].method != http.MethodPut || got[0].path != "/schedules/billet-wake" {
		t.Fatalf("the request was %+v", got)
	}

	if a, b := withoutToken(t, got[0].body), withoutToken(t, create.requests()[0].body); a != b {
		t.Errorf("the update's body\n%s\nis not the create's\n%s", a, b)
	}
}

// withoutToken is body with its client token taken out, which must be there, as canonical
// JSON, so a number and a string of its digits differ.
func withoutToken(t *testing.T, body []byte) string {
	t.Helper()

	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}

	if token, ok := m["ClientToken"].(string); !ok || token == "" {
		t.Errorf("a change carried no client token: %s", body)
	}

	delete(m, "ClientToken")

	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// A CHANGE ASKED AGAIN CARRIES ITS FIRST ATTEMPT'S CLIENT TOKEN, so Scheduler takes the two
// as one change; another change carries another. A delete carries one in its query, as
// Scheduler requires (measured 2026-12-19: a delete without one is a ValidationException).
func TestAChangeAskedAgainCarriesTheSameClientToken(t *testing.T) {
	t.Parallel()

	f := &fake{answers: []func(http.ResponseWriter){
		refuse(500, "InternalServerException"), answerJSON(arnBody), answerJSON(arnBody),
		refuse(500, "InternalServerException"), answerJSON(arnBody),
	}}
	c := client(t, f)

	if _, err := c.Create(t.Context(), aWake()); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Create(t.Context(), aWake()); err != nil {
		t.Fatal(err)
	}

	if err := c.Update(t.Context(), aWake()); err != nil {
		t.Fatal(err)
	}

	token := func(r request) string {
		var m map[string]any
		_ = json.Unmarshal(r.body, &m) //nolint:errcheck // Read for its token, which is checked.

		if s, ok := m["ClientToken"].(string); ok {
			return s
		}

		return ""
	}

	got := f.requests()
	if len(got) != 5 {
		t.Fatalf("%d requests, want 5", len(got))
	}

	tokens := []string{token(got[0]), token(got[1]), token(got[2]), token(got[3]), token(got[4])}
	for _, tk := range tokens {
		if len(tk) != 32 {
			t.Fatalf("the tokens were %q; want each of 32 characters", tokens)
		}
	}

	if tokens[0] != tokens[1] || tokens[3] != tokens[4] || tokens[2] == tokens[0] || tokens[3] == tokens[2] ||
		tokens[3] == tokens[0] {
		t.Errorf("the tokens were %q; want each retry's its first attempt's and each change's its own", tokens)
	}

	d := &fake{answers: []func(http.ResponseWriter){refuse(500, "InternalServerException"), answerJSON("")}}
	if err := client(t, d).Delete(t.Context(), "billet-wake", "billet"); err != nil {
		t.Fatal(err)
	}

	if dels := d.requests(); len(dels) != 2 || dels[0].query != dels[1].query {
		t.Errorf("a delete asked again was %+v; want the same query, its token among it", dels)
	}

	another := &fake{answers: []func(http.ResponseWriter){answerJSON("")}}
	if err := client(t, another).Delete(t.Context(), "billet-wake", "billet"); err != nil {
		t.Fatal(err)
	}

	if another.requests()[0].query == d.requests()[0].query {
		t.Error("two deletes carried one client token")
	}

	del := d.requests()[0]
	if del.method != http.MethodDelete || del.path != "/schedules/billet-wake" || len(del.body) != 0 {
		t.Errorf("the delete was %s %s with %q", del.method, del.path, del.body)
	}

	q, err := url.ParseQuery(del.query)
	if err != nil || len(q.Get("clientToken")) != 32 || q.Get("groupName") != "billet" || len(q) != 2 {
		t.Errorf("the delete's query was %q", del.query)
	}
}

// THE CLIENT RENDERS ITS ENDPOINT ALONE, never its credential source.
func TestTheClientRendersItsEndpointAlone(t *testing.T) {
	t.Parallel()

	c := New("us-west-2", "", awscreds.Static(awssig.Credentials{AccessKeyID: "AKID", SecretAccessKey: secret}), nil)

	renderings := []string{c.String(), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", *c), fmt.Sprintf("%d", *c),
		fmt.Sprintf("%v", []*Client{c}), fmt.Sprintf("%+v", map[string]Client{"c": *c})}

	// THE VERBS A CLIENT DOES NOT KNOW, given as data so vet does not refuse them: Go's fallback
	// for one prints the value's fields without asking it to render itself.
	for _, verb := range []string{"%p", "%w", "%x", "%t", "%q"} {
		renderings = append(renderings, fmt.Sprintf(verb, *c), fmt.Sprintf(verb, c))
	}

	for _, got := range renderings {
		if strings.Contains(got, secret) || strings.Contains(got, "AKID") {
			t.Errorf("a rendering holds the credential: %s", got)
		}
	}

	var b strings.Builder
	slog.New(slog.NewTextHandler(&b, nil)).Info("x", "client", *c)

	if strings.Contains(b.String(), secret) || !strings.Contains(b.String(), "scheduler.us-west-2.amazonaws.com") {
		t.Errorf("the log line is %q", b.String())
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

// A WAKE'S TIME IS SAID IN UTC, whatever zone it was given in.
func TestAWakesTimeIsSaidInUTC(t *testing.T) {
	t.Parallel()

	w := aWake()
	w.At = time.Date(2026, 12, 19, 22, 30, 15, 0, time.FixedZone("PST", -8*3600))

	f := &fake{answers: []func(http.ResponseWriter){answerJSON(arnBody)}}
	if _, err := client(t, f).Create(t.Context(), w); err != nil {
		t.Fatal(err)
	}

	if body := string(f.requests()[0].body); !strings.Contains(body, `"ScheduleExpression":"at(2026-12-20T06:30:15)"`) {
		t.Errorf("a wake at 22:30:15 PST was sent as %s, want at(2026-12-20T06:30:15)", body)
	}
}

// A SCHEDULE READ BACK IS NOT A WAKE OF ANOTHER NAME OR GROUP, compared by Is itself.
func TestAScheduleIsNotAWakeOfAnotherNameOrGroup(t *testing.T) {
	t.Parallel()

	w := aWake()

	f := &fake{answers: []func(http.ResponseWriter){answerJSON(getBody(w))}}

	s, err := client(t, f).Get(t.Context(), w.Name, w.Group)
	if err != nil || !s.Is(w) {
		t.Fatalf("Get: %v, %v", s, err)
	}

	other := w
	other.Name = "billet-other"

	if s.Is(other) {
		t.Error("a schedule reads as a wake of another name")
	}

	other = w
	other.Group = "other"

	if s.Is(other) {
		t.Error("a schedule reads as a wake of another group")
	}
}

// A SCHEDULE RENDERS WITHOUT ITS INPUT, which a schedule that is not the wake can fill with
// anything.
func TestAScheduleRendersWithoutItsInput(t *testing.T) {
	t.Parallel()

	s := Schedule{Name: "billet-wake", Input: `{"InstanceIds":["i-0f3a9c2b7d1e4a5b6"],"x":"` + secret + `"}`}

	var b, j strings.Builder
	slog.New(slog.NewTextHandler(&b, nil)).Info("x", "schedule", s)
	slog.New(slog.NewJSONHandler(&j, nil)).Info("x", "nested", map[string]any{"schedules": []Schedule{s}},
		slog.Group("g", "schedule", s))

	encoded, err := json.Marshal(map[string]any{"schedule": s, "pointer": &s})
	if err != nil {
		t.Fatal(err)
	}

	renderings := []string{s.String(), fmt.Sprintf("%+v", s), fmt.Sprintf("%#v", s), b.String(), j.String(),
		string(encoded)}
	for _, verb := range []string{"%v", "%s", "%d", "%q"} {
		renderings = append(renderings, fmt.Sprintf(verb, s), fmt.Sprintf(verb, &s))
	}

	for _, got := range renderings {
		if strings.Contains(got, secret) || strings.Contains(got, "InstanceIds") {
			t.Errorf("a rendering holds the input: %s", got)
		}
	}
}

// A CREDENTIAL SOURCE'S FAILURE IS SAID IN FIXED WORDS, keeping only a cancellation: what the
// source said (an STS refusal it quoted among it) is never quoted, and nothing is sent.
func TestACredentialFailureIsSaidInFixedWords(t *testing.T) {
	t.Parallel()

	for name, failure := range map[string]error{
		"a refusal it quoted": errors.New("sts said: " + secret),
		"a cancellation":      fmt.Errorf("%s: %w", secret, context.Canceled),
	} {
		f := &fake{answers: []func(http.ResponseWriter){answerJSON(arnBody)}}
		c := client(t, f)
		c.credentials = func(context.Context) (awssig.Credentials, error) { return awssig.Credentials{}, failure }

		_, err := c.Create(t.Context(), aWake())
		if !errors.Is(err, ErrCredentials) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v, want %v quoting nothing", name, err, ErrCredentials)
		}

		if errors.Is(failure, context.Canceled) != errors.Is(err, context.Canceled) {
			t.Errorf("%s: the cancellation was not kept: %v", name, err)
		}

		if n := len(f.requests()); n != 0 {
			t.Errorf("%s: %d requests were sent", name, n)
		}
	}
}

// A WAKE'S OWN INSTANCE IS THE ONE ITS SCHEDULE STARTS, whichever it is.
func TestAWakesOwnInstanceIsTheOneItsScheduleStarts(t *testing.T) {
	t.Parallel()

	w := aWake()
	w.Instance = "i-0a1b2c3d"

	f := &fake{answers: []func(http.ResponseWriter){answerJSON(arnBody)}}
	if _, err := client(t, f).Create(t.Context(), w); err != nil {
		t.Fatal(err)
	}

	var body struct {
		Target struct {
			Input string `json:"Input"`
		} `json:"Target"`
	}

	if err := json.Unmarshal(f.requests()[0].body, &body); err != nil || body.Target.Input != `{"InstanceIds":["i-0a1b2c3d"]}` {
		t.Errorf("a wake of i-0a1b2c3d sent input %q, %v", body.Target.Input, err)
	}
}
