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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awssig"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/httptransport"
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
	// maxPages bounds a listing at 200 pages, which hold 10,000 MicroVMs when every page
	// is full. A listing that runs past it is an error, never a short answer.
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
	// ActionSuspend and ActionResume are never asked: no principal of a deployment may hold
	// them on its MicroVMs (ADR-057, amended 2026-12-08), so a node's grant denies them.
	ActionSuspend = "lambda:SuspendMicrovm"
	ActionResume  = "lambda:ResumeMicrovm"
)

// IAMActions is every action this client calls. ActionPassConnector is granted apart,
// on the connectors a deployment names.
func IAMActions() []string {
	return []string{ActionRun, ActionGet, ActionList, ActionTerminate, ActionToken}
}

// VMIAMActions are the actions IAM authorizes on the image a MicroVM runs from, with that
// image's tags; ListIAMActions those it authorizes on no resource (AWS's Service
// Authorization Reference for Lambda, read 2026-12-12; not measured).
func VMIAMActions() []string { return []string{ActionRun, ActionGet, ActionTerminate, ActionToken} }

// ListIAMActions are the run actions IAM authorizes on no resource.
func ListIAMActions() []string { return []string{ActionList} }

// NeverIAMActions are the actions a deployment's grant denies on its MicroVMs.
func NeverIAMActions() []string { return []string{ActionSuspend, ActionResume} }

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

// ErrInvalidRun is a run refused before it was sent: it was never asked, so asking it
// again as it is would be refused again.
var ErrInvalidRun = errors.New("awsmicrovm: the run was not sent")

// ErrNotThisRun is a run's answer naming another image, version or maximum than the
// run asked: a token used twice, or a value Lambda wrote otherwise than it was sent
// (not measured either way). The MicroVM it names, whose id is kept beside it, is never
// adopted as this run, nor terminated on this alone.
var ErrNotThisRun = errors.New("awsmicrovm: the run's answer is another run's")

// ErrBadAnswer is a 2xx answer that is not what Lambda answers: not JSON, an id or a
// state missing or not in Lambda's shape, or a MicroVM not ending with any field out of
// its shape. It is could-not-tell, never a MicroVM's state.
var ErrBadAnswer = errors.New("awsmicrovm: the answer is not what Lambda answers")

// ErrListingTooLong is a listing that took more than maxPages pages. It is never a
// short answer. Why one would (a version with that many MicroVMs listed, TERMINATED
// ones among them, or pages Lambda answers short) was not measured.
var ErrListingTooLong = errors.New("awsmicrovm: the listing runs past its bound")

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

	return ok && t != nil && t.Status == 0 && t.Code != "" && t.Code == e.Code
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

// MicroVM is one MicroVM as Lambda answered it. Its id and its state are always there;
// every other field is what Lambda answered, in its shape, and is empty (or zero) where
// the answer left it out, wrote it null or empty, or, for a MicroVM ending or gone,
// wrote it out of shape: a listing never carries an endpoint or a maximum, and whether
// a MicroVM that never ran carries one was not measured.
type MicroVM struct {
	ID    string
	State State
	// Endpoint is the host its HTTPS endpoint is reached at, held to Lambda's shape and
	// the client's region. A caller dials only a non-empty one.
	Endpoint     string
	ImageARN     string
	ImageVersion string
	// MaximumDuration is what its run asked.
	MaximumDuration time.Duration
	StartedAt       time.Time
	// TerminatedAt is AWS's time, and decides nothing: only State TERMINATED proves the
	// MicroVM's compute gone.
	TerminatedAt time.Time
	// StateReason is AWS's text, bounded, with control characters replaced. It is not
	// known whether a hook's answer can reach it, so it is shown only as AWS's.
	StateReason string
}

