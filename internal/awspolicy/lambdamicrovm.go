package awspolicy

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/awslogs"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/ec2"
	"github.com/billet-dev/billet/internal/provider/lambdamicrovm"
)

// LambdaMicroVM is a lambda-microvm node's grant (ADR-057): running, reading, reaching and ending
// MicroVMs of its deployment's golden images, and passing only Lambda's ingress connector and the
// deployment's own egress connector to a run. Its shape follows AWS's Service Authorization
// Reference for Lambda (read 2026-12-12): a MicroVM's every action is authorized on the image it
// runs from, under that image's tags, so the owner tag every golden's image is created with is what
// holds a run, a token and a terminate to this deployment's MicroVMs. What the reference says is not
// measured here; the backend's real test runs under this grant.
type LambdaMicroVM struct {
	// Account is the 12-digit account the images live in, which no config names.
	Account string
	// EgressConnector is node.lambda_microvm.egress_connector.
	EgressConnector string
	// Build, when set, adds what a golden's build asks.
	Build *LambdaMicroVMBuild
}

// LambdaMicroVMBuild is what a lambda-microvm node's golden build asks beside its runs: assuming
// the builder role, which alone creates an image, the delete of an image carrying the deployment's
// owner tag, and its code artifact's put and read back.
type LambdaMicroVMBuild struct {
	// BuilderRole is node.lambda_microvm.build.builder_role.
	BuilderRole string
	// Bucket is node.lambda_microvm.build.artifact_bucket.
	Bucket string
}

// LambdaMicroVMImageBuilder is the role a lambda-microvm node assumes to create a golden's image,
// and nothing else: an image's create under the deployment's owner tag alone, its tagging, passing
// Lambda's INTERNET_EGRESS connector the image's build has (a create naming no connector is asked
// it, measured 2026-12-12), and passing the build role to Lambda alone. It runs no session, denied
// every MicroVM's run, read, token, end, suspend and resume and an image's update whatever else it
// holds, so the egress it may pass is an image's build's (its build and validation), never a
// session's. That this grant suffices for a create is AWS's documentation and inference, not yet a
// create run under it.
type LambdaMicroVMImageBuilder struct {
	// BuildRole is node.lambda_microvm.build.role.
	BuildRole string
}

// LambdaMicroVMBuildRole is the role Lambda builds a golden's image AS: it reads the code
// artifacts, and writes its log to a group its node made and tagged as this deployment's (#2459).
// It may make no group: Lambda wrote to one already there without that, and wrote nothing to one
// tagged as another deployment's or not at all (measured 2026-12-24).
type LambdaMicroVMBuildRole struct {
	// Account is the 12-digit account the images' log groups are in.
	Account string
	// Bucket is node.lambda_microvm.build.artifact_bucket.
	Bucket string
}

var accountPattern = regexp.MustCompile(`^\d{12}$`)

// lambdaMicroVMPartition refuses a partition the backend's configuration names no connector in:
// its connectors' ARNs are aws's alone (config.IngressConnector).
func lambdaMicroVMPartition(partition, region string) error {
	if partition != "aws" {
		return fmt.Errorf("awspolicy: a lambda-microvm grant is in the aws partition alone, and this policy is for %s",
			partition)
	}

	// A REGION OF THE PARTITION, which every ARN here is built in.
	if got, ok := config.PartitionOf(region); !config.AWSRegionLooksRight(region) || !ok || got != partition {
		return fmt.Errorf("awspolicy: a lambda-microvm grant needs its region in the aws partition, and %q is not one",
			region)
	}

	return nil
}

