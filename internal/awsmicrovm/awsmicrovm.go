// Package awsmicrovm is billet's client for the Lambda MicroVM calls a managed browser
// session needs (ADR-057, #1031): run one, read one, list an image version's, terminate
// one, and mint a token for one port of one. Lambda MicroVMs speak REST with JSON
// bodies (API version 2025-09-09), signed by billet's own signer for the service
// "lambda".
//
// NO SUSPEND AND NO RESUME. A resumed MicroVM cannot prove a fork of its own (the
// record, 2026-12-08), so no spare is offered and nothing here suspends or resumes:
// IAMActions is exactly what is called, and a node's grant is built from it, so a
// node cannot be the one that suspends a session.
//
// NOTHING AN ANSWER WROTE IS QUOTED. A refusal is said by its status and by a code from
// the service's own model, never by its message; a code outside the model is said as
// unrecognized. A MicroVM's stateReason is AWS's text, kept bounded and labelled, and
// an endpoint is kept only in the shape Lambda answers it, since a token is sent there.
//
// A LEAF BESIDE internal/awsefs: billet's signer, its credential chain and config's
// partition rule, and nothing that reaches the ledger.
package awsmicrovm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/config"
)

const (
	service    = "lambda"
	apiVersion = "/2025-09-09"
	// timeout bounds one call: a single small request.
	timeout = 30 * time.Second
	// maxBody bounds what is read back: a page is at most 50 MicroVMs of a few hundred
	// bytes each.
	maxBody = 1 << 20
	// maxAttempts bounds how many times a call is issued on a throttle or a 5xx. A run
	// carries its client token, a terminate is idempotent by the service's model, and
	// the rest read or mint a token, so asking again is safe.
	maxAttempts = 3
	// pageSize is the most ListMicrovms answers a page (the service's model).
	pageSize = 50
	// maxPages bounds a listing at 10,000 MicroVMs of one image version. A listing that
	// runs past it is an error, never a short answer.
	maxPages = 200
	// MaxPayload is the most a run hook's payload may hold (the service's model).
	MaxPayload = 4096
	// MaxDuration is the longest a MicroVM may run, its suspended time counted (the
	// service's model and AWS's documentation).
	MaxDuration = 8 * time.Hour
	// MaxClientToken is the longest client token a run takes (the service's model).
	MaxClientToken = 128
	// tokenHeader is the one header an auth token's answer names (measured 2026-12-05).
	tokenHeader = "X-aws-proxy-auth"
)

// The actions this client calls.
const (
	ActionRun       = "lambda:RunMicrovm"
	ActionGet       = "lambda:GetMicrovm"
	ActionList      = "lambda:ListMicrovms"
	ActionTerminate = "lambda:TerminateMicrovm"
	ActionToken     = "lambda:CreateMicrovmAuthToken"
	// ActionPassConnector is authorized on a run for each network connector it names
	// (measured 2026-12-05: a run naming INTERNET_EGRESS without it was refused, the
	// refusal naming that connector); a grant names the connectors it may pass.
	ActionPassConnector = "lambda:PassNetworkConnector"
)

// IAMActions is every action this client calls. ActionPassConnector is granted apart,
// on the connectors a deployment names.
func IAMActions() []string {
	return []string{ActionRun, ActionGet, ActionList, ActionTerminate, ActionToken}
}

// Endpoint is Lambda's regional endpoint.
func Endpoint(region string) string {
	return "https://lambda." + region + "." + config.AWSDNSSuffix(region)
}

// ErrRedirected is an answer that was a redirect, which is never followed: a run's
// body would be replayed to wherever it pointed.
var ErrRedirected = errors.New("awsmicrovm: the endpoint answered with a redirect, which is refused")

// ErrBadID is an id that is not a MicroVM's as Lambda writes one. It is refused before
// it is asked, because Lambda answers a malformed id as one not found (measured
// 2026-12-08), which a caller would otherwise read as AWS's word about a real MicroVM.
var ErrBadID = errors.New("awsmicrovm: not a MicroVM id")

