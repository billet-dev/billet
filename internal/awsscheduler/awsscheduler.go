// Package awsscheduler is billet's client for the EventBridge Scheduler calls a control
// plane's idle stop needs (#2256): one one-time schedule that starts the plane's own
// instance at a time, created, replaced, read back and deleted. Scheduler speaks REST with
// JSON bodies, signed by billet's own signer for the service "scheduler".
//
// ONE KIND OF SCHEDULE. A Wake is a one-time `at()` schedule whose target is EC2's
// StartInstances on one instance, through a role Scheduler assumes; nothing here makes a
// recurring schedule or names another target, so a grant built from IAMActions starts
// nothing but what its role may.
//
// A SCHEDULE IS PROVED BY READING IT BACK. Create and Update answer that Scheduler took the
// request; only Get, compared field by field with Schedule.Is, says the schedule that will
// fire is the one asked for, which the idle stop requires before it stops its host.
//
// WHEN IT FIRES IS SCHEDULER'S, TO THE MINUTE. A one-time schedule with its flexible window
// off is invoked within a minute of its time, and at least once (AWS's EventBridge
// Scheduler user guide, read 2026-12-19): Is proves what was asked, not the second it
// fires, so a caller counts a minute of lateness and a start asked twice, which EC2 takes as
// one, into what it asks for. An update made close to a schedule's time can still be invoked
// as the schedule it replaced (the user guide's troubleshooting, read 2026-12-19), which no
// read back excludes: a caller moves a wake only while it is well ahead of its time.
//
// NOTHING AN ANSWER WROTE IS QUOTED. A refusal is its status and a code the service's model
// names, never its message.
//
// A LEAF BESIDE internal/awsmicrovm: billet's signer, its credential chain and config's
// partition rule, and nothing that reaches the ledger.
package awsscheduler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awssig"
	"github.com/billet-dev/billet/internal/config"
)

const (
	service = "scheduler"
	// dialTimeout bounds one connection's dial and its TLS handshake.
	dialTimeout = 10 * time.Second
	// timeout bounds one call: a single small request.
	timeout = 30 * time.Second
	// maxBody bounds what is read back: a schedule is a few kilobytes.
	maxBody = 256 << 10
	// maxAttempts bounds how many times a call is issued on a throttle or a 5xx. A create
	// asked again answers ConflictException if the first took (measured 2026-12-19), which
	// the caller reads back; the rest replace, read or delete one named schedule.
	maxAttempts = 3

	// StartInstancesTarget is the universal target that calls EC2's StartInstances
	// (measured 2026-12-19 in the aws partition).
	StartInstancesTarget = "arn:aws:scheduler:::aws-sdk:ec2:startInstances"

	// MaxRetries and MaxEventAge are the most a target's retry policy takes (the service's
	// model): 185 attempts, 24 hours.
	MaxRetries  = 185
	MaxEventAge = 24 * time.Hour
	// MinEventAge is the least it takes.
	MinEventAge = time.Minute
)

// The actions this client calls. A grant also needs iam:PassRole on the wake's role.
const (
	ActionCreate = "scheduler:CreateSchedule"
	ActionUpdate = "scheduler:UpdateSchedule"
	ActionGet    = "scheduler:GetSchedule"
	ActionDelete = "scheduler:DeleteSchedule"
)

// IAMActions is every action this client calls.
func IAMActions() []string { return []string{ActionCreate, ActionUpdate, ActionGet, ActionDelete} }

// Endpoint is Scheduler's regional endpoint.
func Endpoint(region string) string {
	return "https://scheduler." + region + "." + config.AWSDNSSuffix(region)
}

// ErrRedirected is an answer that was a redirect, which is never followed: the signed
// request would be replayed to wherever it pointed.
var ErrRedirected = errors.New("awsscheduler: the endpoint answered with a redirect, which is refused")

// ErrBadAnswer is a 2xx whose body is not what Scheduler answers.
var ErrBadAnswer = errors.New("awsscheduler: the answer is not what EventBridge Scheduler answers")