// lambdaMicroVMStatements is a lambda-microvm node's grant.
func lambdaMicroVMStatements(partition, region, owner string, m LambdaMicroVM) ([]Statement, error) {
	if err := lambdaMicroVMPartition(partition, region); err != nil {
		return nil, err
	}

	if !accountPattern.MatchString(m.Account) {
		return nil, fmt.Errorf("awspolicy: the lambda-microvm images' account %q is not a 12-digit account id", m.Account)
	}

	if err := requireARN(m.EgressConnector, "lambda", "network-connector:", partition, region); err != nil {
		return nil, fmt.Errorf("the egress connector: %w", err)
	}

	if m.EgressConnector == config.InternetEgressConnector(region) {
		return nil, errors.New("awspolicy: the egress connector is Lambda's own to the internet, which a session " +
			"never names: it is the way around the gateway this grant denies")
	}

	images := fmt.Sprintf("arn:%s:lambda:%s:%s:microvm-image:%s", partition, region, m.Account,
		lambdamicrovm.ImageNamePattern())
	ownerKey := "aws:ResourceTag/" + lambdamicrovm.OwnerTagKey

	stmts := make([]Statement, 0, 14)
	stmts = append(stmts,
		// THE LISTINGS, which IAM authorizes on no resource.
		Statement{
			Sid: "BilletMicroVMList", Effect: "Allow",
			Action:   union(awsmicrovm.ListIAMActions(), awsmicrovm.ImageListIAMActions()),
			Resource: []string{"*"},
		},
		// AN IMAGE'S READS, ANOTHER DEPLOYMENT'S TOO, so the node says whose each golden is from
		// its own tag rather than leaving one it could not read unnamed.
		Statement{
			Sid: "BilletMicroVMImageRead", Effect: "Allow",
			Action: awsmicrovm.ImageReadIAMActions(), Resource: []string{images},
		},
		// A MICROVM'S RUN, READ, TOKEN AND END, on the image it runs from, held to this deployment's
		// own images by their owner tag.
		Statement{
			Sid: "BilletMicroVMRun", Effect: "Allow",
			Action: awsmicrovm.VMIAMActions(), Resource: []string{images},
			Condition: ownerTagCondition(ownerKey, owner),
		},
		// THE TWO CONNECTORS A RUN NAMES, and nothing else: a run naming a connector is refused
		// without this on it (measured 2026-12-05). A run names the egress connector's version its
		// launch proved, so its versions' qualified ARNs too.
		Statement{
			Sid: "BilletMicroVMPassConnectors", Effect: "Allow",
			Action:   []string{awsmicrovm.ActionPassConnector},
			Resource: []string{config.IngressConnector(region), m.EgressConnector, m.EgressConnector + ":*"},
		},
		// THE CONNECTOR'S PROOF (ADR-057): the connector read, on it alone, and where its interfaces
		// are, whether their VPC answers DNS and what their groups let out, which EC2 authorizes on no
		// resource.
		Statement{
			Sid: "BilletMicroVMConnectorRead", Effect: "Allow",
			Action: awsmicrovm.ConnectorIAMActions(), Resource: []string{m.EgressConnector, m.EgressConnector + ":*"},
		},
		Statement{
			Sid: "BilletMicroVMNetworkRead", Effect: "Allow",
			Action: ec2.NetworkReadIAMActions(), Resource: []string{"*"},
		},
		// LAMBDA'S OWN WAY TO THE INTERNET, denied in every region, its versions too, whatever else
		// the role holds. An image's create, which is asked it (measured 2026-12-12), is the image
		// builder's, never the node's.
		Statement{
			Sid: "BilletMicroVMDenyInternetEgress", Effect: "Deny",
			Action:   []string{awsmicrovm.ActionPassConnector},
			Resource: []string{config.InternetEgressConnector("*"), config.InternetEgressConnector("*") + ":*"},
		},
		// NO SUSPEND AND NO RESUME, whatever else the role holds (ADR-057, amended 2026-12-08).
		Statement{
			Sid: "BilletMicroVMDenySuspend", Effect: "Deny",
			Action: awsmicrovm.NeverIAMActions(), Resource: []string{"*"},
		},
	)

	if m.Build == nil {
		return stmts, nil
	}

	b := m.Build

	if err := requireARN(b.BuilderRole, "iam", "role/", partition, ""); err != nil {
		return nil, fmt.Errorf("the builder role: %w", err)
	}

	if b.Bucket == "" {
		return nil, errors.New("awspolicy: a lambda-microvm build needs its artifact bucket")
	}

	if err := literalARNComponent("artifact bucket", b.Bucket); err != nil {
		return nil, err
	}

	deployment := owner
	if deployment == "" {
		deployment = "*"
	} else if err := literalARNComponent("deployment", deployment); err != nil {
		return nil, err
	}

	logs, err := imageLogStatements(partition, region, m.Account, owner)
	if err != nil {
		return nil, err
	}

	return append(append(stmts,
		// THE BUILDER ROLE, assumed to create an image: never the node's own create, whose build
		// needs the egress the node is denied.
		Statement{
			Sid: "BilletMicroVMAssumeImageBuilder", Effect: "Allow",
			Action: []string{"sts:AssumeRole"}, Resource: []string{b.BuilderRole},
		},
		Statement{
			Sid: "BilletMicroVMImageDelete", Effect: "Allow",
			Action: awsmicrovm.ImageDeleteIAMActions(), Resource: []string{images},
			Condition: ownerTagCondition(ownerKey, owner),
		},
		Statement{
			Sid: "BilletMicroVMArtifacts", Effect: "Allow",
			Action: archivestore.ObjectIAMActions(),
			Resource: []string{fmt.Sprintf("arn:%s:s3:::%s/%s", partition, b.Bucket,
				lambdamicrovm.ArtifactPattern(deployment))},
		},
	), logs...), nil
}

