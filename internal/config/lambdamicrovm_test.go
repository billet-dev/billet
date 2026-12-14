package config

import (
	"slices"
	"strings"
	"testing"
)

// lambdaMicroVMNode is a lambda-microvm node, complete.
const lambdaMicroVMNode = `node:
  name: aws-mvm-1
  server_addr: 127.0.0.1:7717
  provider: lambda-microvm
  state_dir: /var/lib/billet/node
  max_vcpu: 16
  max_memory: 32GiB
  lambda_microvm:
    region: us-west-2
    egress_connector: arn:aws:lambda:us-west-2:111122223333:network-connector:sessions
    gateway:
      address: 10.0.1.5:3128
      control_socket: /run/billet-gateway/control.sock
      account: billet-gateway
    build:
      base_image: arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1
      role: arn:aws:iam::111122223333:role/billet-build
      builder_role: arn:aws:iam::111122223333:role/billet-image-builder
      artifact_bucket: billet-artifacts
      billet: /usr/lib/billet/linux-amd64/billet
`

func lambdaMicroVMConfig(t *testing.T, old, replacement string) string {
	t.Helper()

	body := strings.Replace(validConfig, firecrackerNode, lambdaMicroVMNode, 1)
	if !strings.Contains(body, "provider: lambda-microvm") {
		t.Fatal("the node block in validConfig has changed, so these cases patch nothing")
	}

	if old == "" {
		return body
	}

	patched := strings.Replace(body, old, replacement, 1)
	if patched == body {
		t.Fatalf("substituting %q changed nothing; the fixture has drifted", old)
	}

	return patched
}

// A WHOLE LAMBDA-MICROVM NODE LOADS, its sessions measured end to end against AWS (#1031,
// 2026-12-13): a node of it serves an application's browser sessions, and its section alone is
// held to its block's rules, never refused for its kind.
func TestAWholeLambdaMicroVMNodeLoads(t *testing.T) {
	t.Parallel()

	c, err := Load(writeConfig(t, lambdaMicroVMConfig(t, "", "")))
	if err != nil {
		t.Fatalf("a whole lambda-microvm node: %v", err)
	}

	if c.Node == nil || c.Node.Provider != ProviderLambdaMicroVM || c.Node.LambdaMicroVM == nil {
		t.Fatalf("the node loaded as %+v", c.Node)
	}

	if err := c.ValidateNodeSection(); err != nil {
		t.Errorf("the node section alone: %v", err)
	}
}