// IdlePolicy is when Lambda may suspend an idle MicroVM. Every run names one whose idle
// bound is at least its maximum duration and which never resumes on its own, so Lambda
// never suspends a run for idling, nor resumes one, since a resumed MicroVM cannot prove
// a fork (ADR-057); Lambda accepts an idle bound longer than the run (measured
// 2026-12-08). What Lambda does with a run that names none was not measured.
type IdlePolicy struct {
	MaxIdle    time.Duration
	Suspended  time.Duration
	AutoResume bool
}

// RunInput is one run. ImageVersion, ClientToken and Idle are required by billet, never
// by the service: a session runs the version its golden recorded, a run is asked again
// with its token after a lost answer, and no run is left to Lambda's idle default.
// It renders only its image and version.
type RunInput struct {
	Image        string
	ImageVersion string
	// Ingress and Egress are the network connectors' ARNs.
	Ingress []string
	Egress  []string
	// Payload is the run hook's payload, which redacts itself wherever it is held.
	Payload         HookPayload
	MaximumDuration time.Duration
	// ClientToken names the run to Lambda; it is no secret, and is recorded before the
	// run is asked.
	ClientToken string
	Idle        *IdlePolicy
}

// HookPayload is a run hook's payload. It redacts itself on every rendering path, and
// its value is a pointer away, so a rendering that cannot call its methods (an
// unexported field of a caller's struct) shows an address.
type HookPayload struct{ v *string }

// NewHookPayload holds s as a run hook's payload.
func NewHookPayload(s string) HookPayload { return HookPayload{v: &s} }

// Reveal is the payload's value, for what must read what a run sends, as a fake Lambda does.
func (h HookPayload) Reveal() string { return h.reveal() }

func (h HookPayload) reveal() string {
	if h.v == nil {
		return ""
	}

	return *h.v
}

func (HookPayload) String() string                 { return "[redacted]" }
func (h HookPayload) GoString() string             { return h.String() }
func (h HookPayload) Format(f fmt.State, _ rune)   { fmt.Fprint(f, h.String()) }
func (h HookPayload) LogValue() slog.Value         { return slog.StringValue(h.String()) }
func (h HookPayload) MarshalJSON() ([]byte, error) { return json.Marshal(h.String()) }

// String names the run by its image and version alone.
func (in RunInput) String() string {
	return "awsmicrovm.RunInput{image=" + in.Image + " version=" + in.ImageVersion + "}"
}

// GoString covers %#v.
func (in RunInput) GoString() string { return in.String() }

// Format catches every verb.
func (in RunInput) Format(f fmt.State, _ rune) { fmt.Fprint(f, in.String()) }

// LogValue is the slog-safe rendering.
func (in RunInput) LogValue() slog.Value { return slog.StringValue(in.String()) }

// MarshalJSON is the same rendering, so a record that holds a run never writes its
// payload.
func (in RunInput) MarshalJSON() ([]byte, error) { return json.Marshal(in.String()) }

// ValidImage says whether image, an image's ARN, and version are what a run may name: what
// RunInput's check holds them to, so a caller can refuse a run before it records one.
func ValidImage(image, version string) bool {
	return validImageARN(image) && validImageVersion(version)
}

func validImageARN(image string) bool {
	return imageARNRe.MatchString(image) && len(image) <= 256 && printable(image)
}

// validImageVersion is a version a path can name: never one that is a dot segment.
func validImageVersion(version string) bool {
	return version != "" && version != "." && version != ".." && len(version) <= 2048 && printable(version)
}

