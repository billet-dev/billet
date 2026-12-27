// Package awslogs makes, reads and deletes one kind of CloudWatch log group: a Lambda MicroVM
// image's, which its build writes (#2459). It writes no event. It is a leaf: billet's JSON client,
// its credential chain, and config for the region's DNS suffix.
package awslogs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsjson"
	"github.com/billet-dev/billet/internal/config"
)

// ActionTag is asked beside CreateIAMActions by a group made with a tag. Whoever is granted it
// must be held to groups already carrying that tag: held to the tag it asks for alone, it retags
// any group as its own and may then delete it (measured 2026-12-24).
const ActionTag = "logs:TagResource"

// CreateIAMActions, GroupIAMActions and WriterIAMActions are what making a group, keeping, reading
// and deleting one, and writing to one ask.
func CreateIAMActions() []string { return []string{"logs:CreateLogGroup"} }

// GroupIAMActions is what a group made is then asked.
func GroupIAMActions() []string {
	return []string{"logs:PutRetentionPolicy", "logs:DescribeLogStreams", "logs:GetLogEvents", "logs:DeleteLogGroup"}
}

// WriterIAMActions is what an image's build role writes its log with, to a group made for it.
func WriterIAMActions() []string { return []string{"logs:CreateLogStream", "logs:PutLogEvents"} }

const (
	service      = "logs"
	targetPrefix = "Logs_20140328."
	groupPrefix  = "/aws/lambda-microvms/"
)

// GroupOf is the log group Lambda writes image's build to, unless its create names another.
func GroupOf(image string) string { return groupPrefix + image }

var (
	// ErrBadAnswer is a 200 whose body is not what CloudWatch Logs answers.
	ErrBadAnswer = errors.New("the answer is not what CloudWatch Logs answers")
	// ErrNotFound is a group CloudWatch Logs says is not there.
	ErrNotFound = errors.New("CloudWatch Logs has no such log group")
	// ErrRefused is a call the credential may not make. Under a grant held to a group's tag, a group
	// not there answers it too, having no tag (measured 2026-12-24), so it never says one is.
	ErrRefused = errors.New("CloudWatch Logs refused the call, for want of a permission or of the group")
)

// Client reads and keeps the groups of one region.
//
//nolint:recvcheck // The redaction methods take a value receiver for the reason awsjson.Client's do; every other method needs the pointer.
type Client struct {
	api      *awsjson.Client
	endpoint string
}

// New builds a client for region.
func New(region string, creds awscreds.Source) *Client {
	api := awsjson.New("awslogs", region, creds)
	api.HTTPClient().CheckRedirect = func(*http.Request, []*http.Request) error { return awsjson.ErrRedirected }

	return &Client{api: api, endpoint: "https://logs." + region + "." + config.AWSDNSSuffix(region) + "/"}
}

// REDACTED, BECAUSE IT HOLDS A CREDENTIAL SOURCE IN AN UNEXPORTED FIELD, on a value receiver:
// see awsssm.Client's.
func (c Client) String() string { return "awslogs.Client{endpoint=" + c.endpoint + "}" }

// GoString covers %#v.
func (c Client) GoString() string { return c.String() }

// Format catches every verb, so no fallback prints the struct.
func (c Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

// MarshalJSON keeps a client out of anything that serializes it structurally.
func (c Client) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

// LogValue is what slog consults.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Create makes image's group with tags, whose events expire days after they are written. One
// already there is taken as it is, its expiry set.
func (c *Client) Create(ctx context.Context, image string, tags map[string]string, days int) error {
	group := GroupOf(image)

	err := c.call(ctx, "CreateLogGroup", map[string]any{"logGroupName": group, "tags": tags}, nil, awsjson.Retryable)
	if err != nil && !errors.Is(err, errExists) {
		return fmt.Errorf("awslogs: make %s: %w", group, err)
	}

	in := map[string]any{"logGroupName": group, "retentionInDays": days}
	if err := c.call(ctx, "PutRetentionPolicy", in, nil, awsjson.Retryable); err != nil {
		return fmt.Errorf("awslogs: have %s expire: %w", group, err)
	}

	return nil
}

// Delete deletes image's group and what it holds; one not there is deleted.
func (c *Client) Delete(ctx context.Context, image string) error {
	group := GroupOf(image)

	err := c.call(ctx, "DeleteLogGroup", map[string]any{"logGroupName": group}, nil, awsjson.Retryable)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("awslogs: delete %s: %w", group, err)
	}

	return nil
}

const (
	// maxStreams bounds the streams a tail reads, the newest: a build and its validation wrote
	// three (measured 2026-12-24).
	maxStreams = 8
	// maxEvents bounds what a tail reads of each, its last.
	maxEvents = 100
	// maxPages bounds the empty pages it follows back in one.
	maxPages = 5
)

type stream struct {
	Name    string `json:"logStreamName"`
	Created int64  `json:"creationTime"`
}

