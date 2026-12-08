package alloc

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A REGISTRATION BILLET REFUSES FOR WHAT IT SAYS IS A CONTRADICTION, NEVER AN OUTAGE (#1727): the
// same node, configuration and binary say it again on every attempt, so each such refusal is
// ErrRegistrationContradicts, which the plane answers ErrRefused and which stops the node, rather
// than an error the node retries for ever as a ledger that could not record it. Each case changes
// one field of a base the ledger records whole, and is held to its own refusal's words, so none
// passes on another check's. A ledger that could not write is the outage, and stays unwrapped.
func TestARegistrationRefusedForWhatItSaysContradictsIt(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)})

	shapes := testRegistration("ec2", config.ProviderEC2).EC2Shapes

	base := func(kind config.ProviderKind) NodeRegistration {
		reg := testRegistration("refused-"+string(kind), kind)
		if kind == config.ProviderCodeBuild {
			reg.EC2Shapes = append([]config.EC2InstanceType(nil), shapes...)
			reg.CodeBuildJITPath, reg.CodeBuildRegion = "/billet/jit", "us-east-1"
		}

		return reg
	}

	// EACH BASE IS RECORDED WHOLE, under a name of its own, so each refusal below is its one
	// change's.
	for _, kind := range []config.ProviderKind{config.ProviderDocker, config.ProviderEC2, config.ProviderCodeBuild,
		config.ProviderLambdaMicroVM} {
		reg := base(kind)
		reg.Name = "whole-" + string(kind)

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("a whole %s registration: %v", kind, err)
		}
	}

	for name, c := range map[string]struct {
		base config.ProviderKind
		set  func(*NodeRegistration)
		says string
	}{
		"no name":                 {config.ProviderDocker, func(r *NodeRegistration) { r.Name = "" }, "must have a name"},
		"no provider":             {config.ProviderDocker, func(r *NodeRegistration) { r.Provider = "" }, "registered no provider"},
		"a provider billet lacks": {config.ProviderDocker, func(r *NodeRegistration) { r.Provider = "potato" }, "upgrade this control plane first"},
		"no cores":                {config.ProviderDocker, func(r *NodeRegistration) { r.VCPU = 0 }, "offers no cores"},
		"no memory":               {config.ProviderDocker, func(r *NodeRegistration) { r.Memory = 0 }, "offers none"},
		"a wire tuple no build has": {config.ProviderDocker, func(r *NodeRegistration) {
			r.WireMin, r.WireVersion, r.WireMax = 9, 5, 7
		}, "cannot all be true of one build"},
		"a host backend buying shapes": {config.ProviderDocker, func(r *NodeRegistration) { r.EC2Shapes = shapes },
			"runs work on the host itself"},
		"a microVM node buying shapes": {config.ProviderLambdaMicroVM, func(r *NodeRegistration) { r.EC2Shapes = shapes },
			"runs no job and so buys no shape"},
		"a buyer's refused catalogue": {config.ProviderEC2, func(r *NodeRegistration) {
			r.EC2Shapes = append([]config.EC2InstanceType(nil), shapes...)
			r.EC2Shapes[0].VCPU = 0
		}, "vcpu must be more than zero"},
		"a fleet from another backend": {config.ProviderDocker, func(r *NodeRegistration) { r.CodeBuildFleet = "fleet-1" },
			"only a codebuild node draws on one"},
		"a registration path elsewhere": {config.ProviderDocker, func(r *NodeRegistration) {
			r.CodeBuildJITPath, r.CodeBuildRegion = "/billet/jit", "us-east-1"
		}, "only a codebuild node stages registrations"},
		"a path with no region": {config.ProviderCodeBuild, func(r *NodeRegistration) { r.CodeBuildRegion = "" },
			"the two travel together"},
		"a region with no path": {config.ProviderCodeBuild, func(r *NodeRegistration) { r.CodeBuildJITPath = "" },
			"the two travel together"},
		"a path that is not one": {config.ProviderCodeBuild, func(r *NodeRegistration) { r.CodeBuildJITPath = "billet/jit" },
			"must be an absolute Parameter Store path"},
		"a region that is not one": {config.ProviderCodeBuild, func(r *NodeRegistration) { r.CodeBuildRegion = "Mars" },
			"registration region"},
		"an architecture billet lacks": {config.ProviderDocker, func(r *NodeRegistration) {
			r.Architectures = []config.Arch{"sparc"}
		}, "is not one billet builds images for"},
	} {
		reg := base(c.base)
		c.set(&reg)

		_, err := a.RegisterNode(t.Context(), reg)
		if !errors.Is(err, ErrRegistrationContradicts) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: RegisterNode = %v, want ErrRegistrationContradicts saying %q", name, err, c.says)
		}
	}

	// A LEDGER THAT CANNOT WRITE IS AN OUTAGE, never a contradiction: nothing the node said is
	// wrong.
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := a.RegisterNode(t.Context(), base(config.ProviderDocker)); err == nil ||
		errors.Is(err, ErrRegistrationContradicts) {
		t.Errorf("a registration the ledger could not record = %v, want an error that is no contradiction", err)
	}
}
