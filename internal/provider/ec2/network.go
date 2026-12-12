package ec2

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
)

// The network reads a lambda-microvm node proves its sessions' connector with (ADR-057): where
// its interfaces are, whether their VPC answers DNS, and what their groups let out. EC2 authorizes
// none of them on a resource.
const (
	ActionDescribeSubnets        = "ec2:DescribeSubnets"
	ActionDescribeVpcAttribute   = "ec2:DescribeVpcAttribute"
	ActionDescribeSecurityGroups = "ec2:DescribeSecurityGroups"
)

// NetworkReadIAMActions are the network reads.
func NetworkReadIAMActions() []string {
	return []string{ActionDescribeSubnets, ActionDescribeVpcAttribute, ActionDescribeSecurityGroups}
}

// EgressRule is one of a security group's egress permissions as EC2 answers it: its protocol
// (-1 for every one), its port range when it has one, and every destination it names.
type EgressRule struct {
	Protocol         string
	FromPort, ToPort int
	HasPorts         bool
	CIDRs            []string
	IPv6CIDRs        []string
	Groups           []string
	PrefixLists      []string
}

type describeSubnetsResponse struct {
	Subnets []struct {
		ID  string `xml:"subnetId"`
		VPC string `xml:"vpcId"`
	} `xml:"subnetSet>item"`
}

type describeVpcAttributeResponse struct {
	VPC        string `xml:"vpcId"`
	DNSSupport struct {
		Value string `xml:"value"`
	} `xml:"enableDnsSupport"`
}

type describeSecurityGroupsResponse struct {
	Groups []struct {
		ID     string `xml:"groupId"`
		Egress []struct {
			Protocol string `xml:"ipProtocol"`
			FromPort string `xml:"fromPort"`
			ToPort   string `xml:"toPort"`
			Groups   []struct {
				ID string `xml:"groupId"`
			} `xml:"groups>item"`
			CIDRs []struct {
				CIDR string `xml:"cidrIp"`
			} `xml:"ipRanges>item"`
			IPv6 []struct {
				CIDR string `xml:"cidrIpv6"`
			} `xml:"ipv6Ranges>item"`
			PrefixLists []struct {
				ID string `xml:"prefixListId"`
			} `xml:"prefixListIds>item"`
		} `xml:"ipPermissionsEgress>item"`
	} `xml:"securityGroupInfo>item"`
}

// errShort is an answer that does not name every id it was asked.
var errShort = errors.New("ec2: the answer does not name every id asked")

// SubnetVPCs is the VPC of each subnet ids names, every one of them answered.
func (r Reader) SubnetVPCs(ctx context.Context, ids []string) (map[string]string, error) {
	params := url.Values{}
	params.Set("Action", "DescribeSubnets")

	for i, id := range ids {
		params.Set("SubnetId."+strconv.Itoa(i+1), id)
	}

	var out describeSubnetsResponse
	if err := r.p.api.call(ctx, params, &out); err != nil {
		return nil, fmt.Errorf("ec2: describe subnets: %w", err)
	}

	vpcs := make(map[string]string, len(ids))

	for _, s := range out.Subnets {
		if s.ID != "" && s.VPC != "" {
			vpcs[s.ID] = s.VPC
		}
	}

	for _, id := range ids {
		if _, ok := vpcs[id]; !ok {
			return nil, fmt.Errorf("%w: subnet %s", errShort, id)
		}
	}

	return vpcs, nil
}

// DNSSupport says whether vpc answers DNS (its enableDnsSupport): an answer naming another VPC,
// or a value neither true nor false, is an error, never an answer.
func (r Reader) DNSSupport(ctx context.Context, vpc string) (bool, error) {
	params := url.Values{}
	params.Set("Action", "DescribeVpcAttribute")
	params.Set("VpcId", vpc)
	params.Set("Attribute", "enableDnsSupport")

	var out describeVpcAttributeResponse
	if err := r.p.api.call(ctx, params, &out); err != nil {
		return false, fmt.Errorf("ec2: describe the DNS support of %s: %w", vpc, err)
	}

	if out.VPC != vpc {
		return false, fmt.Errorf("%w: vpc %s", errShort, vpc)
	}

	switch out.DNSSupport.Value {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("ec2: the DNS support of %s is answered %q", vpc, out.DNSSupport.Value)
	}
}

// Egress is each group's egress rules, every group answered.
func (r Reader) Egress(ctx context.Context, groups []string) (map[string][]EgressRule, error) {
	params := url.Values{}
	params.Set("Action", "DescribeSecurityGroups")

	for i, id := range groups {
		params.Set("GroupId."+strconv.Itoa(i+1), id)
	}

	var out describeSecurityGroupsResponse
	if err := r.p.api.call(ctx, params, &out); err != nil {
		return nil, fmt.Errorf("ec2: describe security groups: %w", err)
	}

	rules := make(map[string][]EgressRule, len(groups))

	for _, g := range out.Groups {
		if g.ID == "" {
			continue
		}

		got := make([]EgressRule, 0, len(g.Egress))

		for i := range g.Egress {
			e := &g.Egress[i]
			rule := EgressRule{Protocol: e.Protocol}

			// A PORT RANGE IS BOTH ENDS OR NEITHER, and each a number: anything else is an
			// answer billet cannot read, never a rule it can judge.
			switch {
			case e.FromPort == "" && e.ToPort == "":
			case e.FromPort != "" && e.ToPort != "":
				from, errFrom := strconv.Atoi(e.FromPort)
				to, errTo := strconv.Atoi(e.ToPort)

				if errFrom != nil || errTo != nil {
					return nil, fmt.Errorf("ec2: group %s's egress names ports %q to %q", g.ID, e.FromPort, e.ToPort)
				}

				rule.FromPort, rule.ToPort, rule.HasPorts = from, to, true
			default:
				return nil, fmt.Errorf("ec2: group %s's egress names one end of a port range", g.ID)
			}

			for _, x := range e.CIDRs {
				rule.CIDRs = append(rule.CIDRs, x.CIDR)
			}

			for _, x := range e.IPv6 {
				rule.IPv6CIDRs = append(rule.IPv6CIDRs, x.CIDR)
			}

			for _, x := range e.Groups {
				rule.Groups = append(rule.Groups, x.ID)
			}

			for _, x := range e.PrefixLists {
				rule.PrefixLists = append(rule.PrefixLists, x.ID)
			}

			got = append(got, rule)
		}

		rules[g.ID] = got
	}

	for _, id := range groups {
		if _, ok := rules[id]; !ok {
			return nil, fmt.Errorf("%w: security group %s", errShort, id)
		}
	}

	return rules, nil
}
