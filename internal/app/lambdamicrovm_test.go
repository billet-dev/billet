package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/user"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/awssts"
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
			Build: config.LambdaMicroVMBuild{
				BaseImage: "arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1",
				Role:      "arn:aws:iam::111122223333:role/billet-build", Bucket: "billet-artifacts",
				BuilderRole: "arn:aws:iam::111122223333:role/billet-image-builder",
				Billet:      "/usr/lib/billet/linux-amd64/billet",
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

	// A NODE OF IT BUILDS BROWSER GOLDENS THROUGH ITS ACCOUNT'S AND REGION'S STORE, AND SAYS IT RUNS
	// BROWSERS ONLY ONCE ITS GATEWAY ANSWERS, as the registration reads its capability; one that cannot
	// tell its account says nothing.
	cfg := lambdaMicroVMNodeConfig(t, me.Username)

	known, err := newLambdaMicroVM(cfg, "deployment", func(context.Context) (string, error) { return "111122223333", nil })
	if err != nil {
		t.Fatal(err)
	}

	c := NodeWorkspaceCapability(t.Context(), known, slog.New(slog.DiscardHandler))
	if c == nil || !c.Builds || c.Store != "lambda-microvm:111122223333:us-west-2" || c.Browsers || c.Runs {
		t.Errorf("a lambda-microvm node whose gateway answers nothing says %+v, want it builds through its "+
			"account's and region's store and runs nothing", c)
	}

	unknown, err := newLambdaMicroVM(cfg, "deployment", func(context.Context) (string, error) {
		return "", errors.New("no credentials")
	})
	if err != nil {
		t.Fatal(err)
	}

	if c := NodeWorkspaceCapability(t.Context(), unknown, slog.New(slog.DiscardHandler)); c != nil {
		t.Errorf("a node that cannot tell its account says %+v", c)
	}

	if _, err := NewProvider(lambdaMicroVMNodeConfig(t, "root"), "deployment"); err == nil ||
		!strings.Contains(err.Error(), "no gateway's own") {
		t.Errorf("a gateway of root's account: %v, want refused", err)
	}
}

// A KEY THE BUCKET ALREADY HOLDS REACHES THE BACKEND AS ITS OWN WORD, which a build reads back; any
// other refusal stays what it was.
func TestAnOccupiedArtifactKeyIsTheBackendsWord(t *testing.T) {
	t.Parallel()

	occupied := artifactPut(func(context.Context, string, []byte) error {
		return fmt.Errorf("%w: key", archivestore.ErrObjectExists)
	})
	if err := occupied(t.Context(), "key", nil); !errors.Is(err, lambdamicrovm.ErrArtifactExists) {
		t.Errorf("an occupied key answered %v, want the backend's ErrArtifactExists", err)
	}

	refused := artifactPut(func(context.Context, string, []byte) error { return errors.New("access denied") })
	if err := refused(t.Context(), "key", nil); err == nil || errors.Is(err, lambdamicrovm.ErrArtifactExists) {
		t.Errorf("a refusal answered %v, want itself", err)
	}
}

// A NODE'S IMAGES ARE CREATED AS ITS BUILDER ROLE, assembled as the CLI assembles it: the build's
// creator signs with the builder role's assumed credential, never the node's own.
func TestALambdaMicroVMNodesImagesAreCreatedAsItsBuilderRole(t *testing.T) {
	t.Parallel()

	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	if me.Uid == "0" {
		t.Skip("run unprivileged: the gateway's account here is the test's own, which root's is not")
	}

	cfg := lambdaMicroVMNodeConfig(t, me.Username)

	p, err := NewProvider(cfg, "deployment")
	if err != nil {
		t.Fatal(err)
	}

	lp, ok := p.(*lambdamicrovm.Provider)
	if !ok {
		t.Fatalf("the provider is %T", p)
	}

	client, ok := lp.Creator().(*awsmicrovm.Client)
	if !ok {
		t.Fatalf("the build's creator is %T, want a Lambda client", lp.Creator())
	}

	role, ok := client.Source().(*awssts.Role)
	if !ok || role.ARN() != cfg.Node.LambdaMicroVM.Build.BuilderRole {
		t.Errorf("the build's creator signs as %v, want the builder role %s", client.Source(),
			cfg.Node.LambdaMicroVM.Build.BuilderRole)
	}
}
