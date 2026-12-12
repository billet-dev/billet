package ec2

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awscreds"
)

// networkReader serves the answer EC2 gave the connector probe for each action
// (testdata/network, 2026-12-12), by the action and its one id asked.
func networkReader(t *testing.T, bodies map[string]string) Reader {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := readBody(t, r)

		for want, name := range bodies {
			if strings.Contains(b, want) {
				body, err := os.ReadFile(filepath.Join("testdata", "network", name))
				if err != nil {
					t.Error(err)
				}

				_, _ = w.Write(body) //nolint:errcheck // the reader's reading is the assertion

				return
			}
		}

		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<Response><Errors><Error><Code>Unexpected</Code></Error></Errors></Response>`)) //nolint:errcheck // a request no fixture answers
	}))
	t.Cleanup(srv.Close)

	r, err := NewReader("deployment", "us-west-2", srv.URL, WithHTTPClient(srv.Client()),
		WithCredentials(awscreds.Static{AccessKeyID: "AKID", SecretAccessKey: "s"}))
	if err != nil {
		t.Fatal(err)
	}

	return r
}

// THE READER READS WHAT EC2 ANSWERED: both subnets in their VPC, DNS support off and on, the
// session group's one rule to the gateway's /32, and the refused group's default egress beside a
// rule naming another group.
func TestTheNetworkReaderReadsWhatEC2Answered(t *testing.T) {
	t.Parallel()

	r := networkReader(t, map[string]string{
		"Action=DescribeSubnets":         "describe-subnets.xml",
		"VpcId=vpc-00000000000000001":    "describe-vpc-attribute-off.xml",
		"VpcId=vpc-00000000000000002":    "describe-vpc-attribute-on.xml",
		"GroupId.1=sg-00000000000000002": "describe-security-groups.xml",
		"GroupId.1=sg-00000000000000003": "describe-security-groups.xml",
		"VpcId=vpc-00000000000000003":    "describe-vpc-attribute-off.xml",
		"GroupId.1=sg-00000000000000001": "describe-security-groups-bad.xml",
	})

	vpcs, err := r.SubnetVPCs(t.Context(), []string{"subnet-00000000000000001", "subnet-00000000000000002"})
	if err != nil || len(vpcs) != 2 || vpcs["subnet-00000000000000001"] != "vpc-00000000000000001" ||
		vpcs["subnet-00000000000000002"] != "vpc-00000000000000001" {
		t.Errorf("the subnets: %v %v", vpcs, err)
	}

	if _, err := r.SubnetVPCs(t.Context(), []string{"subnet-00000000000000001", "subnet-00000000000000009"}); !errors.Is(err, errShort) {
		t.Errorf("a subnet the answer does not name: %v, want it said short", err)
	}

	if dns, err := r.DNSSupport(t.Context(), "vpc-00000000000000001"); err != nil || dns {
		t.Errorf("the connector's VPC: %v %v, want DNS off", dns, err)
	}

	if dns, err := r.DNSSupport(t.Context(), "vpc-00000000000000002"); err != nil || !dns {
		t.Errorf("the default VPC: %v %v, want DNS on", dns, err)
	}

	if _, err := r.DNSSupport(t.Context(), "vpc-00000000000000003"); err == nil {
		t.Error("an answer naming another VPC was taken as the VPC asked")
	}

	if _, err := r.Egress(t.Context(), []string{"sg-00000000000000003"}); !errors.Is(err, errShort) {
		t.Errorf("a group the answer does not name: %v, want it said short", err)
	}

	sess, err := r.Egress(t.Context(), []string{"sg-00000000000000002"})
	if got := sess["sg-00000000000000002"]; err != nil || len(got) != 1 || got[0].Protocol != "tcp" || !got[0].HasPorts ||
		got[0].FromPort != 3128 || got[0].ToPort != 3128 || !slices.Equal(got[0].CIDRs, []string{"10.232.1.10/32"}) ||
		len(got[0].Groups)+len(got[0].IPv6CIDRs)+len(got[0].PrefixLists) != 0 {
		t.Errorf("the session group: %+v %v", sess, err)
	}

	bad, err := r.Egress(t.Context(), []string{"sg-00000000000000001"})
	if got := bad["sg-00000000000000001"]; err != nil || len(got) != 2 || got[0].Protocol != "-1" || got[0].HasPorts ||
		!slices.Equal(got[0].CIDRs, []string{"0.0.0.0/0"}) ||
		!slices.Equal(got[1].Groups, []string{"sg-00000000000000002"}) || len(got[1].CIDRs) != 0 {
		t.Errorf("the refused group: %+v %v", bad, err)
	}
}
