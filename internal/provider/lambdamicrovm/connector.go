package lambdamicrovm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/provider/ec2"
)

// Network is what the node reads of the deployment's egress connector's network from EC2;
// ec2.Reader is one.
type Network interface {
	SubnetVPCs(ctx context.Context, ids []string) (map[string]string, error)
	DNSSupport(ctx context.Context, vpc string) (bool, error)
	Egress(ctx context.Context, groups []string) (map[string][]ec2.EgressRule, error)
}

// ErrConnectorRefused is a connector whose network would let a session past the gateway, or that
// cannot carry one: a proof that it may not be run, never could-not-tell.
var ErrConnectorRefused = errors.New("lambdamicrovm: the egress connector is refused")

// ConnectorReader reads a connector's version; awsmicrovm.Client is one.
type ConnectorReader interface {
	GetConnector(ctx context.Context, arn string) (awsmicrovm.Connector, error)
}

// ConnectorProof is what proving the deployment's egress connector reads: the connector Lambda
// answers, the network EC2 answers for it, and the gateway a session's forwarder dials. The
// provider proves with its own before every run, and `billet check` with a node's configuration's,
// reading what the provider reads and holding nothing of a run's.
type ConnectorProof struct {
	Lambda  ConnectorReader
	Network Network
	// Egress is the deployment's egress connectors, by their unqualified ARNs: exactly one.
	Egress  []string
	Gateway netip.AddrPort
}

// connectorProof is the provider's own.
func (p *Provider) connectorProof() ConnectorProof {
	return ConnectorProof{Lambda: p.cfg.Lambda, Network: p.cfg.Network, Egress: p.cfg.Egress, Gateway: p.cfg.GatewayAddress}
}

// proveConnector is the provider's proof of its egress connector (ConnectorProof.Prove).
func (p *Provider) proveConnector(ctx context.Context) (string, error) {
	return p.connectorProof().Prove(ctx)
}

// proveVersion is the provider's proof of one version of its egress connector.
func (p *Provider) proveVersion(ctx context.Context, versionARN string) error {
	return p.connectorProof().ProveVersion(ctx, versionARN)
}

// Prove proves the deployment's egress connector before a session's run is recorded (ADR-057), and
// answers the qualified ARN of the version it proved, which the run names, since an unqualified
// one follows the connector's latest version: the latest version is learned, then that version is
// read and judged (ProveVersion). A read that fails is could-not-tell and refuses the run as well,
// never answered as a proof.
func (c ConnectorProof) Prove(ctx context.Context) (string, error) {
	if len(c.Egress) != 1 {
		return "", fmt.Errorf("%w: a run names exactly one egress connector, and %d are configured",
			ErrConnectorRefused, len(c.Egress))
	}

	latest, err := c.Lambda.GetConnector(ctx, c.Egress[0])
	if err != nil {
		return "", fmt.Errorf("lambdamicrovm: read the egress connector: %w", err)
	}

	if err := c.ProveVersion(ctx, latest.VersionARN); err != nil {
		return "", err
	}

	return latest.VersionARN, nil
}

// ProveVersion proves one version of the egress connector, by its qualified ARN, as a run naming
// it would find it now: ACTIVE, its interfaces in one VPC, that VPC's DNS support off (a security
// group does not govern the VPC's resolver, measured), and its groups together letting out nothing
// but TCP to the gateway's own address and port, a /32 (or a /128), never another group or a
// prefix list. A version's DNS and its groups' rules are not the version's own, so it is proved
// again before each run that names it is sent. Every subnet and group the version names is held
// to an answer for it.
func (c ConnectorProof) ProveVersion(ctx context.Context, versionARN string) error {
	v, err := c.Lambda.GetConnector(ctx, versionARN)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: read the egress connector's version: %w", err)
	}

	if v.VersionARN != versionARN {
		return fmt.Errorf("lambdamicrovm: the egress connector's read answered %s, not %s", v.VersionARN, versionARN)
	}

	// A VERSION NOT ACTIVE CANNOT CARRY A RUN NOW, which refuses it as surely as an open group.
	if v.State != awsmicrovm.ConnectorActive {
		return fmt.Errorf("%w: it is %s, not %s", ErrConnectorRefused, v.State, awsmicrovm.ConnectorActive)
	}

	vpcs, err := c.Network.SubnetVPCs(ctx, v.Subnets)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: read the egress connector's subnets: %w", err)
	}

	var vpc string

	for _, id := range v.Subnets {
		in := vpcs[id]

		switch {
		case in == "":
			return fmt.Errorf("lambdamicrovm: the egress connector's subnet %s was answered no VPC", id)
		case vpc == "":
			vpc = in
		case in != vpc:
			return fmt.Errorf("%w: its subnets are in more than one VPC", ErrConnectorRefused)
		}
	}

	dns, err := c.Network.DNSSupport(ctx, vpc)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: read the egress connector's VPC: %w", err)
	}

	if dns {
		return fmt.Errorf("%w: its VPC %s answers DNS, a way out no security group governs", ErrConnectorRefused, vpc)
	}

	rules, err := c.Network.Egress(ctx, v.Groups)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: read the egress connector's security groups: %w", err)
	}

	for _, id := range v.Groups {
		if _, ok := rules[id]; !ok {
			return fmt.Errorf("lambdamicrovm: the egress connector's security group %s was not answered", id)
		}
	}

	return judgeEgress(rules, c.Gateway)
}

// judgeEgress refuses groups whose egress, taken together, reaches anything but gateway by TCP, or
// that reach nothing at all.
func judgeEgress(rules map[string][]ec2.EgressRule, gateway netip.AddrPort) error {
	addr := gateway.Addr().Unmap()
	want := netip.PrefixFrom(addr, addr.BitLen()).String()
	port := int(gateway.Port())

	reaches := false

	for _, group := range slices.Sorted(maps.Keys(rules)) {
		for i := range rules[group] {
			r := &rules[group][i]

			refuse := func(why string) error {
				return fmt.Errorf("%w: security group %s lets out %s", ErrConnectorRefused, group, why)
			}

			switch {
			case r.Protocol != "tcp" && r.Protocol != "6":
				return refuse("protocol " + strconv.Quote(r.Protocol) + ", not TCP alone")
			case !r.HasPorts || r.FromPort != port || r.ToPort != port:
				return refuse("ports other than the gateway's " + strconv.Itoa(port))
			case len(r.Groups) != 0:
				return refuse("to another group, which names no address of its own")
			case len(r.PrefixLists) != 0:
				return refuse("to a prefix list")
			}

			for _, cidr := range slices.Concat(r.CIDRs, r.IPv6CIDRs) {
				if cidr != want {
					return refuse("to " + cidr + ", not the gateway's " + want)
				}

				reaches = true
			}
		}
	}

	if !reaches {
		return fmt.Errorf("%w: its security groups let out nothing to the gateway at %s", ErrConnectorRefused, gateway)
	}

	return nil
}
