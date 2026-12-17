package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"time"
)

// LambdaMicroVMMaxLifetime is the longest a Lambda MicroVM runs, its suspended time
// counted (AWS's service model and documentation, read 2026-12-08): a session on one
// lives at most this, with its start and save bounds.
const LambdaMicroVMMaxLifetime = 8 * time.Hour

// LambdaMicroVMConfig is node.lambda_microvm: where a lambda-microvm node runs its
// browser sessions (ADR-057).
type LambdaMicroVMConfig struct {
	// Region is the AWS region its MicroVMs run in, which every request is signed for.
	Region string `yaml:"region"`
	// EgressConnector is the deployment's egress network connector, its ARN: every run names
	// it, so a session reaches only the gateway (ADR-057).
	EgressConnector string `yaml:"egress_connector"`
	// Gateway is the deployment's browser gateway.
	Gateway LambdaMicroVMGateway `yaml:"gateway"`
	// Build is how its browser goldens are built, each a Lambda MicroVM image of its own.
	Build LambdaMicroVMBuild `yaml:"build"`
}

// LambdaMicroVMBuild is how a lambda-microvm node builds a browser golden: AWS's base image, the
// role Lambda builds with, the role the node assumes to create an image and nothing else (an image's build has
// Lambda's own egress, which the node's grant denies, measured 2026-12-12), the bucket its code
// artifacts are put in, and the linux/amd64 billet the image runs, which an arm64 host does not
// run itself.
type LambdaMicroVMBuild struct {
	BaseImage   string `yaml:"base_image"`
	Role        string `yaml:"role"`
	BuilderRole string `yaml:"builder_role"`
	Bucket      string `yaml:"artifact_bucket"`
	Billet      string `yaml:"billet"`
}

// LambdaMicroVMGateway is how a node reaches the deployment's browser gateway: the address
// sessions' forwarders reach it at, its control socket and the account it runs as, which the
// node holds the socket to (browsergateway.Control).
type LambdaMicroVMGateway struct {
	Address       string `yaml:"address"`
	ControlSocket string `yaml:"control_socket,omitempty"`
	Account       string `yaml:"account,omitempty"`
	// Control is the gateway's control channel on another host (#2200), in place of ControlSocket
	// and Account: reached over TLS 1.3, the gateway held to the identity it names, this node
	// presenting the key `billet node gateway-key` prints.
	Control *LambdaMicroVMGatewayControl `yaml:"control,omitempty"`
}

// LambdaMicroVMGatewayControl is a gateway's control channel on another host: its address, and the
// SHA-256 of its key's public key in lower-case hex, which `billet check` on the gateway's node
// shows and its log prints at every start.
type LambdaMicroVMGatewayControl struct {
	Address  string `yaml:"address"`
	Identity string `yaml:"identity"`
}

// IngressConnector is the managed connector a MicroVM's HTTPS endpoint is reached through, in
// region.
func IngressConnector(region string) string {
	return "arn:aws:lambda:" + region + ":aws:network-connector:aws-network-connector:HTTP_INGRESS"
}

// InternetEgressConnector is Lambda's managed connector to the internet, in region, which a run
// naming no egress connector of its own has (AWS's documentation, read 2026-12-05): a way around
// the gateway that no session's run names, and that a node's grant denies passing.
func InternetEgressConnector(region string) string {
	return "arn:aws:lambda:" + region + ":aws:network-connector:aws-network-connector:INTERNET_EGRESS"
}

