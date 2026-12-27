package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os/user"
	"slices"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awslogs"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/awssts"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/httptransport"
	"github.com/billet-dev/billet/internal/imageaccept"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/ec2"
	"github.com/billet-dev/billet/internal/provider/lambdamicrovm"
	"github.com/billet-dev/billet/internal/regularfile"
)

// newLambdaMicroVM is a lambda-microvm node's provider: Lambda in its region with the node's own
// credential, the deployment's gateway over its control socket, held to the gateway's account
// (looked up by name, the account the package makes), and the bridge over the endpoint's TLS.
func newLambdaMicroVM(cfg *config.Config, deployment string, account func(context.Context) (string, error)) (
	provider.Provider, error,
) {
	b := cfg.Node.LambdaMicroVM
	if b == nil {
		return nil, errors.New("billet: node.lambda_microvm is missing; the provider is lambda-microvm")
	}

	addr, err := netip.ParseAddrPort(b.Gateway.Address)
	if err != nil {
		return nil, fmt.Errorf("billet: node.lambda_microvm.gateway.address: %w", err)
	}

	gateway, err := lambdaGateway(cfg.Node.StateDir, b.Gateway)
	if err != nil {
		return nil, err
	}

	// THE CODE ARTIFACTS' BUCKET, through the one S3 put billet has: the no-delete hop the deployment
	// archive goes through, under a prefix of the images' own.
	artifacts, err := archivestore.NewS3(config.BackupS3Config{Bucket: b.Build.Bucket, Region: b.Region,
		Prefix: "billet-microvm-images"}, awscreds.Default())
	if err != nil {
		return nil, fmt.Errorf("billet: node.lambda_microvm.build.artifact_bucket: %w", err)
	}

	// AN IMAGE IS CREATED AS THE BUILDER ROLE, assumed by the node's own credential: an image's build
	// has Lambda's own egress, which the node's grant denies (measured 2026-12-12).
	builder, err := awssts.New(b.Region, "", awscreds.Default(), nil).Role(b.Build.BuilderRole, "billet-image-builder",
		time.Hour)
	if err != nil {
		return nil, fmt.Errorf("billet: node.lambda_microvm.build.builder_role: %w", err)
	}

	// THE CONNECTOR'S NETWORK, read from EC2 with the node's own credential for its proof (ADR-057).
	network, err := ec2.NewReader(deployment, b.Region, "", ec2.WithCredentials(awscreds.Default()))
	if err != nil {
		return nil, fmt.Errorf("billet: node.lambda_microvm.region: %w", err)
	}

	return lambdamicrovm.New(lambdamicrovm.Config{
		StateDir: cfg.Node.StateDir, Region: b.Region, Ingress: []string{config.IngressConnector(b.Region)},
		Network: network,
		// LAMBDA'S WHOLE EIGHT HOURS, which the allocator places a session to (fitsBackendLife).
		Egress: []string{b.EgressConnector}, MaxDuration: config.LambdaMicroVMMaxLifetime, GatewayAddress: addr,
		Lambda:  awsmicrovm.New(b.Region, "", awscreds.Default(), nil),
		Gateway: gateway,
		// NO TIMEOUT ON THE CLIENT: a bridge connection lives as long as its session; its dial
		// is bounded by its context, and its hello by the bridge's own wait.
		Dial:    lambdamicrovm.BridgeDialer(&http.Client{Transport: httptransport.Shared()}),
		Account: account,
		Log:     slog.Default(),
		Build: &lambdamicrovm.BuildConfig{
			Deployment: deployment, BaseImage: b.Build.BaseImage, BuildRole: b.Build.Role, Bucket: b.Build.Bucket,
			Creator: awsmicrovm.New(b.Region, "", builder, nil),
			Put:     artifactPut(artifacts.Put),
			Get:     artifacts.Get,
			Logs:    awslogs.New(b.Region, awscreds.Default()),
			// READ AT EACH BUILD, so a billet the operator replaced is the one the next image runs:
			// a regular file, bounded, never a FIFO or a device.
			Billet: func() ([]byte, error) {
				return regularfile.ReadFile(b.Build.Billet, maxImageBillet, regularfile.Options{})
			},
			ChromeAccepted: func() bool { return chromeAccepted(cfg, deployment) },
		},
	})
}

// artifactPut is the bucket's no-clobber put in the backend's words: a key already written is
// lambdamicrovm.ErrArtifactExists, which a build reads back rather than fails on.
func artifactPut(put func(context.Context, string, []byte) error) func(context.Context, string, []byte) error {
	return func(ctx context.Context, key string, body []byte) error {
		err := put(ctx, key, body)
		if errors.Is(err, archivestore.ErrObjectExists) {
			return fmt.Errorf("%w: %w", lambdamicrovm.ErrArtifactExists, err)
		}

		return err
	}
}

// stsAccount answers the account the node's credentials act in, as STS says.
func stsAccount(region string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		id, err := awssts.New(region, "", awscreds.Default(), nil).Whoami(ctx)

		return id.Account, err
	}
}

// maxImageBillet bounds the billet an image's artifact carries, several times the binary's size.
const maxImageBillet = 512 << 20

// chromeAccepted says whether google-chrome is accepted for this node: by its own images.accept,
// or by its control plane's, as its registration recorded it for this deployment (#584).
func chromeAccepted(cfg *config.Config, deployment string) bool {
	if cfg.Images != nil && slices.Contains(cfg.Images.Accept, string(config.ComponentGoogleChrome)) {
		return true
	}

	rec, ok, err := imageaccept.Read(cfg.Node.StateDir)
	if err != nil {
		// REFUSED, AND SAID: a record that cannot be read accepts nothing.
		slog.Default().Warn("could not read the image acceptance this node's control plane recorded; "+
			"no browser golden is built until it reads", "error", err)

		return false
	}

	return ok && rec.Accepts(deployment, string(config.ComponentGoogleChrome))
}

// gatewayUID is account's uid, which must not be root's.
func gatewayUID(account string) (int, error) {
	u, err := user.Lookup(account)
	if err != nil {
		return 0, fmt.Errorf("billet: node.lambda_microvm.gateway.account %q: %w", account, err)
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil || uid <= 0 {
		return 0, fmt.Errorf("billet: node.lambda_microvm.gateway.account %q is uid %s, which is no gateway's own",
			account, u.Uid)
	}

	return uid, nil
}

// providerKeeper is a provider with a loop of its own that holds something outside the node to
// what it runs: lambdamicrovm's, which holds the gateway to its sessions.
type providerKeeper interface {
	Keep(ctx context.Context, every time.Duration)
}

// runProviderKeeper runs p's keeper until its stop, which waits for it; a provider with none is
// nothing to run.
func runProviderKeeper(ctx context.Context, p provider.Provider) func() {
	k, ok := p.(providerKeeper)
	if !ok {
		return func() {}
	}

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)
		k.Keep(ctx, lambdamicrovm.KeepEvery())
	}()

	return func() {
		cancel()
		<-done
	}
}

// lambdaGateway is the node's end of its gateway's control channel: its socket, held to the
// gateway's account, or, for a gateway on another host (#2200), TLS to it, held to the key the
// node pins, presenting the node's own.
func lambdaGateway(stateDir string, g config.LambdaMicroVMGateway) (lambdamicrovm.Gateway, error) {
	if g.Control != nil {
		rc, err := remoteGateway(stateDir, g.Control)
		if err != nil {
			return nil, err
		}

		return rc, nil
	}

	uid, err := gatewayUID(g.Account)
	if err != nil {
		return nil, err
	}

	return browsergateway.NewControl(g.ControlSocket, uid), nil
}