// ErrBadAnswer is a 2xx answer that is not what Lambda answers: not JSON, a required
// field missing, a state the model does not name, an id or an endpoint not in Lambda's
// shape. It is could-not-tell, never a MicroVM's state.
var ErrBadAnswer = errors.New("awsmicrovm: the answer is not what Lambda answers")

// APIError is a refusal Lambda answered: its status and its code, the latter only when
// the service's model names it. Its message is never kept.
type APIError struct {
	Status int
	// Code is the refusal's code, or "" when the answer named none the model knows.
	Code string
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = "an error code Lambda MicroVMs is not known to send"
	}

	return "awsmicrovm: " + strconv.Itoa(e.Status) + " " + code
}

// Is lets errors.Is match an APIError by its code alone: a sentinel with only a Code.
func (e *APIError) Is(target error) bool {
	t, ok := target.(*APIError)

	return ok && t.Status == 0 && t.Code != "" && t.Code == e.Code
}

// The refusals a caller decides from. ErrNotFound is AWS's answer and never proof a
// MicroVM is gone (ADR-057): only TERMINATED is.
var (
	ErrNotFound      = &APIError{Code: "ResourceNotFoundException"}
	ErrConflict      = &APIError{Code: "ConflictException"}
	ErrValidation    = &APIError{Code: "ValidationException"}
	ErrAccessDenied  = &APIError{Code: "AccessDeniedException"}
	ErrQuota         = &APIError{Code: "ServiceQuotaExceededException"}
	ErrNoCapacity    = &APIError{Code: "InsufficientCapacityException"}
	ErrThrottled     = &APIError{Code: "ThrottlingException"}
	ErrInternalError = &APIError{Code: "InternalServerException"}
)

// knownCodes are the codes the service's model (lambda-microvms 2025-09-09, read
// 2026-12-08) names for these operations, and the ones every AWS API answers before
// its own handler; another is said as unrecognized, never quoted.
var knownCodes = map[string]bool{
	"AccessDeniedException": true, "ConflictException": true, "InsufficientCapacityException": true,
	"InternalServerException": true, "ResourceNotFoundException": true, "ServiceQuotaExceededException": true,
	"ThrottlingException": true, "ValidationException": true,
	"UnrecognizedClientException": true, "InvalidSignatureException": true, "ExpiredTokenException": true,
	"IncompleteSignature": true, "MissingAuthenticationToken": true, "ServiceUnavailableException": true,
}

// State is a MicroVM's state, one the service's model names.
type State string

// The states, as the service's model names them.
const (
	StatePending     State = "PENDING"
	StateRunning     State = "RUNNING"
	StateSuspending  State = "SUSPENDING"
	StateSuspended   State = "SUSPENDED"
	StateTerminating State = "TERMINATING"
	StateTerminated  State = "TERMINATED"
)

func (s State) known() bool {
	switch s {
	case StatePending, StateRunning, StateSuspending, StateSuspended, StateTerminating, StateTerminated:
		return true
	}

	return false
}

// MicroVM is one MicroVM as Lambda answered it.
type MicroVM struct {
	ID    string
	State State
	// Endpoint is the host its HTTPS endpoint is reached at, held to Lambda's shape;
	// empty in a listing, which does not carry it.
	Endpoint     string
	ImageARN     string
	ImageVersion string
	// MaximumDuration is what its run asked; zero in a listing.
	MaximumDuration time.Duration
	StartedAt       time.Time
	// TerminatedAt is zero until it is TERMINATED.
	TerminatedAt time.Time
	// StateReason is AWS's text, bounded, with control characters replaced. It is not
	// known whether a hook's answer can reach it, so it is shown only as AWS's.
	StateReason string
}

// IdlePolicy is when Lambda may suspend an idle MicroVM. A session's run names one
// whose idle bound is past its lifetime, so that Lambda never suspends a session for
// idling (ADR-057); Lambda accepts an idle bound longer than the run (measured
// 2026-12-08).
type IdlePolicy struct {
	MaxIdle    time.Duration
	Suspended  time.Duration
	AutoResume bool
}

