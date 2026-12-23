package awssqs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awsjson"
	"github.com/billet-dev/billet/internal/awssig"
)

const (
	theQueue  = "arn:aws:sqs:us-west-2:123456789012:dev-wake-dlq"
	theSecret = "wJalrXUtnFEMI-SECRET-DO-NOT-LEAK"
)

type storedCreds struct{ secret string }

func (c storedCreds) Credentials(context.Context) (awssig.Credentials, error) {
	return awssig.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: c.secret}, nil
}

// asked is one request the fake queue took.
type asked struct {
	target, contentType string
	body                map[string]any
}

// newFake is a client of a queue that answers reply with status, and what it was asked.
func newFake(t *testing.T, status int, reply string) (*Client, *[]asked) {
	t.Helper()

	var got []asked

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := asked{target: r.Header.Get("X-Amz-Target"), contentType: r.Header.Get("Content-Type")}
		if err := json.NewDecoder(r.Body).Decode(&a.body); err != nil {
			t.Errorf("the request is not JSON: %v", err)
		}

		got = append(got, a)

		if status == http.StatusFound {
			w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
		}

		w.WriteHeader(status)

		if _, err := io.WriteString(w, reply); err != nil {
			t.Errorf("write the reply: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := New(theQueue, storedCreds{secret: theSecret})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if c.endpoint != "https://sqs.us-west-2.amazonaws.com/" {
		t.Errorf("the queue is read at %q, not its region's endpoint", c.endpoint)
	}

	c.endpoint = srv.URL + "/"

	return c, &got
}

// A RECEIVE ASKS THE ARN'S QUEUE FOR ITS MESSAGES WITH EVERY ATTRIBUTE, in SQS's own protocol,
// and answers each by its receipt and what its attributes say.
func TestAReceiveAnswersTheMessagesAttributes(t *testing.T) {
	c, got := newFake(t, http.StatusOK, `{"Messages":[{"MessageId":"m-1","ReceiptHandle":"r-1","Body":"{}",`+
		`"MessageAttributes":{"ERROR_CODE":{"DataType":"String","StringValue":"AccessDenied"}}}]}`)

	messages, err := c.Receive(t.Context(), 10*time.Second, 2*time.Minute)
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}

	if len(messages) != 1 || messages[0].Receipt != "r-1" || messages[0].Attributes["ERROR_CODE"] != "AccessDenied" {
		t.Errorf("received %+v", messages)
	}

	if len(*got) != 1 {
		t.Fatalf("the queue was asked %d times, not once", len(*got))
	}

	ask := (*got)[0]
	if ask.target != "AmazonSQS.ReceiveMessage" || ask.contentType != "application/x-amz-json-1.0" {
		t.Errorf("asked %q in %q", ask.target, ask.contentType)
	}

	want := `map[MaxNumberOfMessages:10 MessageAttributeNames:[All] QueueUrl:https://sqs.us-west-2.amazonaws.com/` +
		`123456789012/dev-wake-dlq VisibilityTimeout:120 WaitTimeSeconds:10]`
	if s := fmt.Sprint(ask.body); s != want {
		t.Errorf("asked %s\nwant  %s", s, want)
	}
}

// A DELETE NAMES THE RECEIPT, and one with none is refused before anything is sent.
func TestADeleteNamesItsReceipt(t *testing.T) {
	c, got := newFake(t, http.StatusOK, ``)

	if err := c.Delete(t.Context(), ""); err == nil || len(*got) != 0 {
		t.Errorf("a delete of no receipt answered %v and asked %d times", err, len(*got))
	}

	if err := c.Delete(t.Context(), "r-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if len(*got) != 1 || (*got)[0].target != "AmazonSQS.DeleteMessage" || (*got)[0].body["ReceiptHandle"] != "r-1" {
		t.Errorf("asked %+v", *got)
	}

	c, _ = newFake(t, http.StatusForbidden, `{"__type":"AccessDeniedException","message":"r-SECRET"}`)
	if err := c.Delete(t.Context(), "r-1"); err == nil || !strings.HasSuffix(err.Error(), "SQS answered 403 AccessDeniedException") {
		t.Errorf("a delete refused answered %v", err)
	}
}

