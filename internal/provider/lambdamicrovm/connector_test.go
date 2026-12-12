package lambdamicrovm

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/ec2"
)

const testConnector = "arn:aws:lambda:us-west-2:111122223333:network-connector:nc-sessions"

// fakeNetwork answers the connector's network as the proof admits it: both subnets in one VPC,
// that VPC's DNS off, its group letting out TCP to the rig's gateway alone; a test changes it.
type fakeNetwork struct {
	mu     sync.Mutex
	vpcs   map[string]string
	dns    bool
	rules  map[string][]ec2.EgressRule
	err    error
	asked  int
	subnet []string
}

func newFakeNetwork() *fakeNetwork {
	return &fakeNetwork{
		vpcs: map[string]string{"subnet-a": "vpc-a", "subnet-b": "vpc-a"},
		rules: map[string][]ec2.EgressRule{"sg-a": {{
			Protocol: "tcp", FromPort: 3128, ToPort: 3128, HasPorts: true, CIDRs: []string{"203.0.113.10/32"},
		}}},
	}
}

func (n *fakeNetwork) SubnetVPCs(_ context.Context, ids []string) (map[string]string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.asked++
	n.subnet = ids

	if n.err != nil {
		return nil, n.err
	}

	out := map[string]string{}
	for _, id := range ids {
		out[id] = n.vpcs[id]
	}

	return out, nil
}

func (n *fakeNetwork) DNSSupport(_ context.Context, vpc string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	if vpc != "vpc-a" && vpc != "vpc-b" {
		return false, errors.New("no such vpc")
	}

	return n.dns, nil
}

func (n *fakeNetwork) Egress(_ context.Context, groups []string) (map[string][]ec2.EgressRule, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	out := map[string][]ec2.EgressRule{}
	for _, g := range groups {
		out[g] = n.rules[g]
	}

	return out, nil
}

func (r *rig) network() *fakeNetwork {
	n, ok := r.p.cfg.Network.(*fakeNetwork)
	if !ok {
		panic("the rig's network is not the fake")
	}

	return n
}

// A RUN NAMES THE CONNECTOR'S VERSION ITS LAUNCH PROVED, never the unqualified connector, which
// follows whatever version is latest; its subnets are the ones the connector read named.
func TestARunNamesTheConnectorVersionItsLaunchProved(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	if _, err := r.launch(t, browserSpec(t, "billet-ws-proved", nil)); err != nil {
		t.Fatal(err)
	}

	r.l.mu.Lock()
	var egress []string
	for _, in := range r.l.inputs {
		egress = in.Egress
	}
	r.l.mu.Unlock()

	if len(egress) != 1 || egress[0] != testConnector+":3" {
		t.Errorf("the run names %v, want the proved version %s", egress, testConnector+":3")
	}

	if n := r.network(); n.asked == 0 || strings.Join(n.subnet, ",") != "subnet-a,subnet-b" {
		t.Errorf("the proof read subnets %v (%d reads), want the connector's", n.subnet, n.asked)
	}
}

// A CONNECTOR THE PROOF REFUSES, OR CANNOT READ, RUNS NOTHING AND RECORDS NOTHING: each refusal
// is ErrConnectorRefused, a read that failed is not, and BrowserReady says not ready for both.
func TestAConnectorTheProofRefusesRunsNothing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		edit    func(*rig)
		refused bool
	}{
		{"its VPC answers DNS", func(r *rig) { r.network().dns = true }, true},
		{"its subnets in two VPCs", func(r *rig) { r.network().vpcs["subnet-b"] = "vpc-b" }, true},
		{"not active", func(r *rig) {
			r.l.connector = &awsmicrovm.Connector{ARN: testConnector, Version: 1, VersionARN: testConnector + ":1",
				State: "PENDING", Subnets: []string{"subnet-a"}, Groups: []string{"sg-a"}}
		}, false},
		{"its group open", func(r *rig) {
			r.network().rules["sg-a"] = []ec2.EgressRule{{Protocol: "-1", CIDRs: []string{"0.0.0.0/0"}}}
		}, true},
		{"its read refused", func(r *rig) { r.l.connectorErr = awsmicrovm.ErrAccessDenied }, false},
		{"its subnets unread", func(r *rig) { r.network().err = errors.New("throttled") }, false},
		{"two connectors configured", func(r *rig) { r.p.cfg.Egress = []string{testConnector, testConnector} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newRig(t)
			tc.edit(r)

			_, err := r.launch(t, browserSpec(t, "billet-ws-refused", nil))
			if err == nil {
				t.Fatal("a session on a connector the proof did not admit was launched")
			}

			if errors.Is(err, ErrConnectorRefused) != tc.refused {
				t.Errorf("the launch: %v, want refused %v", err, tc.refused)
			}

			r.l.mu.Lock()
			runs := len(r.l.inputs)
			r.l.mu.Unlock()

			if runs != 0 {
				t.Errorf("%d runs were asked", runs)
			}

			if names, err := r.p.rs.names(); err != nil || len(names) != 0 {
				t.Errorf("records %v %v, want none", names, err)
			}

			if err := r.p.BrowserReady(t.Context()); !errors.Is(err, provider.ErrWorkspaceNotReady) {
				t.Errorf("BrowserReady: %v, want not ready", err)
			}
		})
	}
}

