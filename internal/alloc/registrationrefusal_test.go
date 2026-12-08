package alloc

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A REGISTRATION BILLET REFUSES FOR WHAT IT SAYS IS A CONTRADICTION, NEVER AN OUTAGE (#1727): the
// same node, configuration and binary say it again on every attempt, so each such refusal is
// ErrRegistrationContradicts, which the plane answers ErrRefused and which stops the node, rather
// than an error the node retries for ever as a ledger that could not record it. A ledger that
// could not write is the outage, and stays unwrapped.
func TestARegistrationRefusedForWhatItSaysContradictsIt(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)})

	ec2 := testRegistration("ec2", config.ProviderEC2)
	codebuild := testRegistration("codebuild", config.ProviderCodeBuild)

	for name, c := range map[string]struct {
		base config.ProviderKind
		set  func(*NodeRegistration)
	}{
		"no name":                      {config.ProviderDocker, func(r *NodeRegistration) { r.Name = "" }},
		"no provider":                  {config.ProviderDocker, func(r *NodeRegistration) { r.Provider = "" }},
		"a provider billet lacks":      {config.ProviderDocker, func(r *NodeRegistration) { r.Provider = "potato" }},
		"no cores":                     {config.ProviderDocker, func(r *NodeRegistration) { r.VCPU = 0 }},
		"no memory":                    {config.ProviderDocker, func(r *NodeRegistration) { r.Memory = 0 }},
		"a wire tuple no build has":    {config.ProviderDocker, func(r *NodeRegistration) { r.WireMin, r.WireVersion, r.WireMax = 9, 5, 7 }},
		"a host backend buying shapes": {config.ProviderDocker, func(r *NodeRegistration) { r.EC2Shapes = ec2.EC2Shapes }},
		"a microVM node buying shapes": {config.ProviderLambdaMicroVM, func(r *NodeRegistration) { r.EC2Shapes = ec2.EC2Shapes }},
		"a buyer's refused catalogue": {config.ProviderEC2, func(r *NodeRegistration) {
			r.EC2Shapes = append([]config.EC2InstanceType(nil), ec2.EC2Shapes...)
			r.EC2Shapes[0].VCPU = 0
		}},
		"a fleet from another backend":       {config.ProviderDocker, func(r *NodeRegistration) { r.CodeBuildFleet = "fleet-1" }},
		"a registration path elsewhere":      {config.ProviderDocker, func(r *NodeRegistration) { r.CodeBuildJITPath, r.CodeBuildRegion = "/billet/jit", "us-east-1" }},
		"a registration path with no region": {config.ProviderCodeBuild, func(r *NodeRegistration) { r.CodeBuildJITPath = "/billet/jit" }},
		"an architecture billet lacks":       {config.ProviderDocker, func(r *NodeRegistration) { r.Architectures = []config.Arch{"sparc"} }},
	} {
		reg := testRegistration("refused", c.base)
		if c.base == config.ProviderCodeBuild {
			reg = codebuild
			reg.Name = "refused"
		}

		c.set(&reg)

		if _, err := a.RegisterNode(t.Context(), reg); !errors.Is(err, ErrRegistrationContradicts) {
			t.Errorf("%s: RegisterNode = %v, want ErrRegistrationContradicts", name, err)
		}
	}

	// THE SAME REGISTRATION, WHOLE, IS RECORDED, so each refusal above is its one change's.
	if _, err := a.RegisterNode(t.Context(), testRegistration("whole", config.ProviderDocker)); err != nil {
		t.Fatalf("a whole registration: %v", err)
	}

	// A LEDGER THAT CANNOT WRITE IS AN OUTAGE, never a contradiction: the same registration
	// succeeds once it answers.
	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := a.RegisterNode(t.Context(), testRegistration("whole", config.ProviderDocker)); err == nil ||
		errors.Is(err, ErrRegistrationContradicts) {
		t.Errorf("a registration the ledger could not record = %v, want an error that is no contradiction", err)
	}
}