// ONE MESSAGE WITH NO RECEIPT HIDES NO OTHER, and a queue holding none answers none.
func TestAReceiveKeepsWhatItCanRead(t *testing.T) {
	c, _ := newFake(t, http.StatusOK, `{"Messages":[{"MessageId":"m-1"},{"ReceiptHandle":"r-2"}]}`)

	messages, err := c.Receive(t.Context(), 0, time.Minute)
	if err != nil || len(messages) != 2 || messages[0].Receipt != "" || messages[1].Receipt != "r-2" {
		t.Errorf("answered %+v, %v", messages, err)
	}

	c, _ = newFake(t, http.StatusOK, `{}`)

	if messages, err := c.Receive(t.Context(), 0, time.Minute); err != nil || len(messages) != 0 {
		t.Errorf("an empty queue answered %+v, %v", messages, err)
	}
}

// A REFUSAL IS AN ERROR, NEVER A QUEUE HOLDING NOTHING, and so is an answer that is not SQS's, one
// cut off, which is not asked again since it may have hidden what it received, and a redirect. None
// repeats SQS's free text.
func TestAQueueThatCannotBeReadIsNotEmpty(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		reply  string
		want   string
		is     error
	}{
		"refused": {status: http.StatusBadRequest, reply: `{"__type":"com.amazonaws.sqs#QueueDoesNotExist","message":"r-SECRET"}`,
			want: "SQS answered 400 QueueDoesNotExist"},
		"refused in words": {status: http.StatusBadRequest, reply: `{"__type":"r-SECRET <b>"}`,
			want: "SQS answered 400 with no code billet repeats"},
		"failed after it may have received": {status: http.StatusBadGateway, reply: `SECRET`, want: "SQS answered 502"},
		"nothing":                           {status: http.StatusOK, is: ErrBadAnswer},
		"null":                              {status: http.StatusOK, reply: `null`, is: ErrBadAnswer},
		"a list":                            {status: http.StatusOK, reply: `[]`, is: ErrBadAnswer},
		"other":                             {status: http.StatusOK, reply: `{"Messages":7}`, is: ErrBadAnswer},
		"cut off":                           {status: http.StatusOK, reply: `{"Messages":[`, is: awsjson.ErrUndecodable},
		"redirect":                          {status: http.StatusFound, is: awsjson.ErrRedirected},
	} {
		t.Run(name, func(t *testing.T) {
			c, got := newFake(t, tc.status, tc.reply)

			messages, err := c.Receive(t.Context(), 0, time.Minute)
			if err == nil || !strings.Contains(err.Error(), tc.want) || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Errorf("answered %v, %v", messages, err)
			}

			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Errorf("repeated what SQS wrote: %v", err)
			}

			if len(*got) != 1 {
				t.Errorf("asked %d times, not once", len(*got))
			}
		})
	}
}

// A REQUEST THAT NEVER REACHED SQS is said in billet's words alone.
func TestARequestThatFailedIsSaidInOurWords(t *testing.T) {
	c, _ := newFake(t, http.StatusOK, `{}`)
	c.endpoint = "http://127.0.0.1:1/SECRET"

	if _, err := c.Receive(t.Context(), 0, time.Minute); err == nil || strings.Contains(err.Error(), "SECRET") ||
		!strings.Contains(err.Error(), "before SQS answered") {
		t.Errorf("answered %v", err)
	}
}

// ONLY AN ARN NAMES A QUEUE, and its region's partition its host.
func TestAQueueIsNamedByItsARN(t *testing.T) {
	for _, arn := range []string{"", "dev-wake-dlq", "https://sqs.us-west-2.amazonaws.com/123456789012/q",
		"arn:aws:sns:us-west-2:123456789012:q", theQueue + "/x"} {
		if _, err := New(arn, storedCreds{}); !errors.Is(err, ErrInvalidQueue) {
			t.Errorf("%q answered %v", arn, err)
		}
	}

	c, err := New("arn:aws-cn:sqs:cn-north-1:123456789012:q", storedCreds{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if c.queueURL != "https://sqs.cn-north-1.amazonaws.com.cn/123456789012/q" {
		t.Errorf("a queue in China is at %s", c.queueURL)
	}
}

// NO RENDERING PRINTS THE CREDENTIAL its client holds.
func TestAClientPrintsNoCredential(t *testing.T) {
	c, err := New(theQueue, storedCreds{secret: theSecret})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	encoded, err := json.Marshal(*c)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	for _, s := range []string{fmt.Sprintf("%v %+v %#v %s %t", *c, *c, *c, *c, *c), fmt.Sprintf("%+v %#v", c, c),
		string(encoded), c.LogValue().String()} {
		if strings.Contains(s, theSecret) || !strings.Contains(s, "awssqs.Client{") {
			t.Errorf("rendered %s", s)
		}
	}
}
