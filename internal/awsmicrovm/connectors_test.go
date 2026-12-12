package awsmicrovm

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const fixtureConnector = "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-00000000-0000-0000-0000-000000000002"

// connectorFixture serves one answer Lambda gave the connector probe (testdata/connectors,
// 2026-12-12) at status, with the refusal's header it gave when it refused, and records the path.
func connectorFixture(t *testing.T, name string, status int, errType string) (*Client, *string) {
	t.Helper()

	body, err := os.ReadFile(filepath.Join("testdata", "connectors", name))
	if err != nil {
		t.Fatal(err)
	}

	var path string

	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()

		if errType != "" {
			w.Header().Set("X-Amzn-Errortype", errType)
		}

		w.WriteHeader(status)
		_, _ = w.Write(body) //nolint:errcheck // the client's reading is the assertion
	})

	return c, &path
}

// BILLET'S CLIENT READS THE CONNECTOR AS LAMBDA ANSWERED IT: an unqualified read names its latest
// version and that version's ARN, its subnets and its group, at the connectors' own API version
// with the ARN one escaped segment; a version's read, which answers no latest version, is not one
// billet takes; a connector not there is ErrNotFound.
func TestTheClientReadsTheConnectorLambdaAnswered(t *testing.T) {
	t.Parallel()

	c, path := connectorFixture(t, "get-network-connector.json", http.StatusOK, "")

	got, err := c.GetConnector(t.Context(), fixtureConnector)
	if err != nil || got.ARN != fixtureConnector || got.Version != 1 || got.VersionARN != fixtureConnector+":1" ||
		got.State != ConnectorActive || got.Protocol != "IPv4" || len(got.Subnets) != 2 ||
		!slices.Equal(got.Groups, []string{"sg-00000000000000002"}) {
		t.Errorf("the connector: %+v %v", got, err)
	}

	if want := "/2026-04-04/network-connectors/" + strings.ReplaceAll(fixtureConnector, ":", "%3A"); *path != want {
		t.Errorf("the read asked %s, want %s", *path, want)
	}

	v1, _ := connectorFixture(t, "get-network-connector-v1.json", http.StatusOK, "")
	if _, err := v1.GetConnector(t.Context(), fixtureConnector); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("a version's answer to an unqualified read: %v, want ErrBadAnswer", err)
	}

	missing, _ := connectorFixture(t, "get-network-connector-missing.json", http.StatusNotFound,
		"ResourceNotFoundException")
	if _, err := missing.GetConnector(t.Context(), fixtureConnector); !errors.Is(err, ErrNotFound) {
		t.Errorf("a connector not there: %v, want ErrNotFound", err)
	}

	// A VERSION'S READ BY ITS QUALIFIED ARN answers that version, held to the version asked.
	if got, err := v1.GetConnector(t.Context(), fixtureConnector+":1"); err != nil || got.Version != 1 ||
		got.VersionARN != fixtureConnector+":1" || len(got.Groups) != 1 {
		t.Errorf("a version's read: %+v %v", got, err)
	}

	if _, err := v1.GetConnector(t.Context(), fixtureConnector+":2"); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("a version's read answered as another version: %v, want ErrBadAnswer", err)
	}

	if _, err := c.GetConnector(t.Context(), fixtureConnector+":1"); !errors.Is(err, ErrBadAnswer) {
		t.Errorf("an unqualified answer to a version's read: %v, want ErrBadAnswer", err)
	}

	for _, arn := range []string{fixtureConnector + ":0", fixtureConnector + ":x", "nc-1",
		"arn:aws:lambda:us-west-2:111122223333:microvm-image:x"} {
		if _, err := c.GetConnector(t.Context(), arn); err == nil || errors.Is(err, ErrBadAnswer) {
			t.Errorf("GetConnector(%s): %v, want refused before it is asked", arn, err)
		}
	}
}

// AN ANSWER BILLET CANNOT HOLD TO THE CONNECTOR ASKED IS ErrBadAnswer: another connector, its
// version's ARN not its own, a configuration but a VPC egress one, or an id EC2 never makes.
func TestAConnectorsAnswerIsHeldToTheConnectorAsked(t *testing.T) {
	t.Parallel()

	good, err := os.ReadFile(filepath.Join("testdata", "connectors", "get-network-connector.json"))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, old, new string }{
		{"another connector", `"Arn": "` + fixtureConnector, `"Arn": "` + fixtureConnector + "9"},
		{"another version's ARN", fixtureConnector + `:1"`, fixtureConnector + `:2"`},
		{"no version", `"LatestVersion": 1`, `"LatestVersion": 0`},
		{"another configuration", `"VpcEgressConfiguration"`, `"SomethingElse"`},
		{"a second configuration", `"VpcEgressConfiguration": {`, `"SomethingElse": {}, "VpcEgressConfiguration": {`},
		{"a subnet id of another shape", `"subnet-00000000000000001"`, `"subnet-$(x)"`},
		{"a group that is a subnet", `"sg-00000000000000002"`, `"subnet-00000000000000003"`},
		{"an unknown state", `"State": "ACTIVE"`, `"State": "READY"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if !strings.Contains(string(good), tc.old) {
				t.Fatalf("the fixture has no %s", tc.old)
			}

			body := strings.Replace(string(good), tc.old, tc.new, 1)

			c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body)) //nolint:errcheck // the client's reading is the assertion
			})

			if _, err := c.GetConnector(t.Context(), fixtureConnector); !errors.Is(err, ErrBadAnswer) {
				t.Errorf("GetConnector: %v, want ErrBadAnswer", err)
			}
		})
	}
}