// ErrInvalidWake is a wake refused before it is sent.
var ErrInvalidWake = errors.New("awsscheduler: the wake was not sent")

// APIError is a refusal Scheduler answered: its status and its code, the latter only when
// the service's model names it. Its message is never kept.
type APIError struct {
	Status int
	// Code is the refusal's code, or "" when the answer named none the model knows.
	Code string
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = "an error code EventBridge Scheduler is not known to send"
	}

	return "awsscheduler: " + strconv.Itoa(e.Status) + " " + code
}

// Is lets errors.Is match an APIError by its code alone: a sentinel with only a Code.
func (e *APIError) Is(target error) bool {
	t, ok := target.(*APIError)

	return ok && t != nil && t.Status == 0 && t.Code != "" && t.Code == e.Code
}

// The refusals a caller decides from. ErrNotFound is a schedule Scheduler does not hold
// now (measured 2026-12-19 for a deleted one, on both Get and Delete); ErrConflict is a
// create of a name it holds, whatever the client token (measured 2026-12-19).
var (
	ErrNotFound     = &APIError{Code: "ResourceNotFoundException"}
	ErrConflict     = &APIError{Code: "ConflictException"}
	ErrValidation   = &APIError{Code: "ValidationException"}
	ErrAccessDenied = &APIError{Code: "AccessDeniedException"}
	ErrQuota        = &APIError{Code: "ServiceQuotaExceededException"}
	ErrThrottled    = &APIError{Code: "ThrottlingException"}
	ErrInternal     = &APIError{Code: "InternalServerException"}
)

// knownCodes are the codes the service's model (scheduler 2021-06-30, read 2026-12-19)
// names for these operations, and the ones every AWS API answers before its own handler;
// another is said as unrecognized, never quoted.
var knownCodes = map[string]bool{
	"AccessDeniedException": true, "ConflictException": true, "InternalServerException": true,
	"ResourceNotFoundException": true, "ServiceQuotaExceededException": true, "ThrottlingException": true,
	"ValidationException": true, "UnrecognizedClientException": true, "InvalidSignatureException": true,
	"ExpiredTokenException": true, "IncompleteSignature": true, "MissingAuthenticationToken": true,
	"ServiceUnavailableException": true,
}

// scheduleARNRe is a schedule's ARN as the service's model writes it.
var scheduleARNRe = regexp.MustCompile(`^arn:aws[a-z-]*:scheduler:[a-z0-9-]+:\d{12}:schedule/[0-9a-zA-Z_.-]+/[0-9a-zA-Z_.-]+$`)

// isScheduleARN answers whether arn is the ARN of the schedule name in group.
func isScheduleARN(arn, group, name string) bool {
	return scheduleARNRe.MatchString(arn) && strings.HasSuffix(arn, ":schedule/"+group+"/"+name)
}

// nameRe is a schedule's and a group's name as the service's model writes it.
var nameRe = regexp.MustCompile(`^[0-9a-zA-Z_.-]{1,64}$`)

// instanceRe is an EC2 instance id.
var instanceRe = regexp.MustCompile(`^i-[0-9a-f]{8}(?:[0-9a-f]{9})?$`)

// roleRe is an IAM role's ARN as the service's model writes it (measured 2026-12-19: a
// role ARN off this pattern is a ValidationException).
var roleRe = regexp.MustCompile(`^arn:aws[a-z-]*:iam::\d{12}:role/[\w+=,.@/-]+$`)

// queueRe is an SQS queue's ARN, the dead-letter queue a wake that fails lands in.
var queueRe = regexp.MustCompile(`^arn:aws[a-z-]*:sqs:[a-z0-9-]+:[0-9]{12}:[A-Za-z0-9_-]{1,80}$`)