// lambdaMicroVMImageBuilderStatements is the builder role's grant.
func lambdaMicroVMImageBuilderStatements(partition, suffix, region, owner string, ib LambdaMicroVMImageBuilder,
) ([]Statement, error) {
	if err := lambdaMicroVMPartition(partition, region); err != nil {
		return nil, err
	}

	if err := requireARN(ib.BuildRole, "iam", "role/", partition, ""); err != nil {
		return nil, fmt.Errorf("the build role: %w", err)
	}

	ownerKey := "aws:ResourceTag/" + lambdamicrovm.OwnerTagKey
	requestKey := "aws:RequestTag/" + lambdamicrovm.OwnerTagKey
	onlyOwnerKey := map[string]any{"aws:TagKeys": []string{lambdamicrovm.OwnerTagKey}}

	asked := func() map[string]any {
		c := ownerTagCondition(requestKey, owner)
		c["ForAllValues:StringEquals"] = onlyOwnerKey

		return c
	}

	// TAGGED AS IT IS MADE, or again with its own value as a create asked again under its token
	// tags it: an image carrying another deployment's tag is never retagged as this one's and then
	// deleted. ON NO RESOURCE: a create's tagging is asked on `*`, never the image's ARN (measured
	// 2026-12-12: a grant on billet-* images refused every create, CloudTrail naming
	// lambda:TagResource on resource *), so the conditions alone hold it, to the owner tag's key and
	// this deployment's value. THE NEW IMAGE ALREADY CARRIES ITS OWNER TAG when a create's tagging is
	// asked (measured 2026-12-21, #2367: a grant requiring the image untagged refused every create,
	// one requiring the image's owner tag to be this deployment's value let it through and refused
	// another deployment's retag), so one statement holds both, and no image carrying no owner tag
	// is ever this builder's to tag.
	own, err := mergeConditions(asked(), ownerTagCondition(ownerKey, owner))
	if err != nil {
		return nil, err
	}

	return []Statement{
		{
			Sid: "BilletMicroVMImageCreate", Effect: "Allow",
			Action: awsmicrovm.ImageCreateIAMActions(), Resource: []string{"*"},
			Condition: asked(),
		},
		{
			Sid: "BilletMicroVMImageTagOwn", Effect: "Allow",
			Action: awsmicrovm.ImageTagIAMActions(), Resource: []string{"*"},
			Condition: own,
		},
		// THE EGRESS AN IMAGE'S BUILD HAS: a create naming no connector is asked this one (measured
		// 2026-12-12), and the builder runs nothing that could use it otherwise.
		{
			Sid: "BilletMicroVMImageBuildEgress", Effect: "Allow",
			Action:   []string{awsmicrovm.ActionPassConnector},
			Resource: []string{config.InternetEgressConnector(region)},
		},
		{
			Sid: "BilletMicroVMPassBuildRole", Effect: "Allow",
			Action: []string{"iam:PassRole"}, Resource: []string{ib.BuildRole},
			Condition: map[string]any{
				"StringEquals": map[string]any{"iam:PassedToService": "lambda." + suffix},
			},
		},
		// NO SESSION, whatever else the role holds.
		{
			Sid: "BilletMicroVMImageBuilderRunsNothing", Effect: "Deny",
			Action:   union(awsmicrovm.VMIAMActions(), awsmicrovm.NeverIAMActions(), []string{awsmicrovm.ActionUpdateImage}),
			Resource: []string{"*"},
		},
	}, nil
}