func (in RunInput) check() error {
	switch {
	case !validImageARN(in.Image):
		return errors.New("awsmicrovm: a run names its image by its ARN, of at most 256 bytes")
	case !validImageVersion(in.ImageVersion):
		return errors.New("awsmicrovm: a run names its image version")
	case in.ClientToken == "" || len(in.ClientToken) > MaxClientToken || !utf8.ValidString(in.ClientToken):
		return fmt.Errorf("awsmicrovm: a run carries a client token of 1 to %d bytes", MaxClientToken)
	case len(in.Payload.reveal()) > MaxPayload || !utf8.ValidString(in.Payload.reveal()):
		// JSON would carry an invalid byte as U+FFFD, a payload other than the one asked.
		return fmt.Errorf("awsmicrovm: a run hook's payload is at most %d bytes of UTF-8", MaxPayload)
	case in.MaximumDuration < time.Second || in.MaximumDuration > MaxDuration ||
		in.MaximumDuration%time.Second != 0:
		return fmt.Errorf("awsmicrovm: a run's maximum duration is whole seconds from 1 s to %s", MaxDuration)
	case len(in.Ingress) > 10 || len(in.Egress) > 10:
		return errors.New("awsmicrovm: a run names at most ten connectors each way")
	case slices.ContainsFunc(in.Ingress, notConnector) || slices.ContainsFunc(in.Egress, notConnector):
		return errors.New("awsmicrovm: a run names each connector by a printable ARN")
	}

	p := in.Idle

	switch {
	case p == nil:
		return errors.New("awsmicrovm: a run names its idle policy")
	case p.AutoResume:
		return errors.New("awsmicrovm: a run's idle policy never resumes it on its own")
	case p.MaxIdle < in.MaximumDuration:
		return errors.New("awsmicrovm: a run's idle bound is at least its maximum duration, so Lambda never suspends it")
	case p.MaxIdle < time.Minute || p.MaxIdle%time.Second != 0 || p.Suspended < 0 || p.Suspended%time.Second != 0 ||
		p.MaxIdle.Seconds() > math.MaxInt32 || p.Suspended.Seconds() > math.MaxInt32:
		return errors.New("awsmicrovm: an idle policy is whole seconds, idling at least a minute")
	}

	return nil
}

// notConnector says s is no connector's ARN as a run may name it: empty, or not
// printable.
func notConnector(s string) bool { return s == "" || !printable(s) }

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
		httpClient = &http.Client{Transport: httptransport.Shared(), Timeout: timeout}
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

