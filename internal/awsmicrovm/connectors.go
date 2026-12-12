package awsmicrovm

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// connectorAPIVersion is the network connectors' API (lambda-core), at the same endpoint and
// signed for the same service as a MicroVM's (measured 2026-12-12).
const connectorAPIVersion = "/2026-04-04"

// ActionGetConnector is the one connector action billet asks: reading the deployment's egress
// connector, which IAM authorizes on the connector (AWS's Service Authorization Reference for
// Lambda, read 2026-12-12).
const ActionGetConnector = "lambda:GetNetworkConnector"

// ConnectorIAMActions is the connector read.
func ConnectorIAMActions() []string { return []string{ActionGetConnector} }

// Connector is a VPC egress network connector as one read of it answers: its ARN, the version
// read and that version's qualified ARN, its state, and where its interfaces are.
type Connector struct {
	ARN        string
	Version    int64
	VersionARN string
	State      string
	Protocol   string
	Subnets    []string
	Groups     []string
}

// ConnectorActive is the one state a run's connector is in.
const ConnectorActive = "ACTIVE"

var (
	connectorARNRe     = regexp.MustCompile(`^arn:aws[a-z-]*:lambda:[a-z0-9-]+:[0-9]{12}:network-connector:[A-Za-z0-9_-]+$`)
	connectorVersionRe = regexp.MustCompile(`^(arn:aws[a-z-]*:lambda:[a-z0-9-]+:[0-9]{12}:network-connector:[A-Za-z0-9_-]+):([1-9][0-9]{0,17})$`)
	connectorIDRe      = regexp.MustCompile(`^(subnet|sg)-[0-9a-f]{8,17}$`)
	connectorState     = []string{"PENDING", "ACTIVE", "INACTIVE", "FAILED", "DELETING", "DELETE_FAILED"}
)

// ValidConnector reports whether arn is one network connector's unqualified ARN.
func ValidConnector(arn string) bool { return connectorARNRe.MatchString(arn) }

// GetConnector reads a connector: by its unqualified ARN, its latest version's ARN with the
// unqualified configuration, or by a version's qualified ARN, that version and its configuration.
// An answer naming another connector or version, a configuration but a VPC egress one, or an id
// of a shape EC2 never makes is ErrBadAnswer. Fields are as measured 2026-12-12: an unqualified
// read answers LatestVersion and LatestVersionArn and no Version; a qualified one Version and
// VersionArn and no LatestVersion.
func (c *Client) GetConnector(ctx context.Context, arn string) (Connector, error) {
	base, qualified := arn, ""
	if m := connectorVersionRe.FindStringSubmatch(arn); m != nil {
		base, qualified = m[1], m[2]
	}

	if !ValidConnector(base) {
		return Connector{}, errors.New("awsmicrovm: a connector is read by its ARN, or a version's")
	}

	var w struct {
		Arn              string
		LatestVersion    int64
		LatestVersionArn string
		Version          int64
		VersionArn       string
		State            string
		Configuration    map[string]struct {
			NetworkProtocol string
			SubnetIDs       []string `json:"SubnetIds"`
			GroupIDs        []string `json:"SecurityGroupIds"`
		}
	}

	if err := c.callAt(ctx, connectorAPIVersion, http.MethodGet, "/network-connectors/"+pathSegment(arn), nil, nil,
		&w); err != nil {
		return Connector{}, err
	}

	vpc, ok := w.Configuration["VpcEgressConfiguration"]

	version, versionARN := w.LatestVersion, w.LatestVersionArn
	if qualified != "" {
		version, versionARN = w.Version, w.VersionArn
	}

	switch {
	case w.Arn != base, version < 1, versionARN != base+":"+strconv.FormatInt(version, 10),
		qualified != "" && versionARN != arn,
		!slices.Contains(connectorState, w.State), len(w.Configuration) != 1, !ok,
		len(vpc.SubnetIDs) == 0, len(vpc.GroupIDs) == 0:
		return Connector{}, ErrBadAnswer
	}

	for _, id := range slices.Concat(vpc.SubnetIDs, vpc.GroupIDs) {
		if !connectorIDRe.MatchString(id) {
			return Connector{}, ErrBadAnswer
		}
	}

	for _, id := range vpc.SubnetIDs {
		if !strings.HasPrefix(id, "subnet-") {
			return Connector{}, ErrBadAnswer
		}
	}

	for _, id := range vpc.GroupIDs {
		if !strings.HasPrefix(id, "sg-") {
			return Connector{}, ErrBadAnswer
		}
	}

	return Connector{
		ARN: w.Arn, Version: version, VersionARN: versionARN, State: w.State,
		Protocol: vpc.NetworkProtocol, Subnets: vpc.SubnetIDs, Groups: vpc.GroupIDs,
	}, nil
}