// RunInput is one run. ImageVersion and ClientToken are required by billet, never by
// the service: a session runs the version its golden recorded, and a run is asked
// again with its token after a lost answer.
type RunInput struct {
	Image        string
	ImageVersion string
	// Ingress and Egress are the network connectors' ARNs.
	Ingress []string
	Egress  []string
	// Payload is the run hook's payload. It is never logged or quoted.
	Payload         string
	MaximumDuration time.Duration
	ClientToken     string
	Idle            *IdlePolicy
}

func (in RunInput) check() error {
	switch {
	case in.Image == "" || len(in.Image) > 256:
		return errors.New("awsmicrovm: a run names an image of 1 to 256 bytes")
	case in.ImageVersion == "" || len(in.ImageVersion) > 2048 || strings.ContainsFunc(in.ImageVersion, isSpace):
		return errors.New("awsmicrovm: a run names its image version")
	case in.ClientToken == "" || len(in.ClientToken) > MaxClientToken:
		return fmt.Errorf("awsmicrovm: a run carries a client token of 1 to %d bytes", MaxClientToken)
	case len(in.Payload) > MaxPayload:
		return fmt.Errorf("awsmicrovm: a run hook's payload is at most %d bytes", MaxPayload)
	case in.MaximumDuration < time.Second || in.MaximumDuration > MaxDuration ||
		in.MaximumDuration%time.Second != 0:
		return fmt.Errorf("awsmicrovm: a run's maximum duration is whole seconds from 1 s to %s", MaxDuration)
	case len(in.Ingress) > 10 || len(in.Egress) > 10:
		return errors.New("awsmicrovm: a run names at most ten connectors each way")
	}

	if p := in.Idle; p != nil {
		if p.MaxIdle < time.Minute || p.MaxIdle%time.Second != 0 || p.Suspended < 0 || p.Suspended%time.Second != 0 ||
			p.MaxIdle.Seconds() > math.MaxInt32 || p.Suspended.Seconds() > math.MaxInt32 {
			return errors.New("awsmicrovm: an idle policy is whole seconds, idling at least a minute")
		}
	}

	return nil
}

func isSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f'
}

// Token is a credential for one port of one MicroVM's endpoint, sent in the header
// Header names. It redacts itself on every rendering path.
type Token struct{ v *string }

// Header is the header a token is sent in.
func (Token) Header() string { return tokenHeader }

// Reveal is the token's value, for the one request header that carries it.
func (t Token) Reveal() string {
	if t.v == nil {
		return ""
	}

	return *t.v
}

func (Token) String() string                 { return "[redacted]" }
func (t Token) GoString() string             { return t.String() }
func (t Token) Format(f fmt.State, _ rune)   { fmt.Fprint(f, t.String()) }
func (t Token) LogValue() slog.Value         { return slog.StringValue(t.String()) }
func (t Token) MarshalJSON() ([]byte, error) { return json.Marshal(t.String()) }

// Client calls Lambda MicroVMs in one region.
//
//nolint:recvcheck // The redaction methods take a value receiver, as awsefs.Client's do; the calls need the pointer.
type Client struct {
	http     *http.Client
	endpoint string
	region   string
	creds    awscreds.Source
	clock    func() time.Time
	sleep    func(context.Context, time.Duration) error
}