// Wake is a one-time schedule that starts one instance at a time.
type Wake struct {
	// Name and Group name the schedule; an empty Group is Scheduler's default group.
	Name  string
	Group string
	// At is when it fires, to the second, in UTC.
	At time.Time
	// Instance is the instance it starts.
	Instance string
	// RoleARN is the role Scheduler assumes to start it, which Scheduler requires it may
	// assume before it takes the schedule (measured 2026-12-19).
	RoleARN string
	// DeadLetterARN is the SQS queue a wake whose start keeps failing lands in, or "".
	DeadLetterARN string
	// Retries and MaxAge are the target's retry policy.
	Retries int
	MaxAge  time.Duration
}

// isARN answers whether arn is w's schedule's.
func (w Wake) isARN(arn string) bool { return isScheduleARN(arn, w.group(), w.Name) }

func (w Wake) group() string {
	if w.Group == "" {
		return "default"
	}

	return w.Group
}

func (w Wake) check() error {
	switch {
	case !nameRe.MatchString(w.Name):
		return fmt.Errorf("%w: its name is not a schedule's name", ErrInvalidWake)
	case w.Group != "" && !nameRe.MatchString(w.Group):
		return fmt.Errorf("%w: its group is not a schedule group's name", ErrInvalidWake)
	case w.At.IsZero():
		return fmt.Errorf("%w: it names no time", ErrInvalidWake)
	case !instanceRe.MatchString(w.Instance):
		return fmt.Errorf("%w: it names no instance id", ErrInvalidWake)
	case !roleRe.MatchString(w.RoleARN):
		return fmt.Errorf("%w: its role is not a role's ARN", ErrInvalidWake)
	case w.DeadLetterARN != "" && !queueRe.MatchString(w.DeadLetterARN):
		return fmt.Errorf("%w: its dead-letter queue is not a queue's ARN", ErrInvalidWake)
	case w.Retries < 0 || w.Retries > MaxRetries:
		return fmt.Errorf("%w: its retries are outside 0 to %d", ErrInvalidWake, MaxRetries)
	case w.MaxAge < MinEventAge || w.MaxAge > MaxEventAge || w.MaxAge%time.Second != 0:
		return fmt.Errorf("%w: its event age is outside %s to %s in whole seconds", ErrInvalidWake,
			MinEventAge, MaxEventAge)
	}

	return nil
}

// expression is w's at() expression, in UTC to the second.
func (w Wake) expression() string {
	return "at(" + w.At.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05") + ")"
}

// input is the StartInstances request the target sends: one instance id, which check held to
// an id's shape, so nothing in it needs escaping.
func (w Wake) input() string { return `{"InstanceIds":["` + w.Instance + `"]}` }

// wire is a schedule as Scheduler takes and answers it, for the fields a Wake sets.
type wire struct {
	ClientToken                string         `json:"ClientToken,omitempty"`
	Name                       string         `json:"Name,omitempty"`
	GroupName                  string         `json:"GroupName,omitempty"`
	ScheduleExpression         string         `json:"ScheduleExpression"`
	ScheduleExpressionTimezone string         `json:"ScheduleExpressionTimezone"`
	FlexibleTimeWindow         flexibleWindow `json:"FlexibleTimeWindow"`
	ActionAfterCompletion      string         `json:"ActionAfterCompletion"`
	State                      string         `json:"State"`
	Target                     target         `json:"Target"`
	Arn                        string         `json:"Arn,omitempty"`
	KmsKeyArn                  string         `json:"KmsKeyArn,omitempty"`
}

type flexibleWindow struct {
	Mode                   string `json:"Mode"`
	MaximumWindowInMinutes *int   `json:"MaximumWindowInMinutes,omitempty"`
}

type target struct {
	Arn              string       `json:"Arn"`
	RoleArn          string       `json:"RoleArn"`
	Input            string       `json:"Input"`
	RetryPolicy      *retryPolicy `json:"RetryPolicy"`
	DeadLetterConfig *deadLetter  `json:"DeadLetterConfig,omitempty"`
}

type retryPolicy struct {
	MaximumEventAgeInSeconds *int `json:"MaximumEventAgeInSeconds"`
	MaximumRetryAttempts     *int `json:"MaximumRetryAttempts"`
}

type deadLetter struct {
	Arn string `json:"Arn"`
}

