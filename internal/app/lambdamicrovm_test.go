package app

import (
	"log/slog"
	"os/user"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/lambdamicrovm"
)

func lambdaMicroVMNodeConfig(t *testing.T, account string) *config.Config {
	t.Helper()

	return &config.Config{Node: &config.NodeConfig{
		Name: "aws-mvm-1", Provider: config.ProviderLambdaMicroVM, StateDir: t.TempDir(),
		LambdaMicroVM: &config.LambdaMicroVMConfig{
			Region: "us-west-2", EgressConnector: "arn:aws:lambda:us-west-2:111122223333:network-connector:sessions",
			Gateway: config.LambdaMicroVMGateway{
				Address: "10.0.1.5:3128", ControlSocket: "/run/billet-gateway/control.sock", Account: account,
			},
		},
	}}
}

// A LAMBDA-MICROVM NODE'S PROVIDER IS BUILT AS THE CLI BUILDS IT, and its gateway's account is
// never root's.
func TestALambdaMicroVMNodesProviderIsBuiltAsTheCLIBuildsIt(t *testing.T) {
	t.Parallel()

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	if me.Uid == "0" {
		t.Skip("run unprivileged: the gateway's account here is the test's own, which root's is not")
	}

	p, err := NewProvider(lambdaMicroVMNodeConfig(t, me.Username), "deployment")
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	if _, ok := p.(*lambdamicrovm.Provider); !ok || p.Kind() != config.ProviderLambdaMicroVM {
		t.Fatalf("NewProvider built a %T, %s", p, p.Kind())
	}

	if _, ok := p.(providerKeeper); !ok {
		t.Error("the provider has no keeper for the node to run")
	}

	stop := runProviderKeeper(t.Context(), p)
	stop()

	// A NODE OF IT SAYS IT RUNS BROWSERS ONLY ONCE ITS GATEWAY ANSWERS, as the registration reads its
	// capability: with none answering, never browsers.
	if c := NodeWorkspaceCapability(t.Context(), p, slog.New(slog.DiscardHandler)); c != nil && c.Browsers {
		t.Errorf("a lambda-microvm node whose gateway answers nothing says it runs browsers: %+v", c)
	}

	if _, err := NewProvider(lambdaMicroVMNodeConfig(t, "root"), "deployment"); err == nil ||
		!strings.Contains(err.Error(), "no gateway's own") {
		t.Errorf("a gateway of root's account: %v, want refused", err)
	}
}
