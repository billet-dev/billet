package awslogs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awsjson"
	"github.com/billet-dev/billet/internal/awssig"
)

const (
	theImage  = "billet-0123456789abcdef0123456789abcdef"
	theGroup  = "/aws/lambda-microvms/" + theImage
	theSecret = "wJalrXUtnFEMI-SECRET-DO-NOT-LEAK"
)

type storedCreds struct{ secret string }

func (c storedCreds) Credentials(context.Context) (awssig.Credentials, error) {
	return awssig.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: c.secret}, nil
}

// reply is one answer: a status and a body.
type reply struct {
	status int
	body   string
}

// newFake is a client of a service that answers each action (with its stream, where one is named) as
// replies says, 200 {} otherwise, and what it was asked.
func newFake(t *testing.T, replies map[string]reply) (*Client, *[]string) {
	t.Helper()

	var got []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("the request is not JSON: %v", err)
		}

		action, ok := strings.CutPrefix(r.Header.Get("X-Amz-Target"), "Logs_20140328.")
		if !ok {
			t.Errorf("asked %q", r.Header.Get("X-Amz-Target"))
		}

		got = append(got, fmt.Sprintf("%s %v", action, body))

		if s, ok := body["logStreamName"].(string); ok {
			action += " " + s
		}

		if s, ok := body["nextToken"].(string); ok {
			action += " " + s
		}

		a, ok := replies[action]
		if !ok {
			a = reply{http.StatusOK, "{}"}
		}

		if a.status == http.StatusFound {
			w.Header().Set("Location", "http://127.0.0.1:1/elsewhere")
		}

		w.WriteHeader(a.status)

		if _, err := io.WriteString(w, a.body); err != nil {
			t.Errorf("write the reply: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	c := New("us-west-2", storedCreds{secret: theSecret})
	if c.endpoint != "https://logs.us-west-2.amazonaws.com/" {
		t.Errorf("the groups are read at %q, not their region's endpoint", c.endpoint)
	}

	c.endpoint = srv.URL + "/"

	return c, &got
}

func refusal(code string) reply {
	return reply{http.StatusBadRequest, `{"__type":"` + code + `","message":"quoting ` + theSecret + `"}`}
}

// A GROUP IS MADE TAGGED AND HAS ITS EVENTS EXPIRE; one already there is taken, and has them too.
func TestAGroupIsMadeTaggedAndExpires(t *testing.T) {
	want := []string{"CreateLogGroup map[logGroupName:" + theGroup + " tags:map[owner:me]]",
		"PutRetentionPolicy map[logGroupName:" + theGroup + " retentionInDays:7]"}

	for name, replies := range map[string]map[string]reply{
		"made": nil, "there": {"CreateLogGroup": refusal("ResourceAlreadyExistsException")},
	} {
		c, got := newFake(t, replies)

		if err := c.Create(t.Context(), theImage, map[string]string{"owner": "me"}, 7); err != nil {
			t.Errorf("%s: Create: %v", name, err)
		}

		if !slices.Equal(*got, want) {
			t.Errorf("%s: asked %q\nwant %q", name, *got, want)
		}
	}

	c, got := newFake(t, map[string]reply{"CreateLogGroup": refusal("AccessDeniedException")})
	if err := c.Create(t.Context(), theImage, nil, 7); !errors.Is(err, ErrRefused) || len(*got) != 1 {
		t.Errorf("a refused create: %v, asked %q", err, *got)
	}
}

// A GROUP NOT THERE IS DELETED; a refusal, which one not there also answers, never is.
func TestADeleteNeverTakesARefusalForGone(t *testing.T) {
	for code, want := range map[string]error{"ResourceNotFoundException": nil, "AccessDeniedException": ErrRefused} {
		c, got := newFake(t, map[string]reply{"DeleteLogGroup": refusal(code)})

		if err := c.Delete(t.Context(), theImage); !errors.Is(err, want) {
			t.Errorf("%s: Delete: %v, want %v", code, err, want)
		}

		if w := []string{"DeleteLogGroup map[logGroupName:" + theGroup + "]"}; !slices.Equal(*got, w) {
			t.Errorf("asked %q, want %q", *got, w)
		}
	}
}

// A TAIL IS THE STREAMS' LAST EVENTS IN THE ORDER THEY WERE WRITTEN, a line each, and its last bytes.
func TestATailIsWhatTheGroupsStreamsEndWith(t *testing.T) {
	replies := map[string]reply{
		"DescribeLogStreams": {200, `{"logStreams":[{"logStreamName":"build","creationTime":1},` +
			`{"logStreamName":"validate","creationTime":2}]}`},
		"GetLogEvents build":    {200, `{"events":[{"timestamp":1,"message":"one\n"},{"timestamp":3,"message":"three"}]}`},
		"GetLogEvents validate": {200, `{"events":[{"timestamp":2,"message":"two\n"},{"timestamp":4,"message":"\u001b[31mfour\n"}]}`},
	}

	c, got := newFake(t, replies)

	out, err := c.Tail(t.Context(), theImage, 1<<10)
	if err != nil || string(out) != "one\ntwo\nthree\n\x1b[31mfour\n" {
		t.Errorf("the tail is %q, %v", out, err)
	}

	want := "GetLogEvents map[limit:100 logGroupName:" + theGroup + " logStreamName:validate startFromHead:false]"
	if len(*got) != 3 || (*got)[1] != want {
		t.Errorf("asked %q, want second %q", *got, want)
	}

	if out, err = c.Tail(t.Context(), theImage, 7); err != nil || string(out) != "31mfour\n"[1:] {
		t.Errorf("the tail's last 7 bytes are %q, %v", out, err)
	}
}

// ONLY THE NEWEST STREAMS ARE READ, by when they were made.
func TestATailReadsTheNewestStreams(t *testing.T) {
	var streams []string
	for i := range maxStreams + 1 {
		streams = append(streams, fmt.Sprintf(`{"logStreamName":"s%d","creationTime":%d}`, i, i+1))
	}

	replies := map[string]reply{"DescribeLogStreams": {200, `{"logStreams":[` + strings.Join(streams, ",") + `]}`}}
	for i := range maxStreams + 1 {
		replies[fmt.Sprintf("GetLogEvents s%d", i)] = reply{200, `{"events":[]}`}
	}

	c, got := newFake(t, replies)

	out, err := c.Tail(t.Context(), theImage, 10)
	if err != nil || len(out) != 0 {
		t.Errorf("an empty group's tail is %q, %v", out, err)
	}

	if len(*got) != 1+maxStreams || strings.Contains(strings.Join(*got, " "), "logStreamName:s0 ") {
		t.Errorf("asked %q, want the %d newest", *got, maxStreams)
	}
}

// page is a page of no events, and the token before it.
func page(back string) reply { return reply{200, `{"events":[],"nextBackwardToken":"` + back + `"}`} }

// AN EMPTY PAGE IS NOT AN EMPTY STREAM: it is followed back to the events before it, and is the end
// only where AWS answers the token it was asked with.
func TestATailFollowsAnEmptyPageBack(t *testing.T) {
	for name, tc := range map[string]struct {
		second reply
		want   string
	}{
		"events before it": {reply{200, `{"events":[{"timestamp":1,"message":"why"}],"nextBackwardToken":"b"}`}, "why\n"},
		"the end":          {page("a"), ""},
	} {
		c, got := newFake(t, map[string]reply{
			"DescribeLogStreams": {200, `{"logStreams":[{"logStreamName":"s","creationTime":1}]}`},
			"GetLogEvents s":     page("a"), "GetLogEvents s a": tc.second,
		})

		out, err := c.Tail(t.Context(), theImage, 10)
		if err != nil || string(out) != tc.want || len(*got) != 3 {
			t.Errorf("%s: %q, %v after asking %q; want %q", name, out, err, *got, tc.want)
		}
	}
}

// A GROUP THAT CANNOT BE READ IS NOT AN EMPTY ONE, and what went wrong quotes nothing of the answer.
func TestAGroupThatCannotBeReadIsNotEmpty(t *testing.T) {
	one := reply{200, `{"logStreams":[{"logStreamName":"s","creationTime":1}]}`}

	for name, tc := range map[string]struct {
		replies map[string]reply
		want    error
	}{
		"no body":      {map[string]reply{"DescribeLogStreams": {200, ""}}, nil},
		"null":         {map[string]reply{"DescribeLogStreams": {200, "null"}}, ErrBadAnswer},
		"no streams":   {map[string]reply{"DescribeLogStreams": {200, "{}"}}, ErrBadAnswer},
		"no events":    {map[string]reply{"DescribeLogStreams": one}, ErrBadAnswer},
		"more streams": {map[string]reply{"DescribeLogStreams": {200, `{"logStreams":[],"nextToken":"n"}`}}, nil},
		"only empty pages": {map[string]reply{"DescribeLogStreams": one, "GetLogEvents s": page("a"),
			"GetLogEvents s a": page("b"), "GetLogEvents s b": page("c"), "GetLogEvents s c": page("d"),
			"GetLogEvents s d": page("e")}, nil},
		"not there":   {map[string]reply{"DescribeLogStreams": refusal("ResourceNotFoundException")}, ErrNotFound},
		"refused":     {map[string]reply{"DescribeLogStreams": one, "GetLogEvents s": refusal("AccessDeniedException")}, ErrRefused},
		"another":     {map[string]reply{"DescribeLogStreams": refusal("InvalidParameterException")}, nil},
		"a free code": {map[string]reply{"DescribeLogStreams": refusal("Bad " + theSecret)}, nil},
		"redirected":  {map[string]reply{"DescribeLogStreams": {http.StatusFound, ""}}, awsjson.ErrRedirected},
	} {
		c, _ := newFake(t, tc.replies)

		out, err := c.Tail(t.Context(), theImage, 10)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || strings.Contains(err.Error(), theSecret) {
			t.Errorf("%s: %q, %v, want %v", name, out, err, tc.want)
		}
	}
}

// A CLIENT PRINTS NO CREDENTIAL, however it is formatted.
func TestAClientPrintsNoCredential(t *testing.T) {
	c := New("us-west-2", storedCreds{secret: theSecret})

	encoded, err := json.Marshal(*c)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	for _, s := range []string{fmt.Sprintf("%v %+v %#v %s %t", *c, *c, *c, *c, *c), fmt.Sprintf("%+v %#v", c, c),
		string(encoded), c.LogValue().String()} {
		if strings.Contains(s, theSecret) || !strings.Contains(s, "awslogs.Client{") {
			t.Errorf("rendered %s", s)
		}
	}
}