// THE GROUPS' EGRESS IS JUDGED WHOLE: TCP to the gateway's own address and port alone, at least
// once, and nothing else in any group.
func TestTheConnectorsEgressIsTheGatewaysAlone(t *testing.T) {
	t.Parallel()

	gw := netip.MustParseAddrPort("203.0.113.10:3128")
	ok := ec2.EgressRule{Protocol: "tcp", FromPort: 3128, ToPort: 3128, HasPorts: true, CIDRs: []string{"203.0.113.10/32"}}

	with := func(edit func(*ec2.EgressRule)) ec2.EgressRule {
		r := ok
		r.CIDRs = append([]string(nil), ok.CIDRs...)
		edit(&r)

		return r
	}

	for _, tc := range []struct {
		name  string
		rules map[string][]ec2.EgressRule
		claim string
	}{
		{"the gateway alone", map[string][]ec2.EgressRule{"sg-a": {ok}}, ""},
		{"by protocol number", map[string][]ec2.EgressRule{"sg-a": {with(func(r *ec2.EgressRule) { r.Protocol = "6" })}}, ""},
		{"in two groups", map[string][]ec2.EgressRule{"sg-a": {ok}, "sg-b": {ok}}, ""},
		{"every protocol", map[string][]ec2.EgressRule{"sg-a": {
			{Protocol: "-1", CIDRs: []string{"0.0.0.0/0"}}}}, "not TCP alone"},
		{"udp", map[string][]ec2.EgressRule{"sg-a": {with(func(r *ec2.EgressRule) { r.Protocol = "udp" })}},
			"not TCP alone"},
		{"another port", map[string][]ec2.EgressRule{"sg-a": {with(func(r *ec2.EgressRule) { r.FromPort, r.ToPort = 443, 443 })}},
			"ports other"},
		{"a range of ports", map[string][]ec2.EgressRule{"sg-a": {with(func(r *ec2.EgressRule) { r.ToPort = 3129 })}},
			"ports other"},
		{"no ports", map[string][]ec2.EgressRule{"sg-a": {with(func(r *ec2.EgressRule) { r.HasPorts = false })}},
			"ports other"},
		{"another address", map[string][]ec2.EgressRule{"sg-a": {
			with(func(r *ec2.EgressRule) { r.CIDRs = []string{"203.0.113.11/32"} })}}, "not the gateway's"},
		{"a wider prefix", map[string][]ec2.EgressRule{"sg-a": {
			with(func(r *ec2.EgressRule) { r.CIDRs = []string{"203.0.113.10/31"} })}}, "not the gateway's"},
		{"an IPv6 range too", map[string][]ec2.EgressRule{"sg-a": {
			with(func(r *ec2.EgressRule) { r.IPv6CIDRs = []string{"::/0"} })}}, "not the gateway's"},
		{"another group", map[string][]ec2.EgressRule{"sg-a": {
			with(func(r *ec2.EgressRule) { r.CIDRs, r.Groups = nil, []string{"sg-gw"} })}}, "another group"},
		{"a prefix list", map[string][]ec2.EgressRule{"sg-a": {
			with(func(r *ec2.EgressRule) { r.PrefixLists = []string{"pl-1"} })}}, "prefix list"},
		{"one group open", map[string][]ec2.EgressRule{"sg-a": {ok}, "sg-b": {{Protocol: "-1",
			CIDRs: []string{"0.0.0.0/0"}}}}, "sg-b"},
		{"nothing out", map[string][]ec2.EgressRule{"sg-a": nil}, "nothing to the gateway"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := judgeEgress(tc.rules, gw)

			switch {
			case tc.claim == "" && err != nil:
				t.Errorf("judgeEgress: %v, want admitted", err)
			case tc.claim != "" && (!errors.Is(err, ErrConnectorRefused) || !strings.Contains(err.Error(), tc.claim)):
				t.Errorf("judgeEgress: %v, want refused naming %q", err, tc.claim)
			}
		})
	}
}