// New builds a client for region; an empty endpoint is the regional one.
func New(region, endpoint string, creds awscreds.Source, httpClient *http.Client) *Client {
	if creds == nil {
		creds = awscreds.Default()
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	hc := *httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return ErrRedirected }

	if endpoint == "" {
		endpoint = Endpoint(region)
	}

	return &Client{http: &hc, endpoint: strings.TrimRight(endpoint, "/"), region: region, creds: creds,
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

// String names the client by its endpoint: it holds a credential source, which a
// rendering would otherwise walk into.
func (c Client) String() string { return "awsmicrovm.Client{endpoint=" + c.endpoint + "}" }

// GoString covers %#v.
func (c Client) GoString() string { return c.String() }

// Format catches every verb.
func (c Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

// LogValue is the slog-safe rendering.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// idRe is a MicroVM's id as Lambda writes it (measured 2026-12-05 to 2026-12-08: every
// one of about 200 ids).
var idRe = regexp.MustCompile(`^microvm-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidID says whether id is a MicroVM's id as Lambda writes one.
func ValidID(id string) bool { return idRe.MatchString(id) }

// endpointRe is a MicroVM's endpoint host as Lambda answers it (measured 2026-12-05 and
// 2026-12-08 in us-west-2: "<uuid>.lambda-microvm.us-west-2.on.aws"); the region is
// matched by the caller.
var endpointRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.lambda-microvm\.([a-z0-9-]+)\.on\.aws$`)

// imageARNRe is an image's ARN as the service's model writes it, with a partition, a
// region and a 12-digit account.
var imageARNRe = regexp.MustCompile(`^arn:aws[a-z-]*:lambda:[a-z0-9-]+:[0-9]{12}:microvm-image:[^\s]+$`)

// call sends one request and decodes a 2xx answer into out (nil for none).
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	var payload []byte

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("awsmicrovm: encode the request: %w", err)
		}

		payload = b
	}

	target := c.endpoint + apiVersion + path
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

// once is one signed request: its status, and its body or, for a refusal, its status
// and its code.
func (c *Client) once(ctx context.Context, method, target string, payload []byte) (int, []byte, *APIError, error) {
	creds, err := c.creds.Credentials(ctx)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("awsmicrovm: aws credentials: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// THE HOST IS THE CLIENT'S OWN ENDPOINT: a caller's values reach only the escaped
	// path and the encoded query.
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload)) //nolint:gosec // G704: the host is the client's endpoint, as above
	if err != nil {
		return 0, nil, nil, fmt.Errorf("awsmicrovm: build the request: %w", err)
	}

	req.ContentLength = int64(len(payload))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	if err := awssig.Sign(req, payload, creds, c.region, service, c.clock()); err != nil {
		return 0, nil, nil, fmt.Errorf("awsmicrovm: sign: %w", err)
	}

	resp, err := c.http.Do(req) //nolint:gosec // G704: the host is the client's endpoint, as above
	if err != nil {
		if errors.Is(err, ErrRedirected) {
			return 0, nil, nil, ErrRedirected
		}

		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, nil, fmt.Errorf("awsmicrovm: %w", ctx.Err())
		}

		return 0, nil, nil, errors.New("awsmicrovm: the request failed before Lambda answered")
	}

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, nil, errors.New("awsmicrovm: the answer could not be read")
	}

	if len(answer) > maxBody {
		return 0, nil, nil, fmt.Errorf("awsmicrovm: the answer is over %d bytes", maxBody)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, answer, nil, nil
	}

	return resp.StatusCode, nil, &APIError{Status: resp.StatusCode, Code: errorCode(resp.Header, answer)}, nil
}

// errorCode is a refusal's code: the x-amzn-ErrorType header's, up to its colon
// (measured 2026-12-08: "ResourceNotFoundException:http://internal.amazon.com/coral/
// com.amazonaws.lambda.microvms/", with a body of only a message), else a body's
// "__type" or "code", past any namespace; "" for one the model does not name.
func errorCode(h http.Header, body []byte) string {
	code, _, _ := strings.Cut(h.Get("X-Amzn-Errortype"), ":")

	if code == "" {
		var doc struct {
			Type string `json:"__type"`
			Code string `json:"code"`
		}

		if json.Unmarshal(body, &doc) == nil {
			code = doc.Type
			if code == "" {
				code = doc.Code
			}

			if i := strings.LastIndexByte(code, '#'); i >= 0 {
				code = code[i+1:]
			}
		}
	}

	code = strings.TrimSpace(code)
	if !knownCodes[code] {
		return ""
	}

	return code
}

// epoch is a timestamp as Lambda writes one: seconds since the epoch, a fraction after
// (measured 2026-12-08: 1.796718627299E9).
type epoch float64

