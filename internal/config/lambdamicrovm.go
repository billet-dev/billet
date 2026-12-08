package config

import (
	"errors"
	"fmt"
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
	} else if err := checkLambdaMicroVMRegion(c.Node.LambdaMicroVM.Region); err != nil {
		errs = append(errs, err)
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