// body is w as a create or update request: a one-time schedule, deleted by Scheduler once
// it has run, with no flexible window, so it is due at At (and fired, as the package says,
// within a minute of it).
func (w Wake) body() wire {
	b := wire{
		GroupName:                  w.Group,
		ScheduleExpression:         w.expression(),
		ScheduleExpressionTimezone: "UTC",
		FlexibleTimeWindow:         flexibleWindow{Mode: "OFF"},
		ActionAfterCompletion:      "DELETE",
		State:                      "ENABLED",
		Target: target{
			Arn: StartInstancesTarget, RoleArn: w.RoleARN, Input: w.input(),
			RetryPolicy: &retryPolicy{
				MaximumEventAgeInSeconds: new(int(w.MaxAge / time.Second)), MaximumRetryAttempts: new(w.Retries),
			},
		},
	}

	if w.DeadLetterARN != "" {
		b.Target.DeadLetterConfig = &deadLetter{Arn: w.DeadLetterARN}
	}

	return b
}

// Schedule is a schedule as Scheduler answers it.
type Schedule struct {
	ARN, Name, Group     string
	Expression, Timezone string
	// KMSKey is the customer-managed key Scheduler encrypts the schedule under, or "".
	KMSKey                string
	State                 string
	ActionAfterCompletion string
	FlexibleMode          string
	FlexibleWindow        *int
	TargetARN, RoleARN    string
	// Input is what the target sends, whatever Scheduler holds: it is compared, never
	// rendered (Schedule's renderings leave it out), since a schedule that is not the wake can
	// carry anything there.
	Input         string
	DeadLetterARN string
	// Retries and MaxAge are the target's retry policy, -1 and 0 where Scheduler answered
	// none, which no wake has.
	Retries int
	MaxAge  time.Duration
}

// ScheduleOf is the schedule Scheduler holds once it took w as written: what a Get answers
// for it, which Is holds to w. A stand-in for Scheduler answers it.
func ScheduleOf(w Wake) Schedule {
	return Schedule{
		Name: w.Name, Group: w.group(), Expression: w.expression(), Timezone: "UTC", State: "ENABLED",
		ActionAfterCompletion: "DELETE", FlexibleMode: "OFF", TargetARN: StartInstancesTarget, RoleARN: w.RoleARN,
		Input: w.input(), DeadLetterARN: w.DeadLetterARN, Retries: w.Retries, MaxAge: w.MaxAge,
	}
}

// Is answers whether s is exactly the schedule w asks for: the same name and group, due at
// w's second in UTC, enabled, deleted once it has run, with no flexible window, sending
// StartInstances exactly w's input (byte for byte, so no field beside the one instance, a
// DryRun among them, rides along) through w's role, retried as w says and landing where w
// says, under no key of its own: a customer-managed key would need its role's kms:Decrypt at
// the moment it fires, which nothing proves now. Anything else is not w's, and nothing is w's
// that its own check refuses.
func (s Schedule) Is(w Wake) bool {
	return w.check() == nil && s.KMSKey == "" && s.Input == w.input() && s.Name == w.Name && s.Group == w.group() &&
		s.Expression == w.expression() && s.Timezone == "UTC" &&
		s.State == "ENABLED" && s.ActionAfterCompletion == "DELETE" &&
		s.FlexibleMode == "OFF" && s.FlexibleWindow == nil &&
		s.TargetARN == StartInstancesTarget && s.RoleARN == w.RoleARN &&
		s.DeadLetterARN == w.DeadLetterARN &&
		s.Retries == w.Retries && s.MaxAge == w.MaxAge
}

// Client calls EventBridge Scheduler in one region.
//
//nolint:recvcheck // The redaction methods take a value receiver; the calls need the pointer.
type Client struct {
	http     *http.Client
	endpoint string
	region   string
	// credentials is the credential source's one method, held as a function so no rendering of
	// the client, its fallback for a verb it does not know among them, walks into what the
	// source holds.
	credentials func(context.Context) (awssig.Credentials, error)
	clock       func() time.Time
	sleep       func(context.Context, time.Duration) error
}