func (e *epoch) time() time.Time {
	if e == nil || *e <= 0 {
		return time.Time{}
	}

	sec, frac := math.Modf(float64(*e))

	return time.Unix(int64(sec), int64(math.Round(frac*1e3))*int64(time.Millisecond)).UTC()
}

// wireVM is a MicroVM as a run, a read and a listing answer it; fields the model adds
// later are ignored, and every one billet reads is checked.
type wireVM struct {
	ID              string  `json:"microvmId"`
	State           State   `json:"state"`
	Endpoint        *string `json:"endpoint"`
	ImageARN        string  `json:"imageArn"`
	ImageVersion    string  `json:"imageVersion"`
	MaximumDuration *int64  `json:"maximumDurationInSeconds"`
	StartedAt       *epoch  `json:"startedAt"`
	TerminatedAt    *epoch  `json:"terminatedAt"`
	StateReason     *string `json:"stateReason"`
}

// vm is w held to what Lambda answers; listed is a listing's item, which carries no
// endpoint and no maximum.
func (c *Client) vm(w wireVM, listed bool) (MicroVM, error) {
	if !ValidID(w.ID) || !w.State.known() || !imageARNRe.MatchString(w.ImageARN) || w.ImageVersion == "" ||
		len(w.ImageVersion) > 2048 || w.StartedAt == nil || w.StartedAt.time().IsZero() {
		return MicroVM{}, ErrBadAnswer
	}

	m := MicroVM{ID: w.ID, State: w.State, ImageARN: w.ImageARN, ImageVersion: w.ImageVersion,
		StartedAt: w.StartedAt.time(), TerminatedAt: w.TerminatedAt.time()}

	if !listed {
		if w.Endpoint == nil || w.MaximumDuration == nil || *w.MaximumDuration < 1 ||
			*w.MaximumDuration > int64(MaxDuration/time.Second) {
			return MicroVM{}, ErrBadAnswer
		}

		sub := endpointRe.FindStringSubmatch(*w.Endpoint)
		if len(sub) != 2 || sub[1] != c.region {
			return MicroVM{}, ErrBadAnswer
		}

		m.Endpoint = *w.Endpoint
		m.MaximumDuration = time.Duration(*w.MaximumDuration) * time.Second
	}

	if w.StateReason != nil {
		m.StateReason = bounded(*w.StateReason, 256)
	}

	return m, nil
}

func bounded(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}

		return r
	}, s)

	if len(s) > most {
		return s[:most] + "..."
	}

	return s
}

// Run asks for one MicroVM. Its client token makes asking again after a lost answer
// the same run (AWS's documentation; not measured): a caller records the token before
// it asks.
func (c *Client) Run(ctx context.Context, in RunInput) (MicroVM, error) {
	if err := in.check(); err != nil {
		return MicroVM{}, err
	}

	body := map[string]any{
		"imageIdentifier":          in.Image,
		"imageVersion":             in.ImageVersion,
		"maximumDurationInSeconds": int64(in.MaximumDuration / time.Second),
		"clientToken":              in.ClientToken,
		"ingressNetworkConnectors": nonNil(in.Ingress),
		"egressNetworkConnectors":  nonNil(in.Egress),
	}

	if in.Payload != "" {
		body["runHookPayload"] = in.Payload
	}

	if p := in.Idle; p != nil {
		body["idlePolicy"] = map[string]any{
			"maxIdleDurationSeconds":   int64(p.MaxIdle / time.Second),
			"suspendedDurationSeconds": int64(p.Suspended / time.Second),
			"autoResumeEnabled":        p.AutoResume,
		}
	}

	var w wireVM
	if err := c.call(ctx, http.MethodPost, "/microvms", nil, body, &w); err != nil {
		return MicroVM{}, err
	}

	return c.vm(w, false)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}

	return s
}