// lambdaMicroVMBuildRoleStatements is the build role's grant: reading the code artifacts, and
// writing its images' logs.
func lambdaMicroVMBuildRoleStatements(partition, region, owner string, r LambdaMicroVMBuildRole) ([]Statement,
	error,
) {
	if err := lambdaMicroVMPartition(partition, region); err != nil {
		return nil, err
	}

	if !accountPattern.MatchString(r.Account) {
		return nil, fmt.Errorf("awspolicy: the lambda-microvm images' account %q is not a 12-digit account id", r.Account)
	}

	if r.Bucket == "" {
		return nil, errors.New("awspolicy: a lambda-microvm build role needs its artifact bucket")
	}

	if err := literalARNComponent("artifact bucket", r.Bucket); err != nil {
		return nil, err
	}

	deployment := owner
	if deployment == "" {
		deployment = "*"
	} else if err := literalARNComponent("deployment", deployment); err != nil {
		return nil, err
	}

	return []Statement{
		{
			Sid: "BilletMicroVMBuildArtifacts", Effect: "Allow",
			Action: []string{archivestore.IAMS3GetObject},
			Resource: []string{fmt.Sprintf("arn:%s:s3:::%s/%s", partition, r.Bucket,
				lambdamicrovm.ArtifactPattern(deployment))},
		},
		{
			Sid: "BilletMicroVMBuildLog", Effect: "Allow",
			Action: awslogs.WriterIAMActions(), Resource: imageLogGroups(partition, region, r.Account),
			Condition: ownerTagCondition("aws:ResourceTag/"+lambdamicrovm.OwnerTagKey, owner),
		},
	}, nil
}

// imageLogGroups is every golden image's log group, and the streams in it.
func imageLogGroups(partition, region, account string) []string {
	group := fmt.Sprintf("arn:%s:logs:%s:%s:log-group:%s", partition, region, account,
		awslogs.GroupOf(lambdamicrovm.ImageNamePattern()))

	return []string{group, group + ":*"}
}

// imageLogStatements are what a node keeps its images' log groups with (#2459): one made only under
// its deployment's owner tag, and one read, kept or deleted only while it carries it.
func imageLogStatements(partition, region, account, owner string) ([]Statement, error) {
	groups := imageLogGroups(partition, region, account)
	carries := ownerTagCondition("aws:ResourceTag/"+lambdamicrovm.OwnerTagKey, owner)

	asks, err := mergeConditions(ownerTagCondition("aws:RequestTag/"+lambdamicrovm.OwnerTagKey, owner),
		map[string]any{"ForAllValues:StringEquals": map[string]any{"aws:TagKeys": []string{lambdamicrovm.OwnerTagKey}}})
	if err != nil {
		return nil, err
	}

	// THE TAGGING IS HELD TO A GROUP ALREADY CARRYING THE TAG, which one being made does: held to the
	// tag asked for alone, a node retagged another deployment's group as its own and deleted it
	// (both measured 2026-12-24).
	both, err := mergeConditions(asks, carries)
	if err != nil {
		return nil, err
	}

	return []Statement{
		{Sid: "BilletMicroVMLogCreate", Effect: "Allow", Action: awslogs.CreateIAMActions(), Resource: groups, Condition: asks},
		{Sid: "BilletMicroVMLogTagOwn", Effect: "Allow", Action: []string{awslogs.ActionTag}, Resource: groups, Condition: both},
		{Sid: "BilletMicroVMLogKeep", Effect: "Allow", Action: awslogs.GroupIAMActions(), Resource: groups, Condition: carries},
	}, nil
}

// mergeConditions is a and b as one condition block, each operator's keys together. A key both
// name under one operator is refused rather than one of them winning, since the one that lost
// would be a condition narrowed away unseen.
func mergeConditions(a, b map[string]any) (map[string]any, error) {
	out := map[string]any{}

	for _, c := range []map[string]any{a, b} {
		for op, kv := range c {
			inner, ok := kv.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("awspolicy: condition operator %s holds no keys", op)
			}

			merged, ok := out[op].(map[string]any)
			if !ok {
				merged = map[string]any{}
				out[op] = merged
			}

			for k, v := range inner {
				if _, twice := merged[k]; twice {
					return nil, fmt.Errorf("awspolicy: condition %s %s named twice", op, k)
				}

				merged[k] = v
			}
		}
	}

	return out, nil
}