// checkLambdaMicroVMBlock refuses what a run or the gateway's control channel could not use.
func checkLambdaMicroVMBlock(b *LambdaMicroVMConfig) []error {
	var errs []error

	if err := checkLambdaMicroVMRegion(b.Region); err != nil {
		errs = append(errs, err)
	}

	if c := b.EgressConnector; !strings.HasPrefix(c, "arn:aws:lambda:"+strings.TrimSpace(b.Region)+":") ||
		!strings.Contains(c, ":network-connector:") || strings.ContainsAny(c, " \t\r\n") {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.egress_connector %q is not a network connector's ARN "+
			"in node.lambda_microvm.region: every run names the deployment's own, so it reaches only the gateway", c))
	}

	if ap, err := netip.ParseAddrPort(b.Gateway.Address); err != nil || ap.Port() == 0 ||
		!ap.Addr().Unmap().IsGlobalUnicast() || ap.Addr().Zone() != "" {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.gateway.address %q is not a host's unicast IP address "+
			"and a port (never loopback, link-local or multicast), "+
			"which a session's forwarder dials by its literal", b.Gateway.Address))
	}

	if c := b.Gateway.Control; c != nil {
		// THE GATEWAY ON ANOTHER HOST (#2200): its socket and account are a local gateway's alone.
		if b.Gateway.ControlSocket != "" || b.Gateway.Account != "" {
			errs = append(errs, errors.New("node.lambda_microvm.gateway names both a control socket and a remote "+
				"control: a gateway is reached one way"))
		}

		ap, err := netip.ParseAddrPort(c.Address)
		if err != nil || ap.Port() == 0 || ap.Addr().Unmap().IsUnspecified() || ap.Addr().Unmap().IsMulticast() ||
			ap.Addr().Zone() != "" {
			errs = append(errs, fmt.Errorf("node.lambda_microvm.gateway.control.address %q is not an IP address "+
				"and a port", c.Address))
		} else if s, err := netip.ParseAddrPort(b.Gateway.Address); err == nil && s.Addr().Unmap() == ap.Addr().Unmap() &&
			s.Port() == ap.Port() {
			// THE SESSIONS' ADDRESS AND THE CONTROL CHANNEL'S ARE TWO: a grant naming the control
			// channel sends a session's forwarder to a listener that admits only nodes.
			errs = append(errs, errors.New("node.lambda_microvm.gateway.control.address is gateway.address itself: "+
				"sessions and the node reach the gateway apart"))
		}

		if d, err := hex.DecodeString(c.Identity); err != nil || len(d) != 32 || strings.ToLower(c.Identity) != c.Identity {
			// NEVER REPEATED IN AN ERROR: what was pasted in its place may be a key.
			errs = append(errs, errors.New("node.lambda_microvm.gateway.control.identity is not a SHA-256 in "+
				"lower-case hex, as the gateway's log prints it"))
		}
	} else {
		if s := b.Gateway.ControlSocket; s == "" || !filepath.IsAbs(s) || filepath.Clean(s) != s {
			errs = append(errs, fmt.Errorf("node.lambda_microvm.gateway.control_socket %q is not an absolute, clean path", s))
		}

		if a := b.Gateway.Account; a == "" || a == "root" || strings.ContainsAny(a, ":/ \t\r\n") {
			errs = append(errs, fmt.Errorf("node.lambda_microvm.gateway.account %q names no account of the gateway's "+
				"own: a node trusts its socket by it, so never root's", a))
		}
	}

	if c := b.Build; !strings.HasPrefix(c.BaseImage, "arn:aws") || !strings.Contains(c.BaseImage, ":microvm-image:") {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.build.base_image %q is not a MicroVM image's ARN", c.BaseImage))
	}

	if r := b.Build.Role; !strings.HasPrefix(r, "arn:aws") || !strings.Contains(r, ":role/") {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.build.role %q is not a role's ARN", r))
	}

	if r := b.Build.BuilderRole; !strings.HasPrefix(r, "arn:aws") || !strings.Contains(r, ":role/") ||
		strings.ContainsAny(r, " \t\r\n*?") {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.build.builder_role %q is not a role's ARN: an image is "+
			"created as it, never as the node", r))
	} else if r == b.Build.Role {
		errs = append(errs, errors.New("node.lambda_microvm.build.builder_role is the build role: the node "+
			"assumes the one and Lambda the other, two principals"))
	}

	if bk := b.Build.Bucket; bk == "" || strings.ContainsAny(bk, "/ \t\r\n") {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.build.artifact_bucket %q is not a bucket's name", bk))
	}

	if bl := b.Build.Billet; bl == "" || !filepath.IsAbs(bl) || filepath.Clean(bl) != bl {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.build.billet %q is not an absolute, clean path to the "+
			"linux/amd64 billet its images run", bl))
	}

	return errs
}

// validateLambdaMicroVM holds node.lambda_microvm to its provider: required when the
// node's provider is lambda-microvm, refused for every other, and the node's capacity
// declared, since there is no machine to detect it from.
func (c *Config) validateLambdaMicroVM() []error {
	if c.Node == nil || !c.Node.Provider.Valid() {
		return nil
	}

	if c.Node.Provider != ProviderLambdaMicroVM {
		if c.Node.LambdaMicroVM != nil {
			return []error{fmt.Errorf("node.lambda_microvm is set but this node's provider is %s, and only "+
				"lambda-microvm reads it", c.Node.Provider)}
		}

		return nil
	}

	var errs []error

	if c.Node.LambdaMicroVM == nil {
		errs = append(errs, errors.New("node.lambda_microvm is required when provider is lambda-microvm"))
	} else {
		errs = append(errs, checkLambdaMicroVMBlock(c.Node.LambdaMicroVM)...)
	}

	// WHAT IT MAY HOLD, BECAUSE THERE IS NOTHING TO MEASURE: its sessions run in a region,
	// and its share of the account's MicroVM memory quota is the operator's to say.
	if c.Node.MaxVCPU <= 0 {
		errs = append(errs, errors.New("node.max_vcpu is required when provider is lambda-microvm: its "+
			"sessions run in a region rather than on this host, so there is no machine to detect it from"))
	}

	if c.Node.MaxMemory <= 0 {
		errs = append(errs, errors.New("node.max_memory is required when provider is lambda-microvm: its "+
			"sessions run in a region rather than on this host, and it is this node's share of the "+
			"account's MicroVM memory quota"))
	}

	return errs
}

func checkLambdaMicroVMRegion(region string) error {
	region = strings.TrimSpace(region)

	if region == "" {
		return errors.New("node.lambda_microvm.region is required")
	}

	if !awsRegionRe.MatchString(region) {
		return fmt.Errorf("node.lambda_microvm.region %q does not look like an aws region (expected something "+
			"like us-west-2); it is signed into every request", region)
	}

	return nil
}
