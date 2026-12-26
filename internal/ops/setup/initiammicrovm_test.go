package setup

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awspolicy"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

const mvmDeployment = "0123456789abcdef0123456789abcdef"

func microVMIAMConfig(t *testing.T) *config.Config {
	t.Helper()

	return &config.Config{Node: &config.NodeConfig{
		Name: "aws-mvm-1", Provider: config.ProviderLambdaMicroVM, StateDir: t.TempDir(),
		LambdaMicroVM: &config.LambdaMicroVMConfig{
			Region: "us-west-2", EgressConnector: "arn:aws:lambda:us-west-2:111122223333:network-connector:sessions",
			Gateway: config.LambdaMicroVMGateway{
				Address: "10.0.1.5:3128", ControlSocket: "/run/billet-gateway/control.sock", Account: "billet-gateway",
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

func runMicroVMIAM(t *testing.T, f lambdaMicroVMIAMFlags) (awspolicy.Policy, string, error) {
	t.Helper()

	var out, errs bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &errs, Stdin: strings.NewReader(""), Getenv: os.Getenv}

	err := printLambdaMicroVMIAM(env, microVMIAMConfig(t), f)
	if err != nil {
		return awspolicy.Policy{}, errs.String(), err
	}

	var p awspolicy.Policy
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatalf("the policy printed is not one: %v\n%s", err, out.String())
	}

	return p, errs.String(), nil
}

// THE NODE'S GRANT IS BUILT FROM ITS CONFIG: its account, its deployment as the owner every
// MicroVM action asks, its egress connector, its build role and its bucket; and stderr says whose.
func TestInitIAMPrintsALambdaMicroVMNodesGrantFromItsConfig(t *testing.T) {
	t.Parallel()

	p, stderr, err := runMicroVMIAM(t, lambdaMicroVMIAMFlags{account: "111122223333", deployment: mvmDeployment})
	if err != nil {
		t.Fatal(err)
	}

	body, err := p.JSON()
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`"arn:aws:lambda:us-west-2:111122223333:microvm-image:billet-*"`,
		`"aws:ResourceTag/sh.billet.owner": "` + mvmDeployment + `"`,
		`"arn:aws:lambda:us-west-2:111122223333:network-connector:sessions"`,
		`"arn:aws:iam::111122223333:role/billet-image-builder"`,
		`"arn:aws:s3:::billet-artifacts/billet-microvm-images/` + mvmDeployment + `/billet-*"`,
		`"arn:aws:logs:us-west-2:111122223333:log-group:/aws/lambda-microvms/billet-*"`,
	} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("the node's grant does not name %s:\n%s", want, body)
		}
	}

	if !strings.Contains(stderr, "`billet node` assumes") {
		t.Errorf("stderr does not say whose the grant is: %q", stderr)
	}
}

// THE NODE'S GRANT CREATES NO IMAGE AND PASSES NO BUILD ROLE: it assumes the image builder for both.
func TestInitIAMsNodeGrantLeavesTheCreateToTheImageBuilder(t *testing.T) {
	t.Parallel()

	p, _, err := runMicroVMIAM(t, lambdaMicroVMIAMFlags{account: "111122223333", deployment: mvmDeployment})
	if err != nil {
		t.Fatal(err)
	}

	for _, st := range p.Statement {
		for _, a := range st.Action {
			if st.Effect == "Allow" && (a == "lambda:CreateMicrovmImage" || a == "lambda:TagResource" ||
				a == "iam:PassRole") {
				t.Errorf("the node's grant holds %s in %s", a, st.Sid)
			}
		}
	}
}

// THE IMAGE BUILDER'S GRANT IS PRINTED FROM THE CONFIG'S BUILD ROLE AND THE DEPLOYMENT, and says
// whose it is.
func TestInitIAMPrintsALambdaMicroVMImageBuildersGrant(t *testing.T) {
	t.Parallel()

	p, stderr, err := runMicroVMIAM(t, lambdaMicroVMIAMFlags{builder: true, deployment: mvmDeployment})
	if err != nil {
		t.Fatal(err)
	}

	body, err := p.JSON()
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		`"lambda:CreateMicrovmImage"`, `"aws:RequestTag/sh.billet.owner": "` + mvmDeployment + `"`,
		`"arn:aws:iam::111122223333:role/billet-build"`,
		`"arn:aws:lambda:us-west-2:aws:network-connector:aws-network-connector:INTERNET_EGRESS"`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("the image builder's grant does not name %s:\n%s", want, body)
		}
	}

	// NO SESSION: nothing allowed runs, reads, reaches or ends a MicroVM, and each is denied.
	denied := false

	for _, st := range p.Statement {
		for _, a := range st.Action {
			isSession := a == "lambda:RunMicrovm" || a == "lambda:TerminateMicrovm" || a == "lambda:GetMicrovm" ||
				a == "lambda:CreateMicrovmAuthToken"
			if isSession && st.Effect == "Allow" {
				t.Errorf("the image builder's grant allows %s in %s", a, st.Sid)
			}

			if a == "lambda:RunMicrovm" && st.Effect == "Deny" {
				denied = true
			}
		}
	}

	if !denied {
		t.Errorf("the image builder's grant does not deny a run whatever else it holds:\n%s", body)
	}

	if !strings.Contains(stderr, "build.builder_role") {
		t.Errorf("stderr does not say whose the grant is: %q", stderr)
	}
}