// New builds a client for region; an empty endpoint is the regional one.
func New(region, endpoint string, creds awscreds.Source, httpClient *http.Client) *Client {
	if creds == nil {
		creds = awscreds.Default()
	}

	if httpClient == nil {
		// NO IDLE CONNECTION IS KEPT: the transport reports bytes an idle connection receives
		// unasked through the standard logger, quoting them, and a wake is asked a few times
		// an idle stop, so a fresh connection each costs nothing.
		httpClient = &http.Client{Timeout: timeout, Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true, ForceAttemptHTTP2: false,
			// A DIAL AND A HANDSHAKE ARE BOUNDED OF THEIR OWN: the transport finishes one
			// begun for a request that ended, so an endpoint that takes the connection and
			// never answers its handshake would otherwise hold it.
			DialContext:           (&net.Dialer{Timeout: dialTimeout}).DialContext,
			TLSHandshakeTimeout:   dialTimeout,
			ResponseHeaderTimeout: timeout,
		}}
	}

	hc := *httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return ErrRedirected }

	if endpoint == "" {
		endpoint = Endpoint(region)
	}

	return &Client{http: &hc, endpoint: strings.TrimRight(endpoint, "/"), region: region, credentials: creds.Credentials,
		clock: time.Now, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// String names the client by its endpoint: it holds a credential source, which a rendering
// would otherwise walk into.
func (c Client) String() string { return "awsscheduler.Client{endpoint=" + c.endpoint + "}" }

// GoString covers %#v.
func (c Client) GoString() string { return c.String() }

// Format catches every verb.
func (c Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

// LogValue is the slog-safe rendering.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Create creates w, answering its ARN. A name Scheduler holds already is ErrConflict.
func (c *Client) Create(ctx context.Context, w Wake) (string, error) {
	if err := w.check(); err != nil {
		return "", err
	}

	var out struct {
		ScheduleArn string `json:"ScheduleArn"`
	}

	body := w.body()
	body.ClientToken = clientToken()

	if err := c.call(ctx, http.MethodPost, "/schedules/"+w.Name, nil, body, &out); err != nil {
		return "", err
	}

	if !w.isARN(out.ScheduleArn) {
		return "", ErrBadAnswer
	}

	return out.ScheduleArn, nil
}

// Update replaces the schedule w names with w whole. A name Scheduler does not hold is
// ErrNotFound.
func (c *Client) Update(ctx context.Context, w Wake) error {
	if err := w.check(); err != nil {
		return err
	}

	body := w.body()
	body.ClientToken = clientToken()

	var out struct {
		ScheduleArn string `json:"ScheduleArn"`
	}

	if err := c.call(ctx, http.MethodPut, "/schedules/"+w.Name, nil, body, &out); err != nil {
		return err
	}

	if !w.isARN(out.ScheduleArn) {
		return ErrBadAnswer
	}

	return nil
}

// Get reads the schedule name in group ("" the default group). One Scheduler does not hold
// is ErrNotFound, which is never proof it will not fire: only a Get that answers it is.
func (c *Client) Get(ctx context.Context, name, group string) (Schedule, error) {
	if !nameRe.MatchString(name) || (group != "" && !nameRe.MatchString(group)) {
		return Schedule{}, fmt.Errorf("%w: not a schedule's name", ErrInvalidWake)
	}

	var got wire
	if err := c.call(ctx, http.MethodGet, "/schedules/"+name, groupQuery(group), nil, &got); err != nil {
		return Schedule{}, err
	}

	// THE SCHEDULE ASKED FOR, or no answer: one naming another, or none, is not a read.
	wantGroup := group
	if wantGroup == "" {
		wantGroup = "default"
	}

	if got.Name != name || got.GroupName != wantGroup || !isScheduleARN(got.Arn, wantGroup, name) {
		return Schedule{}, ErrBadAnswer
	}

	s := Schedule{
		ARN: got.Arn, Name: got.Name, Group: got.GroupName,
		Expression: got.ScheduleExpression, Timezone: got.ScheduleExpressionTimezone,
		State: got.State, ActionAfterCompletion: got.ActionAfterCompletion,
		FlexibleMode: got.FlexibleTimeWindow.Mode, FlexibleWindow: got.FlexibleTimeWindow.MaximumWindowInMinutes,
		TargetARN: got.Target.Arn, RoleARN: got.Target.RoleArn, Input: got.Target.Input,
		KMSKey: got.KmsKeyArn,
	}

	if got.Target.DeadLetterConfig != nil {
		s.DeadLetterARN = got.Target.DeadLetterConfig.Arn
	}

	s.Retries = -1

	// AN AGE OUTSIDE THE MODEL'S RANGE IS NONE, read before it is multiplied, so no answer
	// overflows into one a wake has.
	if p := got.Target.RetryPolicy; p != nil && p.MaximumRetryAttempts != nil && p.MaximumEventAgeInSeconds != nil &&
		*p.MaximumEventAgeInSeconds >= int(MinEventAge/time.Second) &&
		*p.MaximumEventAgeInSeconds <= int(MaxEventAge/time.Second) {
		s.Retries = *p.MaximumRetryAttempts
		s.MaxAge = time.Duration(*p.MaximumEventAgeInSeconds) * time.Second
	}

	return s, nil
}

// Delete deletes the schedule name in group. One Scheduler does not hold is ErrNotFound.
func (c *Client) Delete(ctx context.Context, name, group string) error {
	if !nameRe.MatchString(name) || (group != "" && !nameRe.MatchString(group)) {
		return fmt.Errorf("%w: not a schedule's name", ErrInvalidWake)
	}

	query := url.Values{"clientToken": {clientToken()}}
	if group != "" {
		query.Set("groupName", group)
	}

	return c.call(ctx, http.MethodDelete, "/schedules/"+name, query, nil, nil)
}

func groupQuery(group string) url.Values {
	if group == "" {
		return nil
	}

	return url.Values{"groupName": {group}}
}

// clientToken is a change's idempotency token, made once a call and sent on each of its
// attempts, so a retried change is one change. Scheduler refuses a create, an update or a
// delete without one as a ValidationException (measured 2026-12-19); the SDKs make one.
func clientToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}

// call sends one request and decodes a 2xx answer into out (nil for none), asking again on a
// throttle or a 5xx.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var payload []byte

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("awsscheduler: encode the request: %w", err)
		}

		payload = b
	}

	target := c.endpoint + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	var lastErr error

	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := c.sleep(ctx, time.Duration(attempt)*time.Second); err != nil {
				return err
			}
		}

		status, answer, apiErr, err := c.once(ctx, method, target, payload)
		if err != nil {
			return err
		}

		if apiErr == nil {
			if out == nil {
				return nil
			}

			if err := json.Unmarshal(answer, out); err != nil {
				return ErrBadAnswer
			}

			return nil
		}

		if status < 500 && status != http.StatusTooManyRequests && apiErr.Code != ErrThrottled.Code {
			return apiErr
		}

		lastErr = apiErr
	}

	return lastErr
}

