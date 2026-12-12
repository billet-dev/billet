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

	// AS EC2 ANSWERS, a subnet it does not hold left out, never named with no VPC.
	out := map[string]string{}
	for _, id := range ids {
		if v, ok := n.vpcs[id]; ok {
			out[id] = v
		}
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
		if rules, ok := n.rules[g]; ok {
			out[g] = rules
		}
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
		}, true},
		{"its group open", func(r *rig) {
			r.network().rules["sg-a"] = []ec2.EgressRule{{Protocol: "-1", CIDRs: []string{"0.0.0.0/0"}}}
		}, true},
		{"its read refused", func(r *rig) { r.l.connectorErr = awsmicrovm.ErrAccessDenied }, false},
		{"its subnets unread", func(r *rig) { r.network().err = errors.New("throttled") }, false},
		{"two connectors configured", func(r *rig) { r.p.cfg.Egress = []string{testConnector, testConnector} }, true},
		{"its version answered as another", func(r *rig) {
			r.l.versions = map[string]awsmicrovm.Connector{testConnector + ":3": version(testConnector+":2",
				[]string{"subnet-a"}, []string{"sg-a"})}
		}, false},
		{"a subnet answered no VPC", func(r *rig) {
			r.l.versions = map[string]awsmicrovm.Connector{testConnector + ":3": version(testConnector+":3",
				[]string{"subnet-a", "subnet-z"}, []string{"sg-a"})}
		}, false},
		{"a group not answered", func(r *rig) {
			r.l.versions = map[string]awsmicrovm.Connector{testConnector + ":3": version(testConnector+":3",
				[]string{"subnet-a"}, []string{"sg-a", "sg-z"})}
		}, false},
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

// egressOf is the connectors the run of the record named name was asked with.
func (r *rig) egressOf(t *testing.T, name string) []string {
	t.Helper()

	rec := mustRecord(t, r.p, name)

	r.l.mu.Lock()
	defer r.l.mu.Unlock()

	return r.l.inputs[rec.Token].Egress
}

// unsent records a run of spec that was never answered, naming egress, as a crash between its
// record and its send leaves it.
func (r *rig) unsent(t *testing.T, spec provider.Spec, egress ...string) {
	t.Helper()

	rec, err := r.p.newRecord(spec, testImage, "1.0", egress[0])
	if err != nil {
		t.Fatal(err)
	}

	rec.Egress = egress

	if err := r.p.rs.put(rec); err != nil {
		t.Fatal(err)
	}
}

// A RECORDED RUN IS ASKED AGAIN NAMING THE VERSION IT RECORDED, proved again now, whatever version
// is latest since: a record is asked again as it is.
func TestARecordedRunIsAskedAgainWithItsVersionProvedAgain(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-unsent", nil)
	r.unsent(t, spec, testConnector+":3")
	r.l.latest = 4

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	if got := r.egressOf(t, spec.Name); len(got) != 1 || got[0] != testConnector+":3" {
		t.Errorf("the recorded run was asked naming %v, want its recorded %s:3", got, testConnector)
	}
}

// A RECORDED RUN WHOSE VERSION IS REFUSED NOW IS RELEASED, NEVER FINISHED: its MicroVM, which its
// first send may have made, is learned by its token and ended, and the launch refused; a terminate
// that failed leaves it releasing, and the next launch settles it rather than resuming it.
func TestARecordedRunWhoseConnectorIsRefusedNowIsReleased(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-unsent", nil)
	r.unsent(t, spec, testConnector+":3")
	r.network().dns = true
	r.l.terminateErr = awsmicrovm.ErrThrottled

	if _, err := r.launch(t, spec); !errors.Is(err, ErrConnectorRefused) {
		t.Fatalf("the launch: %v, want the connector refused", err)
	}

	if rec := mustRecord(t, r.p, spec.Name); !rec.Releasing || rec.ID == "" {
		t.Fatalf("after a terminate that failed the run is %+v, want it releasing with its MicroVM learned", rec)
	}

	// THE NEXT LAUNCH, ITS CONNECTOR FINE AGAIN, SETTLES THE RUN, never resumes it.
	r.network().dns = false

	if _, err := r.launch(t, spec); err != nil {
		t.Fatalf("the launch after: %v", err)
	}

	r.l.mu.Lock()
	ended := 0

	for _, vm := range r.l.vms {
		if vm.state == awsmicrovm.StateTerminating || vm.state == awsmicrovm.StateTerminated {
			ended++
		}
	}
	r.l.mu.Unlock()

	if ended != 1 || r.l.runs != 2 {
		t.Errorf("%d of %d runs ended, want the refused one ended and a new one run", ended, r.l.runs)
	}

	if got := r.egressOf(t, spec.Name); len(got) != 1 || got[0] != testConnector+":3" {
		t.Errorf("the new run named %v, want the version proved for it", got)
	}
}

