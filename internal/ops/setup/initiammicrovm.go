package setup

import (
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/awspolicy"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// lambdaMicroVMIAMFlags are the flags a lambda-microvm node's grant reads, and whether any flag
// of another principal's was given.
type lambdaMicroVMIAMFlags struct {
	account, deployment         string
	accountWide, build, builder bool
	ec2OrCodeBuildFlags         bool
}

// printLambdaMicroVMIAM renders one of a lambda-microvm deployment's three roles (ADR-057).
//
// The NODE role is what `billet node` runs as: it runs, reads, reaches and ends MicroVMs of its
// deployment's own golden images, passes Lambda's ingress connector and the deployment's egress
// connector alone, assumes the image builder to create a golden's image, deletes its goldens'
// images, and keeps those images' log groups; its every MicroVM action is held to its images' owner tag, so the deployment's identity
// scopes it as an ec2 node's is.
//
// The BUILD role (--build-role) is what Lambda builds a golden's image AS, node.lambda_microvm.
// build.role: it reads the code artifacts, and writes its log to a group its node made and tagged as
// the deployment's (#2459).
//
// The IMAGE BUILDER (--image-builder-role) is what the node assumes to create a golden's image,
// node.lambda_microvm.build.builder_role: it may pass Lambda's own INTERNET_EGRESS connector an
// image's build has, which the node's grant denies, and it runs nothing.
//
// THE ACCOUNT IS A FLAG, as a codebuild node's is: an image's ARN names it and no config does.
func printLambdaMicroVMIAM(env cli.Env, cfg *config.Config, f lambdaMicroVMIAMFlags) error {
	if f.ec2OrCodeBuildFlags {
		return errors.New("a lambda-microvm node's grant takes --account, --build-role, --image-builder-role, " +
			"--deployment and " +
			"--account-wide, and no flag of an ec2 node's, an AMI builder's, a codebuild node's or a control plane's")
	}

	m := cfg.Node.LambdaMicroVM
	if m == nil {
		return errors.New("`billet init iam` needs node.lambda_microvm for a lambda-microvm node")
	}

	in := awspolicy.Inputs{Region: m.Region, NoCompute: true}

	if f.build && f.builder {
		return errors.New("--build-role and --image-builder-role name two principals: pass one")
	}

	switch {
	case f.builder:
		if f.account != "" {
			return errors.New("--image-builder-role prints the image builder's grant, which names no account; " +
				"it takes --deployment or --account-wide")
		}

		owner, err := resolveDeploymentOwner(cfg, f.deployment, f.accountWide)
		if err != nil {
			return err
		}

		in.Owner = owner
		in.LambdaMicroVMImageBuilder = &awspolicy.LambdaMicroVMImageBuilder{BuildRole: m.Build.Role}
	case f.build:
		if f.account == "" {
			return errors.New("--build-role needs --account: the build role writes its images' log groups, which " +
				"are addressed by ARN.\n\n  billet init iam --build-role --account " +
				"$(aws sts get-caller-identity --query Account --output text)")
		}

		owner, err := resolveDeploymentOwner(cfg, f.deployment, f.accountWide)
		if err != nil {
			return err
		}

		in.Owner = owner
		in.LambdaMicroVMBuildRole = &awspolicy.LambdaMicroVMBuildRole{Account: f.account, Bucket: m.Build.Bucket}
	default:
		if f.account == "" {
			return errors.New("`billet init iam` needs --account for a lambda-microvm node: its images are " +
				"addressed by ARN and node.lambda_microvm carries no account id.\n\n  billet init iam --account " +
				"$(aws sts get-caller-identity --query Account --output text)")
		}

		owner, err := resolveDeploymentOwner(cfg, f.deployment, f.accountWide)
		if err != nil {
			return err
		}

		in.Owner = owner
		in.LambdaMicroVM = &awspolicy.LambdaMicroVM{
			Account: f.account, EgressConnector: m.EgressConnector,
			Build: &awspolicy.LambdaMicroVMBuild{BuilderRole: m.Build.BuilderRole, Bucket: m.Build.Bucket},
		}
	}

	policy, err := in.Build()
	if err != nil {
		return err
	}

	body, err := policy.JSON()
	if err != nil {
		return fmt.Errorf("render the policy: %w", err)
	}

	fmt.Fprintln(env.Stdout, string(body))

	switch {
	case f.builder:
		fmt.Fprintln(env.Stderr, "\n# Attach this to node.lambda_microvm.build.builder_role, which the node assumes "+
			"to create a golden's image;\n# its trust policy names the node's role by its ARN alone, never the "+
			"account's root:\n# anything in the account allowed sts:AssumeRole on * could then pass INTERNET_EGRESS.")
	case f.build:
		fmt.Fprintln(env.Stderr, "\n# Attach this to node.lambda_microvm.build.role, which Lambda builds a "+
			"golden's image AS;\n# its trust policy names lambda.amazonaws.com alone.")
	default:
		fmt.Fprintln(env.Stderr, "\n# Attach this to the role the machine running `billet node` assumes.\n"+
			"# --build-role and --image-builder-role print the build role's and the image builder's, two "+
			"principals more.")
	}

	return nil
}