// endpointRe is a MicroVM's endpoint host as Lambda answers it: one DNS label of Lambda's own,
// under lambda-microvm in a region, on.aws. The label's shape is Lambda's to choose (a UUID
// measured 2026-12-05, 28 lower-case letters and digits measured 2026-12-12), so it is held to a
// label alone; where a token is sent is held by what follows it.
var endpointRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.lambda-microvm\.([a-z0-9-]+)\.on\.aws$`)

// imageARNRe is an image's ARN as the service's model writes it, with a partition, a
// region and a 12-digit account.
var imageARNRe = regexp.MustCompile(`^arn:aws[a-z-]*:lambda:[a-z0-9-]+:[0-9]{12}:microvm-image:[^\s]+$`)

// Source is the credential the client signs with, which an assembly's test holds to the principal
// the client is to act as.
func (c *Client) Source() awscreds.Source { return c.creds }

// call sends one request of the MicroVM API and decodes a 2xx answer into out (nil for none).
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	return c.callAt(ctx, apiVersion, method, path, query, body, out)
}

// callAt is call for the API whose version path is version.
func (c *Client) callAt(ctx context.Context, version, method, path string, query url.Values, body, out any) error {
	var payload []byte

	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("awsmicrovm: encode the request: %w", err)
		}

		payload = b
	}

	target := c.endpoint + version + path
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

	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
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

	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, ErrRedirected) {
			return 0, nil, nil, ErrRedirected
		}

		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// The client's own timeout can fire before this context's, which then says
			// nothing.
			cause := ctx.Err()
			if cause == nil {
				cause = context.DeadlineExceeded
			}

			return 0, nil, nil, fmt.Errorf("awsmicrovm: %w", cause)
		}

		return 0, nil, nil, errors.New("awsmicrovm: the request failed before Lambda answered: " + transportClass(err))
	}

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			cause := ctx.Err()
			if cause == nil {
				cause = context.DeadlineExceeded
			}

			return 0, nil, nil, fmt.Errorf("awsmicrovm: reading the answer: %w", cause)
		}

		return 0, nil, nil, errors.New("awsmicrovm: the answer could not be read: " + transportClass(err))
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

// transportClass says which kind of failure err is, from a closed set, quoting nothing of
// it: its text carries the request's URL, whose query a page token wrote.
func transportClass(err error) string {
	switch {
	case isA[*net.DNSError](err):
		return "the endpoint's name did not resolve"
	case isA[*tls.CertificateVerificationError](err) || isA[x509.UnknownAuthorityError](err) ||
		isA[x509.HostnameError](err):
		return "the endpoint's certificate was not verified"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the connection was refused"
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		return "the connection was reset"
	default:
		return "a transport error"
	}
}

// isA says whether err's chain holds a T, calling nothing of it.
func isA[T error](err error) bool {
	found, ok := errors.AsType[T](err)
	_ = found // only whether it was found is read

	return ok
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

			code, _, _ = strings.Cut(code, ":")
		}
	}

	code = strings.TrimSpace(code)
	if !knownCodes[code] {
		return ""
	}

	return code
}

// maxEpoch bounds a timestamp at the year 5138: past it, the seconds' conversion to an
// integer is not one Go defines.
const maxEpoch = 1e11

// wireVM is a MicroVM as a run, a read and a listing answer it, field by field, so a
// field of a type the model does not give it is that field's fault alone, never a
// refusal of the MicroVM's id and state; fields the model adds later are ignored.
type wireVM map[string]json.RawMessage

// field is one field of w: whether it is there (and not null), then whether it decoded
// into v.
func (w wireVM) field(key string, v any) (bool, bool) {
	raw, there := w[key]
	if !there || string(raw) == "null" {
		return false, false
	}

	return true, json.Unmarshal(raw, v) == nil
}

// text is a string field, "" when it is absent, null or empty; ok is false only for one
// that is there and not a string.
func (w wireVM) text(key string) (string, bool) {
	var s string

	present, ok := w.field(key, &s)

	return s, !present || ok
}

// timeAt is a timestamp field as Lambda writes one, seconds since the epoch with a
// fraction (measured 2026-12-08: 1.796718627299E9), or zero for none, for a value of
// another type or out of range: no decision rests on one.
func (w wireVM) timeAt(key string) time.Time {
	var e float64
	if _, ok := w.field(key, &e); !ok || e <= 0 || e >= maxEpoch {
		return time.Time{}
	}

	sec, frac := math.Modf(e)

	return time.Unix(int64(sec), int64(math.Round(frac*1e3))*int64(time.Millisecond)).UTC()
}

// terminal says whether a state is one whose compute is ending or gone.
func (s State) terminal() bool { return s == StateTerminating || s == StateTerminated }

// vm is w held to what Lambda answers. Its id and its state must be there and in shape,
// or nothing is read. A MicroVM ending or gone (TERMINATING, TERMINATED) is then always
// read, which is the one proof its compute is gone: a field out of its shape, of another
// type, or in another region is left empty. A MicroVM that is not is read only whole:
// a field out of its shape is could-not-tell, refused as ErrBadAnswer beside its id,
// since its endpoint is where a token is sent and its version and maximum say which run
// it is. A field absent, null or empty is empty either way.
func (c *Client) vm(w wireVM) (MicroVM, error) {
	id, ok := w.text("microvmId")
	if !ok || !ValidID(id) {
		return MicroVM{}, ErrBadAnswer
	}

	state, ok := w.text("state")
	if !ok || !State(state).known() {
		return MicroVM{ID: id}, ErrBadAnswer
	}

	m := MicroVM{ID: id, State: State(state), StartedAt: w.timeAt("startedAt"), TerminatedAt: w.timeAt("terminatedAt")}
	whole := true

	if s, ok := w.text("imageArn"); !ok || (s != "" && (!imageARNRe.MatchString(s) || len(s) > 2048 || !printable(s))) {
		whole = false
	} else {
		m.ImageARN = s
	}

	if s, ok := w.text("imageVersion"); !ok || len(s) > 2048 || !printable(s) {
		whole = false
	} else {
		m.ImageVersion = s
	}

	var d float64
	if present, ok := w.field("maximumDurationInSeconds", &d); present {
		if !ok || d < 1 || d > MaxDuration.Seconds() || d != math.Trunc(d) {
			whole = false
		} else {
			m.MaximumDuration = time.Duration(d) * time.Second
		}
	}

	if s, ok := w.text("endpoint"); !ok {
		whole = false
	} else if s != "" {
		if sub := endpointRe.FindStringSubmatch(s); len(sub) == 2 && sub[1] == c.region {
			m.Endpoint = s
		} else {
			whole = false
		}
	}

	if s, ok := w.text("stateReason"); ok {
		m.StateReason = bounded(s, 256)
	}

	if !whole && !m.State.terminal() {
		return MicroVM{ID: id}, ErrBadAnswer
	}

	return m, nil
}

// printable says s is valid UTF-8 of printable runes and no space: an image's ARN or a
// version as a caller may print it.
func printable(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return !unicode.IsPrint(r) || unicode.IsSpace(r)
	})
}

// bounded is s with every rune that is not printable (controls, C1's among them, bidi
// overrides, line separators) replaced by a space, and cut on a rune's boundary.
func bounded(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}

		return r
	}, s)

	if len(s) <= most {
		return s
	}

	cut := most
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut] + "..."
}

// Run asks for one MicroVM. Its client token makes asking again after a lost answer
// the same run (AWS's documentation; not measured): a caller records the token before
// it asks. ANY ERROR ONCE IT WAS SENT IS COULD-NOT-TELL, never "not run" (ErrConflict
// among them, which could be the same token's run still in flight): the caller asks
// again with the same token, bounding how often it does so on ErrValidation,
// ErrBadAnswer and ErrNotThisRun, which the same token answers again. ErrInvalidRun is
// the one error that says it was never sent. Every error with an answer keeps the id it
// named, when it named one: the MicroVM may be running, and what is done with it is the
// caller's rule. ErrNotThisRun (an answer naming another image, version or maximum than
// was asked, in whatever shape) is said before the answer's shape is judged, and is
// never adopted as this run, nor terminated on that alone.
func (c *Client) Run(ctx context.Context, in RunInput) (MicroVM, error) {
	if err := in.check(); err != nil {
		return MicroVM{}, fmt.Errorf("%w: %w", ErrInvalidRun, err)
	}

	body := map[string]any{
		"imageIdentifier":          in.Image,
		"imageVersion":             in.ImageVersion,
		"maximumDurationInSeconds": int64(in.MaximumDuration / time.Second),
		"clientToken":              in.ClientToken,
		"ingressNetworkConnectors": nonNil(in.Ingress),
		"egressNetworkConnectors":  nonNil(in.Egress),
	}

	if p := in.Payload.reveal(); p != "" {
		body["runHookPayload"] = p
	}

	body["idlePolicy"] = map[string]any{
		"maxIdleDurationSeconds":   int64(in.Idle.MaxIdle / time.Second),
		"suspendedDurationSeconds": int64(in.Idle.Suspended / time.Second),
		"autoResumeEnabled":        in.Idle.AutoResume,
	}

	var w wireVM
	if err := c.call(ctx, http.MethodPost, "/microvms", nil, body, &w); err != nil {
		return MicroVM{}, err
	}

	// THE ANSWER IS HELD TO THE RUN ASKED before its shape is judged: an image, a version
	// or a maximum it names that is not the run's, in whatever shape or type, is another
	// run's.
	if id, ok := w.text("microvmId"); ok && ValidID(id) {
		names := func(key, want string) bool {
			var v string

			present, ok := w.field(key, &v)

			return present && (!ok || (v != "" && v != want))
		}

		var d float64

		present, ok := w.field("maximumDurationInSeconds", &d)

		if names("imageArn", in.Image) || names("imageVersion", in.ImageVersion) ||
			(present && (!ok || d != in.MaximumDuration.Seconds())) {
			return MicroVM{ID: id}, ErrNotThisRun
		}
	}

	return c.vm(w)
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

	m, err := c.vm(w)
	if m.ID != id {
		return MicroVM{}, ErrBadAnswer
	}

	return m, err
}

// List is every MicroVM of one image version, named by the image's ARN, that Lambda
// lists, TERMINATED ones among them, or an error: an item of another image or version,
// a page past its size, an id twice on one page, a page token again, or a page that
// carries a token and lists nothing new. Whether a listing taken while MicroVMs start
// and end can skip one or repeat one across pages (how Lambda's page token is kept) was
// not measured: one repeated on a later page is kept once, as first listed, and a caller
// never takes a MicroVM's absence from a listing as its end.
func (c *Client) List(ctx context.Context, image, version string) ([]MicroVM, error) {
	if !imageARNRe.MatchString(image) || len(image) > 256 || !printable(image) || version == "" ||
		len(version) > 2048 || !printable(version) {
		return nil, errors.New("awsmicrovm: a listing names an image by its ARN and its version")
	}

	var all []MicroVM

	seen := map[string]bool{}
	tokens := map[string]bool{}
	next := ""

	for range maxPages {
		q := url.Values{"imageIdentifier": {image}, "imageVersion": {version},
			"maxResults": {strconv.Itoa(pageSize)}}
		if next != "" {
			q.Set("nextToken", next)
		}

		// THE PAGE IS READ BY ITS EXACT KEYS, as each MicroVM is: a decoder that matched
		// keys by case would let a "NextToken":null end the listing short.
		var raw wireVM
		if err := c.call(ctx, http.MethodGet, "/microvms", q, nil, &raw); err != nil {
			return nil, err
		}

		var items []wireVM
		if present, ok := raw.field("items", &items); !present || !ok || len(items) > pageSize {
			return nil, ErrBadAnswer
		}

		token, ok := raw.text("nextToken")
		if !ok {
			return nil, ErrBadAnswer
		}

		onPage := map[string]bool{}
		added := 0

		for _, w := range items {
			m, err := c.vm(w)
			if err != nil {
				return nil, err
			}

			if onPage[m.ID] || m.ImageARN != image || m.ImageVersion != version {
				return nil, ErrBadAnswer
			}

			onPage[m.ID] = true

			if !seen[m.ID] {
				seen[m.ID] = true
				all = append(all, m)
				added++
			}
		}

		if token == "" {
			return all, nil
		}

		// A PAGER THAT DOES NOT ADVANCE: a page of only what was listed already, with more
		// to come, is no listing a churn makes.
		if tokens[token] || (len(items) > 0 && added == 0) {
			return nil, ErrBadAnswer
		}

		tokens[token] = true
		next = token
	}

	return nil, fmt.Errorf("%w: %s version %s lists past %d pages", ErrListingTooLong, image, version, maxPages)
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
// is whole minutes and at most a MicroVM's whole life. It never asks for a range or for
// every port: a token for one port is refused on another (measured 2026-12-08).
func (c *Client) AuthToken(ctx context.Context, id string, port int, ttl time.Duration) (Token, error) {
	if !ValidID(id) {
		return Token{}, ErrBadID
	}

	if port < 1 || port > 65535 {
		return Token{}, errors.New("awsmicrovm: a token is for one port from 1 to 65535")
	}

	if ttl < time.Minute || ttl%time.Minute != 0 || ttl > MaxDuration {
		return Token{}, fmt.Errorf("awsmicrovm: a token's lifetime is whole minutes from one to %s", MaxDuration)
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