// ITS BLOCK IS ITS OWN, AND ITS CAPACITY IS DECLARED: required with the provider, refused
// without it, and held to a region and to the numbers there is no machine to detect.
func TestALambdaMicroVMNodesBlockIsHeldToItsRules(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, old, replacement, want string
	}{
		{"no block", "  lambda_microvm:\n    region: us-west-2\n    egress_connector: arn:aws:lambda:us-west-2:111122223333:network-connector:sessions\n    gateway:\n      address: 10.0.1.5:3128\n      control_socket: /run/billet-gateway/control.sock\n      account: billet-gateway\n    build:\n      base_image: arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1\n      role: arn:aws:iam::111122223333:role/billet-build\n      builder_role: arn:aws:iam::111122223333:role/billet-image-builder\n      artifact_bucket: billet-artifacts\n      billet: /usr/lib/billet/linux-amd64/billet\n", "", "node.lambda_microvm is required"},
		{"no region", "    region: us-west-2\n", "    region: \"\"\n", "node.lambda_microvm.region is required"},
		{"a region misspelled", "region: us-west-2", "region: uswest2", "does not look like an aws region"},
		{"no vcpu", "  max_vcpu: 16\n", "", "node.max_vcpu is required when provider is lambda-microvm"},
		{"no memory", "  max_memory: 32GiB\n", "", "node.max_memory is required when provider is lambda-microvm"},
	} {
		_, err := Load(writeConfig(t, lambdaMicroVMConfig(t, tc.old, tc.replacement)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}

	onFirecracker := strings.Replace(validConfig, firecrackerNode, firecrackerNode+"  lambda_microvm:\n    region: us-west-2\n", 1)

	_, err := Load(writeConfig(t, onFirecracker))
	if err == nil || !strings.Contains(err.Error(), "node.lambda_microvm is set but this node's provider is firecracker") {
		t.Errorf("the block on a firecracker node answered %v", err)
	}

	if _, err := Load(writeConfig(t, validConfig)); err != nil {
		t.Errorf("the fixture without the block answered %v", err)
	}
}

// NO TIER NAMES IT, since it runs no job, and a node policy may.
func TestNoTierOrNodePolicyNamesALambdaMicroVM(t *testing.T) {
	t.Parallel()

	tierErrs := Tier{Label: "browsers", Provider: ProviderLambdaMicroVM, VCPU: 1, Memory: GiB}.ProviderErrors("tiers[0]")
	if !slices.ContainsFunc(tierErrs, func(err error) bool {
		return strings.Contains(err.Error(), `provider "lambda-microvm" runs an application's browser sessions and no job`)
	}) {
		t.Errorf("a tier naming lambda-microvm answered %v", tierErrs)
	}

	if errs := (Tier{Label: "small", Provider: ProviderFirecracker, VCPU: 1, Memory: GiB}).ProviderErrors("tiers[0]"); slices.ContainsFunc(errs,
		func(err error) bool { return strings.Contains(err.Error(), "no tier may name it") }) {
		t.Errorf("a firecracker tier was refused as naming a backend that runs no job: %v", errs)
	}

	c := Config{Nodes: []NodePolicy{{Name: "aws-mvm-1", Provider: ProviderLambdaMicroVM}}}
	if errs := append(c.validateNoTestOnlyBackend(), c.validateNodes()...); len(errs) != 0 {
		t.Errorf("a node policy naming lambda-microvm answered %v", errs)
	}

	// THE TEST-ONLY BACKEND IS STILL REFUSED THERE, so the judgement above is not one that refuses nothing.
	sim := Config{Nodes: []NodePolicy{{Name: "sim-1", Provider: ProviderSimulated}}}
	if errs := sim.validateNoTestOnlyBackend(); len(errs) == 0 {
		t.Error("a node policy naming the simulated backend was admitted")
	}
}

// WHAT EACH KIND ANSWERS: a lambda-microvm runs no job, buys no shape, runs nothing on its
// host, and holds workspace computes; a dev-docker runs no job and holds workspace computes on its
// host; the backends that buy shapes are still ec2 and codebuild
// alone, which the cost queries list (TestTheRemoteProviderListMatchesTheQueries).
func TestEachProviderKindsAnswers(t *testing.T) {
	t.Parallel()

	type answers struct{ onHost, jobs, shapes, workspaces bool }

	want := map[ProviderKind]answers{
		ProviderFirecracker:   {onHost: true, jobs: true, workspaces: true},
		ProviderTart:          {onHost: true, jobs: true, workspaces: true},
		ProviderDocker:        {onHost: true, jobs: true, workspaces: true},
		ProviderSimulated:     {onHost: true, jobs: true, workspaces: true},
		ProviderEC2:           {jobs: true, shapes: true},
		ProviderCodeBuild:     {jobs: true, shapes: true},
		ProviderLambdaMicroVM: {workspaces: true},
		ProviderDevDocker:     {onHost: true, workspaces: true},
	}

	if len(want) != len(allProviders) {
		t.Fatalf("this table holds %d kinds and billet has %d", len(want), len(allProviders))
	}

	for _, p := range allProviders {
		got := answers{p.RunsOnHost(), p.RunsJobs(), p.BuysShapes(), p.HoldsWorkspaceComputes()}
		if got != want[p] {
			t.Errorf("%s answers %+v, want %+v", p, got, want[p])
		}
	}

	if got := RemoteProviders(); !slices.Equal(got, []ProviderKind{ProviderEC2, ProviderCodeBuild}) {
		t.Errorf("RemoteProviders() = %v", got)
	}

	// AN UNKNOWN KIND RUNS JOBS AND BUYS SHAPES: the direction that charges a lease the shape.
	if unknown := ProviderKind("future"); !unknown.RunsJobs() || !unknown.BuysShapes() || unknown.HoldsWorkspaceComputes() {
		t.Errorf("an unknown kind answers jobs=%t shapes=%t workspaces=%t", unknown.RunsJobs(), unknown.BuysShapes(),
			unknown.HoldsWorkspaceComputes())
	}
}

// A LAMBDA-MICROVM NODE'S BLOCK IS HELD TO WHAT A RUN AND THE GATEWAY'S CONTROL CHANNEL USE: each
// field refused by name, and only for its own fault.
func TestALambdaMicroVMNodesBlockIsHeldToWhatItsRunsUse(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ old, replacement, want string }{
		"an egress connector of another region": {"lambda:us-west-2:111122223333:network-connector", "lambda:us-east-1:111122223333:network-connector", "egress_connector"},
		"no egress connector":                   {"    egress_connector: arn:aws:lambda:us-west-2:111122223333:network-connector:sessions\n", "", "egress_connector"},
		"a gateway by its name":                 {"address: 10.0.1.5:3128", "address: gateway.internal:3128", "gateway.address"},
		"a gateway on every address":            {"address: 10.0.1.5:3128", "address: 0.0.0.0:3128", "gateway.address"},
		"a relative socket":                     {"control_socket: /run/billet-gateway/control.sock", "control_socket: run/control.sock", "control_socket"},
		"root's account":                        {"account: billet-gateway", "account: root", "gateway.account"},
		"a relative billet":                     {"billet: /usr/lib/billet/linux-amd64/billet", "billet: billet", "build.billet"},
		"a role by its name":                    {"role: arn:aws:iam::111122223333:role/billet-build", "role: billet-build", "build.role"},
		"a builder role by its name": {"builder_role: arn:aws:iam::111122223333:role/billet-image-builder",
			"builder_role: billet-image-builder", "build.builder_role"},
		"no builder role": {"      builder_role: arn:aws:iam::111122223333:role/billet-image-builder\n", "",
			"build.builder_role"},
		"the build role as the builder": {"builder_role: arn:aws:iam::111122223333:role/billet-image-builder",
			"builder_role: arn:aws:iam::111122223333:role/billet-build", "two principals"},
		"a gateway on loopback":             {"address: 10.0.1.5:3128", "address: 127.0.0.1:3128", "gateway.address"},
		"a gateway on a link-local address": {"address: 10.0.1.5:3128", "address: 169.254.1.1:3128", "gateway.address"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse("billet.yaml", []byte(lambdaMicroVMConfig(t, c.old, c.replacement)))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v, want refused naming %s", name, err, c.want)
			}
		})
	}
}