// once is one signed request: its status, and its body or, for a refusal, its status and
// its code.
func (c *Client) once(ctx context.Context, method, target string, payload []byte) (int, []byte, *APIError, error) {
	creds, err := c.credentials(ctx)
	if err != nil {
		return 0, nil, nil, credentialFailure(err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		// FIXED WORDS: the error quotes the URL, an endpoint a caller chose among it.
		return 0, nil, nil, errors.New("awsscheduler: the request could not be built")
	}

	req.ContentLength = int64(len(payload))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if err := awssig.Sign(req, payload, creds, c.region, service, c.clock()); err != nil {
		return 0, nil, nil, fmt.Errorf("awsscheduler: sign: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, transportFailure(ctx, err)
	}

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		// A REFUSAL WHOSE BODY BROKE OFF IS STILL ITS STATUS, a throttle or a 5xx asked again,
		// its code read from the header alone; a cancellation is still a cancellation.
		if resp.StatusCode >= 300 && ctx.Err() == nil {
			return resp.StatusCode, nil, &APIError{Status: resp.StatusCode, Code: errorCode(resp.Header, nil)}, nil
		}

		return 0, nil, nil, transportFailure(ctx, err)
	}

	// A REFUSAL IS ITS STATUS FIRST, so one too long is still a throttle or a 5xx asked
	// again, its code read from the header alone.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(answer) > maxBody {
			answer = nil
		}

		return resp.StatusCode, nil, &APIError{Status: resp.StatusCode, Code: errorCode(resp.Header, answer)}, nil
	}

	if len(answer) > maxBody {
		return 0, nil, nil, fmt.Errorf("%w: it is over %d bytes", ErrBadAnswer, maxBody)
	}

	return resp.StatusCode, answer, nil, nil
}