type event struct {
	Timestamp int64  `json:"timestamp"`
	Message   string `json:"message"`
}

// Tail is the last limit bytes of what image's group holds, its streams' events in the order
// they were written, a line each: whatever the build wrote, control characters and all, which
// decides nothing. Empty is a group holding nothing.
func (c *Client) Tail(ctx context.Context, image string, limit int) ([]byte, error) {
	group := GroupOf(image)

	var streams struct {
		LogStreams *[]stream `json:"logStreams"`
		Next       string    `json:"nextToken"`
	}

	if err := c.call(ctx, "DescribeLogStreams", map[string]any{"logGroupName": group}, &streams,
		awsjson.Retryable); err != nil {
		return nil, fmt.Errorf("awslogs: list the streams of %s: %w", group, err)
	}

	// AN ANSWER NAMING NO LIST, an empty body or a null among them, is no empty group.
	if streams.LogStreams == nil {
		return nil, fmt.Errorf("awslogs: list the streams of %s: %w", group, ErrBadAnswer)
	}

	// MORE THAN A PAGE OF STREAMS, whose newest may be on another, is no build's log billet knows.
	if streams.Next != "" {
		return nil, fmt.Errorf("awslogs: %s holds more streams than one build makes", group)
	}

	// THE NEWEST BY WHEN THEY WERE MADE, never by their last event, which AWS says may be an hour late.
	named := *streams.LogStreams
	slices.SortStableFunc(named, func(a, b stream) int { return cmp.Compare(b.Created, a.Created) })

	var events []event

	for _, s := range named[:min(len(named), maxStreams)] {
		last, err := c.lastEvents(ctx, group, s.Name)
		if err != nil {
			return nil, fmt.Errorf("awslogs: read %s: %w", group, err)
		}

		events = append(events, last...)
	}

	slices.SortStableFunc(events, func(a, b event) int { return cmp.Compare(a.Timestamp, b.Timestamp) })

	var b bytes.Buffer
	for _, e := range events {
		b.WriteString(e.Message)

		if e.Message == "" || e.Message[len(e.Message)-1] != '\n' {
			b.WriteByte('\n')
		}
	}

	return b.Bytes()[max(0, b.Len()-limit):], nil
}

// lastEvents is the last events of one stream. AN EMPTY PAGE IS NOT AN EMPTY STREAM: AWS documents
// that one may come before events, and that the end answers the token it was asked with, so an empty
// page is followed back until that, or is could-not-tell after maxPages.
func (c *Client) lastEvents(ctx context.Context, group, stream string) ([]event, error) {
	token := ""

	for range maxPages {
		in := map[string]any{"logGroupName": group, "logStreamName": stream, "startFromHead": false, "limit": maxEvents}
		if token != "" {
			in["nextToken"] = token
		}

		var out struct {
			Events *[]event `json:"events"`
			Back   string   `json:"nextBackwardToken"`
		}

		if err := c.call(ctx, "GetLogEvents", in, &out, awsjson.Retryable); err != nil {
			return nil, err
		}

		if out.Events == nil {
			return nil, ErrBadAnswer
		}

		if len(*out.Events) > 0 || out.Back == "" || out.Back == token {
			return *out.Events, nil
		}

		token = out.Back
	}

	return nil, errors.New("CloudWatch Logs answered only empty pages, and not that they were the last")
}

// errExists is a group already there, which Create takes.
var errExists = errors.New("CloudWatch Logs has the log group already")

// codeRe is an error code of CloudWatch Logs's; anything else is not repeated.
var codeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]{0,127}$`)

// call asks CloudWatch Logs for action. What went wrong is said in billet's words, with a refusal's status and
// code: anything else of an answer is free text that may quote what was sent.
func (c *Client) call(ctx context.Context, action string, in, out any, again func(error) bool) error {
	err := c.api.Invoke(ctx, c.endpoint, service, targetPrefix+action, action, in, out, again)

	status, refused := awsjson.StatusOf(err)
	if !refused {
		return withoutAnswer(err)
	}

	code, _ := awsjson.CodeOf(err)
	if !codeRe.MatchString(code) {
		code = "with no code billet repeats"
	}

	switch code {
	case "ResourceNotFoundException":
		return ErrNotFound
	case "ResourceAlreadyExistsException":
		return errExists
	case "AccessDeniedException":
		return ErrRefused
	}

	return fmt.Errorf("CloudWatch Logs answered %d %s", status, code)
}

// withoutAnswer is err with nothing an answer or a header could have written; an error billet
// composed itself (no credential source) is kept whole.
func withoutAnswer(err error) error {
	for _, is := range []error{context.Canceled, context.DeadlineExceeded, awsjson.ErrRedirected,
		awsjson.ErrUndecodable, awsjson.ErrUnreadAnswer} {
		if errors.Is(err, is) {
			return is
		}
	}

	if u, ok := errors.AsType[*url.Error](err); ok && u != nil {
		return errors.New("the request failed before CloudWatch Logs answered")
	}

	return err
}