// Get reads one MicroVM. ErrNotFound is AWS's answer, never proof it is gone.
func (c *Client) Get(ctx context.Context, id string) (MicroVM, error) {
	if !ValidID(id) {
		return MicroVM{}, ErrBadID
	}

	var w wireVM
	if err := c.call(ctx, http.MethodGet, "/microvms/"+url.PathEscape(id), nil, nil, &w); err != nil {
		return MicroVM{}, err
	}

	m, err := c.vm(w, false)
	if err == nil && m.ID != id {
		return MicroVM{}, ErrBadAnswer
	}

	return m, err
}

// List is every MicroVM of one image version Lambda lists, TERMINATED ones among them,
// or an error: never a short answer, since a caller frees what a listing lacks.
func (c *Client) List(ctx context.Context, image, version string) ([]MicroVM, error) {
	if image == "" || version == "" {
		return nil, errors.New("awsmicrovm: a listing names an image and its version")
	}

	var all []MicroVM

	seen := map[string]bool{}
	next := ""

	for range maxPages {
		q := url.Values{"imageIdentifier": {image}, "imageVersion": {version},
			"maxResults": {strconv.Itoa(pageSize)}}
		if next != "" {
			q.Set("nextToken", next)
		}

		var page struct {
			Items     *[]wireVM `json:"items"`
			NextToken *string   `json:"nextToken"`
		}

		if err := c.call(ctx, http.MethodGet, "/microvms", q, nil, &page); err != nil {
			return nil, err
		}

		if page.Items == nil || len(*page.Items) > pageSize {
			return nil, ErrBadAnswer
		}

		for _, w := range *page.Items {
			m, err := c.vm(w, true)
			if err != nil {
				return nil, err
			}

			if seen[m.ID] {
				return nil, ErrBadAnswer
			}

			seen[m.ID] = true
			all = append(all, m)
		}

		if page.NextToken == nil || *page.NextToken == "" {
			return all, nil
		}

		if *page.NextToken == next {
			return nil, ErrBadAnswer
		}

		next = *page.NextToken
	}

	return nil, fmt.Errorf("awsmicrovm: the MicroVMs of %s version %s run past %d pages", image, version, maxPages)
}

// Terminate asks Lambda to end one MicroVM. Its answer says the request was taken,
// never that the MicroVM is gone: only Get's TERMINATED is.
func (c *Client) Terminate(ctx context.Context, id string) error {
	if !ValidID(id) {
		return ErrBadID
	}

	return c.call(ctx, http.MethodDelete, "/microvms/"+url.PathEscape(id), nil, nil, nil)
}

// AuthToken mints a token for one port of one MicroVM's endpoint, valid for ttl, which
// is whole minutes. It never asks for a range or for every port: a token for one port
// is refused on another (measured 2026-12-08).
func (c *Client) AuthToken(ctx context.Context, id string, port int, ttl time.Duration) (Token, error) {
	if !ValidID(id) {
		return Token{}, ErrBadID
	}

	if port < 1 || port > 65535 {
		return Token{}, errors.New("awsmicrovm: a token is for one port from 1 to 65535")
	}

	if ttl < time.Minute || ttl%time.Minute != 0 || ttl.Minutes() > math.MaxInt32 {
		return Token{}, errors.New("awsmicrovm: a token's lifetime is whole minutes, at least one")
	}

	body := map[string]any{
		"expirationInMinutes": int64(ttl / time.Minute),
		"allowedPorts":        []map[string]any{{"port": port}},
	}

	var out struct {
		AuthToken map[string]string `json:"authToken"`
	}

	if err := c.call(ctx, http.MethodPost, "/microvms/"+url.PathEscape(id)+"/auth-token", nil, body, &out); err != nil {
		return Token{}, err
	}

	// THE HEADER'S KEY IS THE ONE MEASURED (2026-12-05); whether Lambda answers others
	// beside it was not read, so they are left unsent.
	v := out.AuthToken[tokenHeader]
	if v == "" || len(v) > 8192 || strings.ContainsFunc(v, func(r rune) bool {
		return r <= ' ' || r >= 0x7f
	}) {
		return Token{}, ErrBadAnswer
	}

	return Token{v: &v}, nil
}