// A RECORDED RUN REFUSED AND ENDED IS FORGOTTEN: nothing of it is resumed, whether its connector
// is refused now or the record names other than one, and the new run proved after it is refused
// too while the connector's latest version is.
func TestARecordedRunRefusedIsForgotten(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		egress []string
		dns    bool
	}{
		{"its connector refused now", []string{testConnector + ":3"}, true},
		{"two connectors recorded", []string{testConnector + ":3", testConnector + ":4"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newRig(t)
			spec := browserSpec(t, "billet-ws-unsent", nil)
			r.unsent(t, spec, tc.egress...)
			r.network().dns = tc.dns

			refusedAndForgotten(t, r, spec)
		})
	}
}

func refusedAndForgotten(t *testing.T, r *rig, spec provider.Spec) {
	t.Helper()

	if _, err := r.launch(t, spec); !errors.Is(err, ErrConnectorRefused) {
		t.Fatalf("the launch: %v, want the connector refused", err)
	}

	if _, found, err := r.p.rs.get(spec.Name); found || err != nil {
		t.Errorf("the refused run's record: %v %v, want it settled and gone", found, err)
	}

	if got := strings.Join(r.order, " "); strings.Contains(got, "register") {
		t.Errorf("a refused run went on to %q", got)
	}
}

// A RECORDED RUN WHOSE PROOF CANNOT TELL IS NOT SENT: nothing is asked of Lambda.
func TestARecordedRunWhoseProofCannotTellIsNotSent(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-unsent", nil)
	r.unsent(t, spec, testConnector+":3")
	r.network().err = errors.New("throttled")

	_, err := r.launch(t, spec)
	if err == nil || errors.Is(err, ErrConnectorRefused) {
		t.Fatalf("the launch: %v, want could-not-tell", err)
	}

	r.l.mu.Lock()
	runs := r.l.runs
	r.l.mu.Unlock()

	if runs != 0 {
		t.Errorf("%d runs were made", runs)
	}
}

// THE VERSION A RUN NAMES IS THE ONE JUDGED: an open group in the latest version's own
// configuration refuses it, whatever the connector's unqualified read says.
func TestTheVersionARunNamesIsTheOneJudged(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	r.l.versions = map[string]awsmicrovm.Connector{testConnector + ":3": {ARN: testConnector, Version: 3,
		VersionARN: testConnector + ":3", State: awsmicrovm.ConnectorActive, Subnets: []string{"subnet-a"},
		Groups: []string{"sg-open"}}}
	r.network().rules["sg-open"] = []ec2.EgressRule{{Protocol: "-1", CIDRs: []string{"0.0.0.0/0"}}}

	if _, err := r.launch(t, browserSpec(t, "billet-ws-open", nil)); !errors.Is(err, ErrConnectorRefused) {
		t.Errorf("a launch whose version's group is open: %v, want refused", err)
	}
}

// A RUN THAT ENDED IS FOLLOWED BY ONE PROVED AFRESH, naming the version latest now.
func TestARunAfterOneEndedNamesTheVersionLatestNow(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-again", nil)

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	first := mustRecord(t, r.p, spec.Name)

	r.l.mu.Lock()
	r.l.vms[first.ID].state = awsmicrovm.StateTerminated
	r.l.latest = 4
	r.l.mu.Unlock()

	if _, err := r.launch(t, spec); err != nil {
		t.Fatal(err)
	}

	if got := r.egressOf(t, spec.Name); len(got) != 1 || got[0] != testConnector+":4" {
		t.Errorf("the run after the ended one named %v, want %s:4", got, testConnector)
	}
}

