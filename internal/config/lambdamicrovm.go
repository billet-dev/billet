package config

import (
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
	// MaxDuration is every run's maximum, at most LambdaMicroVMMaxLifetime; absent, that.
	MaxDuration string `yaml:"max_duration,omitempty"`
}

// LambdaMicroVMGateway is how a node reaches the deployment's browser gateway: the address
// sessions' forwarders reach it at, its control socket and the account it runs as, which the
// node holds the socket to (browsergateway.Control).
type LambdaMicroVMGateway struct {
	Address       string `yaml:"address"`
	ControlSocket string `yaml:"control_socket"`
	Account       string `yaml:"account"`
}

// RunMaxDuration is every run's maximum: max_duration, or Lambda's eight hours.
func (c *LambdaMicroVMConfig) RunMaxDuration() (time.Duration, error) {
	if c.MaxDuration == "" {
		return LambdaMicroVMMaxLifetime, nil
	}

	d, err := time.ParseDuration(c.MaxDuration)
	if err != nil || d < time.Minute || d > LambdaMicroVMMaxLifetime {
		return 0, fmt.Errorf("node.lambda_microvm.max_duration %q is not a duration from a minute to %s",
			c.MaxDuration, LambdaMicroVMMaxLifetime)
	}

	return d, nil
}

// IngressConnector is the managed connector a MicroVM's HTTPS endpoint is reached through, in
// region.
func IngressConnector(region string) string {
	return "arn:aws:lambda:" + region + ":aws:network-connector:aws-network-connector:HTTP_INGRESS"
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

	if ap, err := netip.ParseAddrPort(b.Gateway.Address); err != nil || ap.Port() == 0 || !ap.Addr().IsValid() ||
		ap.Addr().IsUnspecified() {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.gateway.address %q is not an IP address and a port, "+
			"which a session's forwarder dials by its literal", b.Gateway.Address))
	}

	if s := b.Gateway.ControlSocket; s == "" || !filepath.IsAbs(s) || filepath.Clean(s) != s {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.gateway.control_socket %q is not an absolute, clean path", s))
	}

	if a := b.Gateway.Account; a == "" || a == "root" || strings.ContainsAny(a, ":/ \t\r\n") {
		errs = append(errs, fmt.Errorf("node.lambda_microvm.gateway.account %q names no account of the gateway's "+
			"own: a node trusts its socket by it, so never root's", a))
	}

	if _, err := b.RunMaxDuration(); err != nil {
		errs = append(errs, err)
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

// lambdaMicroVMUnavailable refuses a configuration naming lambda-microvm until its
// sessions can run (#1031): until then a node of it would register and serve nothing.
func lambdaMicroVMUnavailable(where string) error {
	return fmt.Errorf("%s: provider %q is not yet available: its sessions' proof of a fork and their "+
		"egress through the deployment's gateway are still being built (#1031)", where, ProviderLambdaMicroVM)
}
