// Package awsinstance stops the EC2 instance a control plane runs on, for its idle stop
// (#2256). It calls StopInstances on one instance id and nothing else: it starts, terminates
// and describes nothing, so a grant built from IAMActions, scoped to the host's own
// instance's ARN, can stop that host and no other machine.
//
// A STOP ASKED IS NOT A STOP. StopInstances answers the state the instance moved to (stopping,
// or stopped for one already so); the host's own process ends with its kernel, and whether
// it stopped is EC2's to say afterwards, never this call's.
//
// A LEAF BESIDE internal/awssts, whose query protocol it speaks: the provider's EC2 client is
// a compute backend's and takes a job's launch; this is the plane's own host, a different
// grant and a different caller.
package awsinstance

import (
	"bytes"
	"context"
	"encoding/xml"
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
	service = "ec2"
	// version is the EC2 API version billet's other EC2 calls are under.
	version = "2016-11-15"
	// dialTimeout bounds one connection's dial and its TLS handshake.
	dialTimeout = 10 * time.Second
	// timeout bounds one call.
	timeout = 30 * time.Second
	// maxBody bounds what is read back: one instance's state change.
	maxBody = 64 << 10
	// maxAttempts bounds how many times a stop is issued on a throttle or a 5xx. A stop of an
	// instance already stopping or stopped answers its state, so asking again does nothing
	// a first stop did not.
	maxAttempts = 3

	// ActionStop is the one action this client calls.
	ActionStop = "ec2:StopInstances"
)

// IAMActions is every action this client calls.
func IAMActions() []string { return []string{ActionStop} }

// Endpoint is EC2's regional endpoint.
func Endpoint(region string) string {
	return "https://ec2." + region + "." + config.AWSDNSSuffix(region) + "/"
}

// ErrRedirected is an answer that was a redirect, which is never followed.
var ErrRedirected = errors.New("awsinstance: the endpoint answered with a redirect, which is refused")

// ErrBadAnswer is a 2xx whose body is not StopInstances' answer for the instance asked.
var ErrBadAnswer = errors.New("awsinstance: the answer is not EC2's StopInstances answer for this instance")

// ErrBadID is an instance id refused before it is sent.
var ErrBadID = errors.New("awsinstance: not an instance id")

// APIError is a refusal EC2 answered: its status and its code, the latter only when it is
// one billet knows EC2 to send. Its message is never kept.
type APIError struct {
	Status int
	Code   string
}

func (e *APIError) Error() string {
	code := e.Code
	if code == "" {
		code = "an error code EC2 is not known to send"
	}

	return "awsinstance: " + strconv.Itoa(e.Status) + " " + code
}

// Is lets errors.Is match an APIError by its code alone: a sentinel with only a Code.
func (e *APIError) Is(target error) bool {
	t, ok := target.(*APIError)

	return ok && t != nil && t.Status == 0 && t.Code != "" && t.Code == e.Code
}

// The refusals a caller decides from. ErrIncorrectState is a stop EC2 will not take in the
// instance's present state.
var (
	ErrNotFound       = &APIError{Code: "InvalidInstanceID.NotFound"}
	ErrIncorrectState = &APIError{Code: "IncorrectInstanceState"}
	ErrUnauthorized   = &APIError{Code: "UnauthorizedOperation"}
	ErrThrottled      = &APIError{Code: "RequestLimitExceeded"}
)

// knownCodes are the codes EC2 is known to answer a StopInstances with (its error code
// reference, read 2026-12-19), and those every query API answers before its handler.
var knownCodes = map[string]bool{
	"InvalidInstanceID.NotFound": true, "InvalidInstanceID.Malformed": true, "IncorrectInstanceState": true,
	"UnauthorizedOperation": true, "RequestLimitExceeded": true, "InternalError": true, "Unavailable": true,
	"ServiceUnavailable": true, "AuthFailure": true, "OperationNotPermitted": true,
	"UnsupportedOperation": true, "InvalidParameterValue": true, "DryRunOperation": true,
}

// idRe is an EC2 instance id.
var idRe = regexp.MustCompile(`^i-[0-9a-f]{8}(?:[0-9a-f]{9})?$`)

// Client stops one region's instances.
//
//nolint:recvcheck // The redaction methods take a value receiver; Stop needs the pointer.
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
		// NO IDLE CONNECTION IS KEPT, as awsscheduler's: the transport logs, quoting them,
		// bytes an idle connection receives unasked, and a stop is asked once an idle stop.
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

	return &Client{http: &hc, endpoint: endpoint, region: region, credentials: creds.Credentials, clock: time.Now,
		sleep: func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}}
}