// A GATEWAY'S OWN PREFIX IS ITS ADDRESS'S: a /128 for an IPv6 one, a /32 for one written mapped.
func TestTheGatewaysPrefixIsItsAddresss(t *testing.T) {
	t.Parallel()

	rule := func(cidr string, v6 bool) map[string][]ec2.EgressRule {
		r := ec2.EgressRule{Protocol: "tcp", FromPort: 3128, ToPort: 3128, HasPorts: true}
		if v6 {
			r.IPv6CIDRs = []string{cidr}
		} else {
			r.CIDRs = []string{cidr}
		}

		return map[string][]ec2.EgressRule{"sg-a": {r}}
	}

	if err := judgeEgress(rule("2001:db8::10/128", true), netip.MustParseAddrPort("[2001:db8::10]:3128")); err != nil {
		t.Errorf("an IPv6 gateway's /128: %v", err)
	}

	if err := judgeEgress(rule("203.0.113.10/32", false), netip.MustParseAddrPort("[::ffff:203.0.113.10]:3128")); err != nil {
		t.Errorf("a gateway written mapped: %v", err)
	}

	if err := judgeEgress(rule("2001:db8::/64", true), netip.MustParseAddrPort("[2001:db8::10]:3128")); err == nil {
		t.Error("an IPv6 gateway's /64 was admitted")
	}
}

// version is a read of the connector's version versionARN, active, in subnets with groups.
func version(versionARN string, subnets, groups []string) awsmicrovm.Connector {
	return awsmicrovm.Connector{ARN: testConnector, Version: 3, VersionARN: versionARN,
		State: awsmicrovm.ConnectorActive, Subnets: subnets, Groups: groups}
}

// A RECORDED RUN WHOSE VERSION IS NO LONGER ACTIVE IS RELEASED, AND A NEW RUN OF THE LATEST FOLLOWS:
// a connector's update leaves the session started on the version proved now, not failed.
func TestARecordedRunOfAVersionNoLongerActiveIsFollowedByOneOfTheLatest(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-updated", nil)
	r.unsent(t, spec, testConnector+":3")

	old := version(testConnector+":3", []string{"subnet-a"}, []string{"sg-a"})
	old.State = "INACTIVE"
	r.l.versions = map[string]awsmicrovm.Connector{testConnector + ":3": old}
	r.l.latest = 4

	if _, err := r.launch(t, spec); err != nil {
		t.Fatalf("the launch: %v", err)
	}

	if got := r.egressOf(t, spec.Name); len(got) != 1 || got[0] != testConnector+":4" {
		t.Errorf("the new run named %v, want the latest %s:4", got, testConnector)
	}

	r.l.mu.Lock()
	ended := 0

	for _, vm := range r.l.vms {
		if vm.state == awsmicrovm.StateTerminating || vm.state == awsmicrovm.StateTerminated {
			ended++
		}
	}

	runs := r.l.runs
	r.l.mu.Unlock()

	if ended != 1 || runs != 2 {
		t.Errorf("%d of %d runs ended, want the recorded one ended and a new one run", ended, runs)
	}

	// SETTLED ONCE: the released run is not asked to end again by the same launch.
	if n := strings.Count(strings.Join(r.order, " "), "terminate"); n != 1 {
		t.Errorf("the launch asked %d terminates, want one", n)
	}
}

// A RUN BEING RELEASED IS SETTLED WITHOUT A PROOF FIRST: a network that cannot be read keeps it
// from nothing, however the launch after it ends.
func TestARunBeingReleasedIsSettledWithoutAProof(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	spec := browserSpec(t, "billet-ws-releasing", nil)
	r.unsent(t, spec, testConnector+":3")

	rec := mustRecord(t, r.p, spec.Name)
	rec.Releasing = true

	if err := r.p.rs.put(rec); err != nil {
		t.Fatal(err)
	}

	r.network().err = errors.New("throttled")

	if _, err := r.launch(t, spec); err == nil {
		t.Fatal("a launch whose new run could not be proved started")
	}

	if _, found, err := r.p.rs.get(spec.Name); found || err != nil {
		t.Errorf("the run being released: %v %v, want it settled and gone", found, err)
	}
}