// THE BUILD ROLE'S GRANT IS ITS BUCKET'S READ AND ITS IMAGES' LOGS, and says it is the build role's.
func TestInitIAMPrintsALambdaMicroVMBuildRolesGrant(t *testing.T) {
	t.Parallel()

	p, stderr, err := runMicroVMIAM(t, lambdaMicroVMIAMFlags{build: true, account: "123456789012", deployment: testDeployID})
	if err != nil {
		t.Fatal(err)
	}

	if len(p.Statement) != 2 || p.Statement[1].Sid != "BilletMicroVMBuildLog" || p.Statement[0].Sid != "BilletMicroVMBuildArtifacts" ||
		p.Statement[0].Resource[0] != "arn:aws:s3:::billet-artifacts/billet-microvm-images/"+testDeployID+"/billet-*" {
		t.Errorf("the build role's grant is %+v", p.Statement)
	}

	body, err := p.JSON()
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`"aws:ResourceTag/sh.billet.owner": "` + testDeployID + `"`,
		`"arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*"`} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("the build role's grant does not name %s:\n%s", want, body)
		}
	}

	if !strings.Contains(stderr, "node.lambda_microvm.build.role") {
		t.Errorf("stderr does not say whose the grant is: %q", stderr)
	}
}

// WHAT THE PRINTER REFUSES, each by the clause that names it.
func TestInitIAMRefusesWhatALambdaMicroVMGrantDoesNotTake(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		f     lambdaMicroVMIAMFlags
		claim string
	}{
		{"another principal's flag", lambdaMicroVMIAMFlags{account: "111122223333", deployment: mvmDeployment,
			ec2OrCodeBuildFlags: true}, "no flag of an ec2 node's"},
		{"no account", lambdaMicroVMIAMFlags{deployment: mvmDeployment}, "needs --account"},
		{"a short account", lambdaMicroVMIAMFlags{account: "1111", deployment: mvmDeployment}, "12-digit"},
		{"no deployment", lambdaMicroVMIAMFlags{account: "111122223333"}, "could not determine this deployment"},
		{"a build role with no deployment", lambdaMicroVMIAMFlags{build: true, account: "111122223333"},
			"could not determine this deployment"},
		{"a build role with no account", lambdaMicroVMIAMFlags{build: true, deployment: mvmDeployment},
			"--build-role needs --account"},
		{"both roles", lambdaMicroVMIAMFlags{build: true, builder: true}, "two principals"},
		{"an image builder with an account", lambdaMicroVMIAMFlags{builder: true, account: "111122223333",
			deployment: mvmDeployment}, "names no account"},
		{"an image builder with no deployment", lambdaMicroVMIAMFlags{builder: true},
			"could not determine this deployment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if _, _, err := runMicroVMIAM(t, tc.f); err == nil || !strings.Contains(err.Error(), tc.claim) {
				t.Errorf("printLambdaMicroVMIAM: %v, want a refusal naming %q", err, tc.claim)
			}
		})
	}
}

// ACCOUNT-WIDE, THE OWNER IS THE TAG'S PRESENCE.
func TestInitIAMPrintsALambdaMicroVMGrantAccountWide(t *testing.T) {
	t.Parallel()

	p, _, err := runMicroVMIAM(t, lambdaMicroVMIAMFlags{account: "111122223333", accountWide: true})
	if err != nil {
		t.Fatal(err)
	}

	body, err := p.JSON()
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(body, []byte(`"aws:ResourceTag/sh.billet.owner": "false"`)) {
		t.Errorf("the account-wide grant does not ask the owner tag's presence:\n%s", body)
	}
}

// --image-builder-role IS A LAMBDA-MICROVM NODE'S ALONE: another node's config refuses it rather
// than print another principal's grant under its name.
func TestInitIAMRefusesTheImageBuilderForAnotherNode(t *testing.T) {
	t.Parallel()

	if err := Init(t.Context(), processEnv(), []string{"iam", "--config", metalNodeConfig(t, ""), "--deployment",
		mvmDeployment, "--image-builder-role"}); err == nil {
		t.Error("--image-builder-role on a Firecracker node's config printed a grant")
	}

	// A NODE OF ANOTHER PROVIDER IS TOLD WHICH FLAG IS ITS OWN NOT, before anything else.
	path := filepath.Join(t.TempDir(), "billet.yaml")
	body := "node:\n  server_addr: 127.0.0.1:7717\n  provider: docker\n  state_dir: " + t.TempDir() + "\n"

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	err := Init(t.Context(), processEnv(), []string{"iam", "--config", path, "--image-builder-role"})
	if err == nil || !strings.Contains(err.Error(), "--image-builder-role") {
		t.Errorf("--image-builder-role on a docker node's config: %v, want it refused by name", err)
	}
}