// String names the client by its endpoint.
func (c Client) String() string { return "awsinstance.Client{endpoint=" + c.endpoint + "}" }

// GoString covers %#v.
func (c Client) GoString() string { return c.String() }

// Format catches every verb.
func (c Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

// LogValue is the slog-safe rendering.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Stop asks EC2 to stop instance, answering the state EC2 says it moved to.
func (c *Client) Stop(ctx context.Context, instance string) (string, error) {
	if !idRe.MatchString(instance) {
		return "", ErrBadID
	}

	form := url.Values{"Action": {"StopInstances"}, "Version": {version}, "InstanceId.1": {instance}}
	body := []byte(form.Encode())

	var lastErr error

	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := c.sleep(ctx, time.Duration(attempt)*time.Second); err != nil {
				return "", err
			}
		}

		status, answer, apiErr, err := c.once(ctx, body)
		if err != nil {
			return "", err
		}

		if apiErr == nil {
			return stoppedState(answer, instance)
		}

		if status < 500 && status != http.StatusTooManyRequests && apiErr.Code != ErrThrottled.Code {
			return "", apiErr
		}

		lastErr = apiErr
	}

	return "", lastErr
}

// stoppedState reads the state answer gives instance, which must be the one instance asked.
func stoppedState(answer []byte, instance string) (string, error) {
	var doc struct {
		XMLName xml.Name
		Items   []struct {
			InstanceID string `xml:"instanceId"`
			Current    struct {
				Name string `xml:"name"`
			} `xml:"currentState"`
		} `xml:"instancesSet>item"`
	}

	if err := xml.Unmarshal(answer, &doc); err != nil || doc.XMLName.Local != "StopInstancesResponse" ||
		len(doc.Items) != 1 || doc.Items[0].InstanceID != instance {
		return "", ErrBadAnswer
	}

	switch state := doc.Items[0].Current.Name; state {
	case "stopping", "stopped":
		return state, nil
	default:
		return "", ErrBadAnswer
	}
}

// once is one signed request: its status, and its body or, for a refusal, its code.
func (c *Client) once(ctx context.Context, body []byte) (int, []byte, *APIError, error) {
	creds, err := c.credentials(ctx)
	if err != nil {
		return 0, nil, nil, credentialFailure(err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		// FIXED WORDS: the error quotes the URL, an endpoint a caller chose among it.
		return 0, nil, nil, errors.New("awsinstance: the request could not be built")
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.ContentLength = int64(len(body))

	if err := awssig.Sign(req, body, creds, c.region, service, c.clock()); err != nil {
		return 0, nil, nil, fmt.Errorf("awsinstance: sign: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, transportFailure(ctx, err)
	}

	defer func() { _ = resp.Body.Close() }()

	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		// A REFUSAL WHOSE BODY BROKE OFF IS STILL ITS STATUS, a 429 or a 5xx asked again.
		if resp.StatusCode >= 300 && ctx.Err() == nil {
			return resp.StatusCode, nil, &APIError{Status: resp.StatusCode}, nil
		}

		return 0, nil, nil, transportFailure(ctx, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if len(answer) > maxBody {
			answer = nil
		}

		return resp.StatusCode, nil, &APIError{Status: resp.StatusCode, Code: errorCode(answer)}, nil
	}

	if len(answer) > maxBody {
		return 0, nil, nil, ErrBadAnswer
	}

	return resp.StatusCode, answer, nil, nil
}

// errorCode is a refusal's code from EC2's error document, kept only when billet knows it.
func errorCode(body []byte) string {
	var doc struct {
		Errors []struct {
			Code string `xml:"Code"`
		} `xml:"Errors>Error"`
	}

	if xml.Unmarshal(body, &doc) != nil || len(doc.Errors) == 0 {
		return ""
	}

	code := strings.TrimSpace(doc.Errors[0].Code)
	if !knownCodes[code] {
		return ""
	}

	return code
}

// transportFailure is a request that failed before EC2 answered, in fixed words.
func transportFailure(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, ErrRedirected):
		return ErrRedirected
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		cause := ctx.Err()
		if cause == nil {
			cause = context.DeadlineExceeded
		}

		return fmt.Errorf("awsinstance: %w", cause)
	}

	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok && dnsErr != nil {
		return errors.New("awsinstance: the endpoint's name did not resolve")
	}

	return errors.New("awsinstance: the request failed before EC2 answered")
}

// ErrCredentials is a failure to resolve this host's AWS credentials.
var ErrCredentials = errors.New("awsinstance: this host's AWS credentials could not be had")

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