// transportFailure is a request that failed before Scheduler answered, in fixed words: what
// the HTTP client says quotes the request's URL. A cancellation and an elapsed deadline keep
// their sentinels.
func transportFailure(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, ErrRedirected):
		return ErrRedirected
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		// The client's own timeout can fire before this context's, which then says nothing.
		cause := ctx.Err()
		if cause == nil {
			cause = context.DeadlineExceeded
		}

		return fmt.Errorf("awsscheduler: %w", cause)
	}

	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok && dnsErr != nil {
		return errors.New("awsscheduler: the endpoint's name did not resolve")
	}

	return errors.New("awsscheduler: the request failed before EventBridge Scheduler answered")
}

// errorCode is a refusal's code, from its header (measured 2026-12-19: the code, then a
// colon and a URL) or its body's __type, kept only when the model names it.
func errorCode(h http.Header, body []byte) string {
	code, _, _ := strings.Cut(h.Get("X-Amzn-Errortype"), ":")

	if code == "" {
		var doc struct {
			Type string `json:"__type"`
		}

		if json.Unmarshal(body, &doc) == nil {
			code = doc.Type
			if i := strings.LastIndexByte(code, '#'); i >= 0 {
				code = code[i+1:]
			}

			code, _, _ = strings.Cut(code, ":")
		}
	}

	code = strings.TrimSpace(code)
	if !knownCodes[code] {
		return ""
	}

	return code
}

// ErrCredentials is a failure to resolve this host's AWS credentials.
var ErrCredentials = errors.New("awsscheduler: this host's AWS credentials could not be had")

// credentialFailure is a failure to resolve credentials in fixed words, keeping only
// cancellation and an elapsed deadline: what the credential source said (an STS refusal it
// quoted among it) is its own, and nothing of it is read as this service's.
func credentialFailure(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: %w", ErrCredentials, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", ErrCredentials, context.DeadlineExceeded)
	default:
		return ErrCredentials
	}
}

// String renders s without its input.
func (s Schedule) String() string {
	return fmt.Sprintf("awsscheduler.Schedule{ARN=%s Name=%s Group=%s Expression=%s Timezone=%s KMSKey=%t State=%s "+
		"ActionAfterCompletion=%s FlexibleMode=%s Window=%t Target=%s Role=%s Input=[omitted] DeadLetter=%s Retries=%d "+
		"MaxAge=%s}", s.ARN, s.Name, s.Group, s.Expression, s.Timezone, s.KMSKey != "", s.State,
		s.ActionAfterCompletion, s.FlexibleMode, s.FlexibleWindow != nil, s.TargetARN, s.RoleARN, s.DeadLetterARN,
		s.Retries, s.MaxAge)
}

// GoString covers %#v.
func (s Schedule) GoString() string { return s.String() }

// Format catches every verb.
func (s Schedule) Format(f fmt.State, _ rune) { fmt.Fprint(f, s.String()) }

// LogValue is the slog-safe rendering.
func (s Schedule) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalJSON is the rendering, as a string, so an encoder leaves the input out as well.
func (s Schedule) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }
