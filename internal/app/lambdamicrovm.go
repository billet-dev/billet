package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os/user"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/browsergateway"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/lambdamicrovm"
)

// newLambdaMicroVM is a lambda-microvm node's provider: Lambda in its region with the node's own
// credential, the deployment's gateway over its control socket, held to the gateway's account
// (looked up by name, the account the package makes), and the bridge over the endpoint's TLS.
func newLambdaMicroVM(cfg *config.Config) (provider.Provider, error) {
	b := cfg.Node.LambdaMicroVM
	if b == nil {
		return nil, errors.New("billet: node.lambda_microvm is missing; the provider is lambda-microvm")
	}

	addr, err := netip.ParseAddrPort(b.Gateway.Address)
	if err != nil {
		return nil, fmt.Errorf("billet: node.lambda_microvm.gateway.address: %w", err)
	}

	uid, err := gatewayUID(b.Gateway.Account)
	if err != nil {
		return nil, err
	}

	return lambdamicrovm.New(lambdamicrovm.Config{
		StateDir: cfg.Node.StateDir, Region: b.Region, Ingress: []string{config.IngressConnector(b.Region)},
		// LAMBDA'S WHOLE EIGHT HOURS, which the allocator places a session to (fitsBackendLife).
		Egress: []string{b.EgressConnector}, MaxDuration: config.LambdaMicroVMMaxLifetime, GatewayAddress: addr,
		Lambda:  awsmicrovm.New(b.Region, "", awscreds.Default(), nil),
		Gateway: browsergateway.NewControl(b.Gateway.ControlSocket, uid),
		// NO TIMEOUT ON THE CLIENT: a bridge connection lives as long as its session; its dial
		// is bounded by its context, and its hello by the bridge's own wait.
		Dial: lambdamicrovm.BridgeDialer(&http.Client{}),
		Log:  slog.Default(),
	})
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
