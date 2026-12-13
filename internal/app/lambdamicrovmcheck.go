package app

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/awssts"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/ec2"
	"github.com/billet-dev/billet/internal/provider/lambdamicrovm"
	"github.com/billet-dev/billet/internal/regularfile"
)

// LambdaMicroVMProof is what `billet check` proves of a lambda-microvm node before it serves a
// session, each part its own answer, nil where proved.
type LambdaMicroVMProof struct {
	// Billet is whether build.billet is a linux/amd64 executable, which every golden's image runs.
	Billet error
	// Gateway is whether the gateway answers its identity on its control socket, held to its
	// account, as a node asks it before every session; Identity is what it answered.
	Gateway  error
	Identity [32]byte
	// Connector is the provider's own proof of the deployment's egress connector, and Version the
	// version it proved.
	Connector error
	Version   string
	// Builder is whether the node's credential assumes the image builder, which creates every
	// golden's image; nothing is created.
	Builder error
	// Asked says whether AWS was asked: a maintenance probe asks it nothing, and Connector and
	// Builder are then unknown.
	Asked bool
}

// Err is every part that was not proved, joined.
func (p LambdaMicroVMProof) Err() error {
	return errors.Join(p.Billet, p.Gateway, p.Connector, p.Builder)
}

// ProveLambdaMicroVMNode proves cfg's lambda-microvm node as `billet check` reports it: what its
// provider proves before a session, read with the node's own credential and touching nothing of
// its state, and what its golden's build needs. AWS is asked only when askAWS.
func ProveLambdaMicroVMNode(ctx context.Context, cfg *config.Config, deployment string, askAWS bool) (
	LambdaMicroVMProof, error,
) {
	if cfg == nil || cfg.Node == nil || cfg.Node.LambdaMicroVM == nil {
		return LambdaMicroVMProof{}, errors.New("billet: no node.lambda_microvm to prove")
	}

	b := cfg.Node.LambdaMicroVM

	addr, err := netip.ParseAddrPort(b.Gateway.Address)
	if err != nil {
		return LambdaMicroVMProof{}, fmt.Errorf("billet: node.lambda_microvm.gateway.address: %w", err)
	}

	proof := LambdaMicroVMProof{Billet: proveAMD64Billet(b.Build.Billet), Asked: askAWS}

	if uid, err := gatewayUID(b.Gateway.Account); err != nil {
		proof.Gateway = err
	} else if proof.Identity, err = browsergateway.NewControl(b.Gateway.ControlSocket, uid).Identity(ctx); err != nil {
		proof.Gateway = fmt.Errorf("the gateway does not answer on %s: %w", b.Gateway.ControlSocket, err)
	}

	if !askAWS {
		return proof, nil
	}

	network, err := ec2.NewReader(deployment, b.Region, "", ec2.WithCredentials(awscreds.Default()))
	if err != nil {
		proof.Connector = fmt.Errorf("billet: node.lambda_microvm.region: %w", err)
	} else {
		proof.Version, proof.Connector = lambdamicrovm.ConnectorProof{
			Lambda: awsmicrovm.New(b.Region, "", awscreds.Default(), nil), Network: network,
			Egress: []string{b.EgressConnector}, Gateway: addr,
		}.Prove(ctx)
	}

	// THE BUILDER ASSUMED, AND NOTHING ELSE: a credential is all a create needs of the node.
	builder, err := awssts.New(b.Region, "", awscreds.Default(), nil).Role(b.Build.BuilderRole, "billet-check",
		15*time.Minute)
	if err == nil {
		_, err = builder.Credentials(ctx)
	}

	if err != nil {
		proof.Builder = fmt.Errorf("the node's credential does not assume %s: %w", b.Build.BuilderRole, err)
	}

	return proof, nil
}

// proveAMD64Billet proves the billet at path is a linux/amd64 executable: an image is x86_64
// whatever the node's own machine is, and nothing installs that billet for a node on another.
// Its headers alone are read, never the whole binary.
func proveAMD64Billet(path string) error {
	file, _, err := regularfile.Open(path, regularfile.Options{})
	if err != nil {
		return fmt.Errorf("node.lambda_microvm.build.billet: %w", err)
	}

	defer func() { _ = file.Close() }()

	f, err := elf.NewFile(file)
	if err != nil {
		return fmt.Errorf("node.lambda_microvm.build.billet %s is no executable: %w", path, err)
	}

	switch {
	case f.Class != elf.ELFCLASS64 || f.Machine != elf.EM_X86_64 ||
		(f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX):
		return fmt.Errorf("node.lambda_microvm.build.billet %s is for %s, not linux/amd64, which every image runs",
			path, f.Machine)
	case f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN:
		return fmt.Errorf("node.lambda_microvm.build.billet %s is no executable (%s)", path, f.Type)
	}

	return nil
}
