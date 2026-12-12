package awspolicy

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/config"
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

// LambdaMicroVMBuild is what a lambda-microvm node's golden build asks beside its runs: an image's
// create under the deployment's owner tag alone, the delete of one carrying it, its code artifact's
// put and read back, and passing its build role to Lambda alone.
type LambdaMicroVMBuild struct {
	// Role is node.lambda_microvm.build.role.
	Role string
	// Bucket is node.lambda_microvm.build.artifact_bucket.
	Bucket string
}

// LambdaMicroVMBuildRole is the role Lambda builds a golden's image AS: it reads the code
// artifacts and nothing else (a build role granted s3:GetObject alone built images, measured
// 2026-12-12).
type LambdaMicroVMBuildRole struct {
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
func lambdaMicroVMStatements(partition, suffix, region, owner string, m LambdaMicroVM) ([]Statement, error) {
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

	stmts := make([]Statement, 0, 11)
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
		// without this on it (measured 2026-12-05).
		Statement{
			Sid: "BilletMicroVMPassConnectors", Effect: "Allow",
			Action:   []string{awsmicrovm.ActionPassConnector},
			Resource: []string{config.IngressConnector(region), m.EgressConnector},
		},
		// LAMBDA'S OWN WAY TO THE INTERNET, denied in every region, whatever else the role holds.
		Statement{
			Sid: "BilletMicroVMDenyInternetEgress", Effect: "Deny",
			Action:   []string{awsmicrovm.ActionPassConnector},
			Resource: []string{config.InternetEgressConnector("*")},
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

	if err := requireARN(b.Role, "iam", "role/", partition, ""); err != nil {
		return nil, fmt.Errorf("the build role: %w", err)
	}

	if b.Bucket == "" {
		return nil, errors.New("awspolicy: a lambda-microvm build needs its artifact bucket")
	}

	if err := literalARNComponent("artifact bucket", b.Bucket); err != nil {
		return nil, err
	}

	requestKey := "aws:RequestTag/" + lambdamicrovm.OwnerTagKey
	onlyOwnerKey := map[string]any{"aws:TagKeys": []string{lambdamicrovm.OwnerTagKey}}

	created := ownerTagCondition(requestKey, owner)
	created["ForAllValues:StringEquals"] = onlyOwnerKey

	// TAGGED ONLY AS IT IS MADE: an image carrying an owner tag already, another deployment's
	// among them, is never retagged as this one's and then deleted.
	tagged := ownerTagCondition(requestKey, owner)
	tagged["ForAllValues:StringEquals"] = onlyOwnerKey
	if null, ok := tagged["Null"].(map[string]any); ok {
		null[ownerKey] = "true"
	} else {
		tagged["Null"] = map[string]any{ownerKey: "true"}
	}

	return append(stmts,
		Statement{
			Sid: "BilletMicroVMImageCreate", Effect: "Allow",
			Action: awsmicrovm.ImageCreateIAMActions(), Resource: []string{"*"},
			Condition: created,
		},
		Statement{
			Sid: "BilletMicroVMImageTag", Effect: "Allow",
			Action: awsmicrovm.ImageTagIAMActions(), Resource: []string{images},
			Condition: tagged,
		},
		Statement{
			Sid: "BilletMicroVMImageDelete", Effect: "Allow",
			Action: awsmicrovm.ImageDeleteIAMActions(), Resource: []string{images},
			Condition: ownerTagCondition(ownerKey, owner),
		},
		Statement{
			Sid: "BilletMicroVMArtifacts", Effect: "Allow",
			Action: archivestore.ObjectIAMActions(),
			Resource: []string{fmt.Sprintf("arn:%s:s3:::%s/%s%s", partition, b.Bucket, lambdamicrovm.ArtifactPrefix,
				lambdamicrovm.ImageNamePattern())},
		},
		Statement{
			Sid: "BilletMicroVMPassBuildRole", Effect: "Allow",
			Action: []string{"iam:PassRole"}, Resource: []string{b.Role},
			Condition: map[string]any{
				"StringEquals": map[string]any{"iam:PassedToService": "lambda." + suffix},
			},
		},
	), nil
}

// lambdaMicroVMBuildRoleStatement is the build role's one grant: reading the code artifacts.
func lambdaMicroVMBuildRoleStatement(partition, region string, r LambdaMicroVMBuildRole) (Statement, error) {
	if err := lambdaMicroVMPartition(partition, region); err != nil {
		return Statement{}, err
	}

	if r.Bucket == "" {
		return Statement{}, errors.New("awspolicy: a lambda-microvm build role needs its artifact bucket")
	}

	if err := literalARNComponent("artifact bucket", r.Bucket); err != nil {
		return Statement{}, err
	}

	return Statement{
		Sid: "BilletMicroVMBuildArtifacts", Effect: "Allow",
		Action: []string{archivestore.IAMS3GetObject},
		Resource: []string{fmt.Sprintf("arn:%s:s3:::%s/%s%s", partition, r.Bucket, lambdamicrovm.ArtifactPrefix,
			lambdamicrovm.ImageNamePattern())},
	}, nil
}
