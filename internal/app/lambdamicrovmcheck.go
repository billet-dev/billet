package app

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"net/netip"
	"strings"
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
	// Refusals is what the gateway proved it cannot reach from inside its own unit (ADR-057): the
	// metadata service, loopback, this host's own and public addresses, billet's state; and
	// RefusalsErr whether every one is held, anything open or could-not-tell failing it, as does a
	// gateway that cannot be asked or a public address that cannot be read. ByUnit counts the held
	// ones this host reaches from outside the unit, so the unit is what holds them, and Unreached
	// those nothing on this host reaches at all (an Elastic IP its own group drops, an IPv6 address
	// with no route), held, though not by the unit. PublicUnread says this host's public address was
	// not read, during maintenance, so is not among them.
	Refusals     []browsergateway.Refusal
	RefusalsErr  error
	ByUnit       int
	Unreached    int
	PublicUnread bool
	// Remote says the gateway is on another host (#2200): its pin and this node's admission proved by
	// its answer, its refusals proved against the public addresses its own file names, and none of
	// them dialled from here, whose reach says nothing of the gateway's host.
	Remote bool
	// RemoteUnasked says that gateway was not asked, during maintenance, which reaches nothing past
	// this host: its answer and its refusals not proved.
	RemoteUnasked bool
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
	return errors.Join(p.Billet, p.Gateway, p.RefusalsErr, p.Connector, p.Builder)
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

	switch c := b.Gateway.Control; {
	case c != nil:
		proof.Remote = true

		control, err := remoteGateway(cfg.Node.StateDir, c)
		if err != nil {
			proof.Gateway = err

			break
		}

		// NOT ASKED DURING MAINTENANCE, which asks nothing past this host, and so not proved.
		if !askAWS {
			proof.RemoteUnasked = true
			proof.Gateway = errors.New("not proved: a gateway on another host is not asked during maintenance")
			proof.RefusalsErr = proof.Gateway

			break
		}

		// THE PIN PROVED BY THE HANDSHAKE, ADMISSION BY THE ANSWER, AND ITS IDENTITY HELD TO THE PIN.
		if proof.Identity, err = control.Identity(ctx); errors.Is(err, browsergateway.ErrNotAdmitted) {
			proof.Gateway = fmt.Errorf("the gateway at %s does not admit this node's key: list `billet node "+
				"gateway-key`'s digest under nodes in its file and reload it: %w", c.Address, err)

			break
		} else if err != nil {
			proof.Gateway = fmt.Errorf("the gateway does not answer at %s: %w", c.Address, err)

			break
		}

		proveRemoteGatewayRefusals(ctx, control, &proof)
	default:
		uid, err := gatewayUID(b.Gateway.Account)
		if err != nil {
			proof.Gateway = err

			break
		}

		control := browsergateway.NewControl(b.Gateway.ControlSocket, uid)

		if proof.Identity, err = control.Identity(ctx); errors.Is(err, browsergateway.ErrAccountNotAdmitted) {
			// THE CHECK ASKS AS WHOEVER RAN IT, and the gateway admits the node's account alone.
			proof.Gateway = fmt.Errorf("the gateway on %s does not admit the account this check runs as: run "+
				"billet check as the account the node runs as (root for the packaged unit): %w",
				b.Gateway.ControlSocket, err)

			break
		} else if err != nil {
			proof.Gateway = fmt.Errorf("the gateway does not answer on %s: %w", b.Gateway.ControlSocket, err)

			break
		}

		proveGatewayRefusals(ctx, control, askAWS, &proof)
	}

	if proof.Gateway != nil && proof.RefusalsErr == nil {
		proof.RefusalsErr = errors.New("not proved: the gateway's own check failed first")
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

// proveGatewayRefusals asks the gateway to prove, from inside its own unit, what it cannot reach,
// this host's public address among it, which the gateway cannot see on its own interfaces and the
// check reads from the instance's metadata service, and judges every answer held. A public address
// that cannot be read is could-not-tell, never none to prove; one the metadata service says there
// is none of is none, and one not read during maintenance is said unread. The same targets are
// dialled from here, outside the unit, as the control: a target the gateway does not reach but
// this host does is held by the unit, and one nothing here reaches is held though not by it.
func proveGatewayRefusals(ctx context.Context, control *browsergateway.Control, readPublic bool,
	proof *LambdaMicroVMProof,
) {
	var (
		public    []netip.Addr
		publicErr error
	)

	switch {
	case !readPublic:
		proof.PublicUnread = true
	default:
		if addr, found, err := awscreds.InstancePublicIPv4(ctx, ""); err != nil {
			publicErr = fmt.Errorf("could not tell this host's public address: %w", err)
		} else if found {
			public = []netip.Addr{addr}
		}
	}

	refusals, err := control.Refusals(ctx, public)
	if err != nil {
		// AN OLDER GATEWAY, not yet restarted on this billet, refuses an operation it does not know.
		proof.RefusalsErr = errors.Join(publicErr, fmt.Errorf("the gateway did not prove its refusals (one "+
			"older than this billet refuses to): %w", err))

		return
	}

	proof.Refusals = refusals

	// THE CONTROL, FROM OUTSIDE THE UNIT, of the same targets the gateway made.
	here := map[string]string{}
	own, ownErr := hostAddresses()
	if ownErr != nil {
		publicErr = errors.Join(publicErr, fmt.Errorf("could not tell this host's own addresses: %w", ownErr))
	}

	for _, r := range browsergateway.ProveRefusals(ctx, gatewayRefusalTargets(own, public), 2*time.Second) {
		here[r.What] = r.Verdict
	}

	var open []string

	for _, r := range refusals {
		switch {
		case !r.Held():
			open = append(open, r.What+" "+r.Verdict)
		case here[r.What] == browsergateway.RefusalOpen:
			proof.ByUnit++
		default:
			proof.Unreached++
		}
	}

	if len(open) > 0 {
		proof.RefusalsErr = errors.Join(publicErr, fmt.Errorf("the gateway is not held from %s%s", strings.Join(open, ", "),
			hostAddressRemedy(refusals)))

		return
	}

	proof.RefusalsErr = publicErr
}

// proveRemoteGatewayRefusals asks a gateway on another host to prove, from inside its own unit,
// what it cannot reach, against the public addresses its own file names, and judges every answer
// held. A gateway whose file names no public address has not proved its own unreached, so is not
// proved.
func proveRemoteGatewayRefusals(ctx context.Context, control *browsergateway.RemoteControl, proof *LambdaMicroVMProof) {
	refusals, err := control.Refusals(ctx)
	if err != nil {
		proof.RefusalsErr = fmt.Errorf("the gateway did not prove its refusals: %w", err)

		return
	}

	proof.Refusals = refusals

	var (
		open        []string
		public, own bool
	)

	for _, r := range refusals {
		public = public || strings.HasPrefix(r.What, gatewayPublicRefusal)
		own = own || strings.HasPrefix(r.What, gatewayOwnAddressRefusal)

		if !r.Held() {
			open = append(open, r.What+" "+r.Verdict)
		}
	}

	// EVERY FIXED TARGET ANSWERED, a gateway of this billet proving each: an answer leaving one out is
	// not proved, whatever it holds.
	answered := map[string]bool{}
	for _, r := range refusals {
		answered[r.What] = true
	}

	var missing []string

	fixed := gatewayRefusalTargets(nil, nil)
	for _, d := range fixed.Dials {
		if !answered[d.What] {
			missing = append(missing, d.What)
		}
	}

	for _, p := range fixed.Paths {
		if !answered["billet's "+p] {
			missing = append(missing, "billet's "+p)
		}
	}

	switch {
	case len(open) > 0:
		proof.RefusalsErr = fmt.Errorf("the gateway is not held from %s%s", strings.Join(open, ", "),
			hostAddressRemedy(refusals))
	case len(missing) > 0:
		proof.RefusalsErr = fmt.Errorf("the gateway did not prove %s", strings.Join(missing, ", "))
	case !own:
		// A GATEWAY AT AN ADDRESS OF ITS HOST'S holds at least one: none proved is none read.
		proof.RefusalsErr = errors.New("the gateway proved none of its host's own addresses unreached")
	case !public:
		proof.RefusalsErr = errors.New("the gateway's file names no public_addresses, so it has not proved its own " +
			"public address unreached")
	}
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

// hostAddressRemedy is what a refusals check that found one of its gateway host's own or public
// addresses answered open adds (#2286): only the gateway's unit's IPAddressDeny holds those, never
// its file's deny, and the packaged unit cannot name them. Nothing for any other refusal, nor for
// one that could not be told, which no drop-in mends.
func hostAddressRemedy(refusals []browsergateway.Refusal) string {
	for _, r := range refusals {
		if r.Verdict == browsergateway.RefusalOpen &&
			(strings.HasPrefix(r.What, gatewayOwnAddressRefusal) || strings.HasPrefix(r.What, gatewayPublicRefusal)) {
			return ": deny the gateway's unit its host's addresses with a drop-in on that host, `IPAddressDeny=` " +
				"naming every address of its interfaces (each IPv4 /32, each IPv6 /128) and its Elastic IP " +
				"(docs/deploying/browser-gateway.md); the host role renders it from billet_gateway_host_addresses, " +
				"and gateway.yaml's deny does not reach it"
		}
	}

	return ""
}
