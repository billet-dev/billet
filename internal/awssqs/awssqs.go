// Package awssqs reads one SQS queue: it receives its messages with their attributes and
// deletes one its caller is done with. It sends nothing. It is a leaf: billet's JSON client,
// its credential chain, and config for the region's DNS suffix.
package awssqs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsjson"
	"github.com/billet-dev/billet/internal/config"
)

// The IAM actions this client's calls need, on the one queue it reads.
const (
	ActionReceive = "sqs:ReceiveMessage"
	ActionDelete  = "sqs:DeleteMessage"
)

const (
	service      = "sqs"
	targetPrefix = "AmazonSQS."
	// contentType is SQS's own: its JSON protocol is AWS JSON 1.0, not awsjson's 1.1.
	contentType = "application/x-amz-json-1.0"
)

// MaxMessages is the most messages SQS answers one receive with.
const MaxMessages = 10

// ErrInvalidQueue is a queue named by anything but an SQS queue's ARN.
var ErrInvalidQueue = errors.New("awssqs: not an SQS queue's ARN")

// queueRe is an SQS queue's ARN: its region, its account and its name.
var queueRe = regexp.MustCompile(`^arn:aws[a-z-]*:sqs:([a-z0-9-]+):([0-9]{12}):([A-Za-z0-9_-]{1,80})$`)

// Client reads one queue.
//
//nolint:recvcheck // The redaction methods take a value receiver for the reason awsjson.Client's do; every other method needs the pointer.
type Client struct {
	api      *awsjson.Client
	endpoint string
	queueURL string
}

// New builds a client for the queue arn names, in the ARN's own region and account.
func New(arn string, creds awscreds.Source) (*Client, error) {
	m := queueRe.FindStringSubmatch(arn)
	if m == nil {
		return nil, ErrInvalidQueue
	}

	api := awsjson.New("awssqs", m[1], creds)
	api.SetContentType(contentType)
	api.HTTPClient().CheckRedirect = func(*http.Request, []*http.Request) error { return awsjson.ErrRedirected }

	host := "https://sqs." + m[1] + "." + config.AWSDNSSuffix(m[1])

	return &Client{api: api, endpoint: host + "/", queueURL: host + "/" + m[2] + "/" + m[3]}, nil
}

// REDACTED, BECAUSE IT HOLDS A CREDENTIAL SOURCE IN AN UNEXPORTED FIELD, on a value receiver:
// see awsssm.Client's.
func (c Client) String() string { return "awssqs.Client{endpoint=" + c.endpoint + "}" }

// GoString covers %#v.
func (c Client) GoString() string { return c.String() }

// Format catches every verb, so no fallback prints the struct.
func (c Client) Format(f fmt.State, _ rune) { fmt.Fprint(f, c.String()) }

// MarshalJSON keeps a client out of anything that serializes it structurally.
func (c Client) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

// LogValue is what slog consults.
func (c Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

// Message is one message received: what its attributes say, and the receipt that deletes it.
// Its body is not kept.
type Message struct {
	Receipt string
	// Attributes are its string attributes by name, as whoever sent it wrote them.
	Attributes map[string]string
}

// Receive answers up to MaxMessages messages, waiting at most wait for the first (SQS rounds
// down to whole seconds, at most 20) and hiding what it answers from every other receive for
// hide. None is an answer of a queue holding none now; one another receive hides is not said.
func (c *Client) Receive(ctx context.Context, wait, hide time.Duration) ([]Message, error) {
	in := map[string]any{
		"QueueUrl": c.queueURL, "MaxNumberOfMessages": MaxMessages, "MessageAttributeNames": []string{"All"},
		"WaitTimeSeconds": int(wait / time.Second), "VisibilityTimeout": int(hide / time.Second),
	}

	var out struct {
		Messages []struct {
			ReceiptHandle     string `json:"ReceiptHandle"`
			MessageAttributes map[string]struct {
				StringValue string `json:"StringValue"`
			} `json:"MessageAttributes"`
		} `json:"Messages"`
	}

	if err := c.call(ctx, "ReceiveMessage", in, &out); err != nil {
		return nil, fmt.Errorf("awssqs: receive messages: %w", err)
	}

	messages := make([]Message, 0, len(out.Messages))

	for _, m := range out.Messages {
		if m.ReceiptHandle == "" {
			return nil, errors.New("awssqs: a message was answered with no receipt")
		}

		attributes := make(map[string]string, len(m.MessageAttributes))
		for name, a := range m.MessageAttributes {
			attributes[name] = a.StringValue
		}

		messages = append(messages, Message{Receipt: m.ReceiptHandle, Attributes: attributes})
	}

	return messages, nil
}

// Delete deletes the message receipt was answered with.
func (c *Client) Delete(ctx context.Context, receipt string) error {
	if receipt == "" {
		return errors.New("awssqs: a message with no receipt cannot be deleted")
	}

	in := map[string]any{"QueueUrl": c.queueURL, "ReceiptHandle": receipt}
	if err := c.call(ctx, "DeleteMessage", in, nil); err != nil {
		return fmt.Errorf("awssqs: delete a message: %w", err)
	}

	return nil
}

func (c *Client) call(ctx context.Context, action string, in, out any) error {
	return c.api.Invoke(ctx, c.endpoint, service, targetPrefix+action, action, in, out, awsjson.Retryable)
}
