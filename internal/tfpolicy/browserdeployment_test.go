package tfpolicy

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awspolicy"
)

// browserDeploymentPolicyDir holds the browser-only deployment module's renderings (#2201).
const browserDeploymentPolicyDir = "../../terraform/modules/browser-deployment/policy/"

// The placeholders the browser deployment module replaces, each a whole value the generator takes as
// a real one (it refuses anything else): an ARN replaced quotes and all by the module's own, the
// account and the region after them, so no replacement can reach into another's value. The region is
// one the generator holds to the aws partition, and the module replaces it last, by its own.
const (
	browserRegionPlaceholder    = "us-west-2"
	browserAccountPlaceholder   = "000000000000"
	browserConnectorPlaceholder = "arn:aws:lambda:us-west-2:000000000000:network-connector:TFCONNECTOR"
	browserBuilderPlaceholder   = "arn:aws:iam::000000000000:role/TFIMAGEBUILDER"
	browserBuildRolePlaceholder = "arn:aws:iam::000000000000:role/TFBUILDROLE"
	browserArtifactsPlaceholder = "tfartifactbucket"
	browserContextsPlaceholder  = "tfcontextsbucket"
	browserSealingPlaceholder   = "arn:aws:kms:us-west-2:000000000000:key/TFSEALINGKEY"
	browserBackupsPlaceholder   = "tfbackupsbucket"
	browserBackupKeyPlaceholder = "arn:aws:kms:us-west-2:000000000000:key/TFBACKUPKEY"
	// browserOwnerPlaceholder is the deployment identity the MicroVM grants are scoped to (#2367): a
	// valid one, holding neither the account's nor the region's placeholder, so the module replaces it
	// after both and a real identity is never rewritten by them.
	browserOwnerPlaceholder = "decafbaddecafbaddecafbaddecafbad"

	// The idle stop's (#2256), which waker.tf replaces: the host, its schedules' group and prefix, the
	// wake's role and its dead-letter queue.
	browserHostPlaceholder       = "arn:aws:ec2:us-west-2:000000000000:instance/TFHOST"
	browserWakeGroupPlaceholder  = "TFWAKEGROUP"
	browserWakePrefixPlaceholder = "TFWAKEPREFIX"
	browserWakeRolePlaceholder   = "arn:aws:iam::000000000000:role/TFWAKEROLE"
	browserWakeQueuePlaceholder  = "arn:aws:sqs:us-west-2:000000000000:TFWAKEQUEUE"
)

// browserDeploymentPolicyCases are the module's four principals' grants, each what `billet init iam`
// prints for a lambda-microvm node and its control plane on one host (ADR-057's beta shape): the
// node's, the image builder it assumes, the build role Lambda builds as, and the control plane's
// contexts bucket, sealing key and backups bucket under its own key (#2237). Ownership is by the owner tag's value, the
// deployment identity the module fixes before billet first starts (#2367), measured honoured by every MicroVM action
// these grants scope on 2026-12-21.
func browserDeploymentPolicyCases() map[string]awspolicy.Inputs {
	return map[string]awspolicy.Inputs{
		"node-policy.json": {
			Partition: "aws", Region: browserRegionPlaceholder, NoCompute: true, Owner: browserOwnerPlaceholder,
			LambdaMicroVM: &awspolicy.LambdaMicroVM{
				Account: browserAccountPlaceholder, EgressConnector: browserConnectorPlaceholder,
				Build: &awspolicy.LambdaMicroVMBuild{
					BuilderRole: browserBuilderPlaceholder, Bucket: browserArtifactsPlaceholder,
				},
			},
		},
		"image-builder-policy.json": {
			Partition: "aws", DNSSuffix: "amazonaws.com", Region: browserRegionPlaceholder, NoCompute: true,
			Owner:                     browserOwnerPlaceholder,
			LambdaMicroVMImageBuilder: &awspolicy.LambdaMicroVMImageBuilder{BuildRole: browserBuildRolePlaceholder},
		},
		"build-role-policy.json": {
			Partition: "aws", Region: browserRegionPlaceholder, NoCompute: true, Owner: browserOwnerPlaceholder,
			LambdaMicroVMBuildRole: &awspolicy.LambdaMicroVMBuildRole{
				Account: browserAccountPlaceholder, Bucket: browserArtifactsPlaceholder,
			},
		},
		"controller-policy.json": {
			Partition: "aws", DNSSuffix: "amazonaws.com", Region: browserRegionPlaceholder, NoCompute: true,
			BrowserContexts: &awspolicy.BrowserContexts{Bucket: browserContextsPlaceholder, Prefix: "contexts"},
			Sealing:         &awspolicy.Sealing{KMSKeyARNs: []string{browserSealingPlaceholder}},
			Backup: &awspolicy.Backup{
				Bucket: browserBackupsPlaceholder, Prefix: "backups", KMSKeyARN: browserBackupKeyPlaceholder,
			},
		},
		"idle-stop-policy.json": {
			Partition: "aws", DNSSuffix: "amazonaws.com", Region: browserRegionPlaceholder, NoCompute: true,
			IdleStop: &awspolicy.IdleStop{
				InstanceARN: browserHostPlaceholder, Account: browserAccountPlaceholder,
				Group: browserWakeGroupPlaceholder, Prefix: browserWakePrefixPlaceholder,
				RoleARN: browserWakeRolePlaceholder, DeadLetterARN: browserWakeQueuePlaceholder,
			},
		},
	}
}

// THE BROWSER DEPLOYMENT MODULE'S GRANTS ARE THE GENERATOR'S (#2201): each rendering the module reads
// is what internal/awspolicy builds for its principal, byte for byte, regenerated with
// UPDATE_TF_POLICY=1.
func TestTerraformBrowserDeploymentPolicyMatchesGenerator(t *testing.T) {
	for name, in := range browserDeploymentPolicyCases() {
		t.Run(name, func(t *testing.T) {
			policy, err := in.Build()
			if err != nil {
				t.Fatalf("Build: %v", err)
			}

			got, err := policy.JSON()
			if err != nil {
				t.Fatalf("JSON: %v", err)
			}

			got = append(got, '\n')

			path := browserDeploymentPolicyDir + name
			if os.Getenv("UPDATE_TF_POLICY") == "1" {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatalf("write: %v", err)
				}

				return
			}

			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v (regenerate with UPDATE_TF_POLICY=1)", path, err)
			}

			if !bytes.Equal(got, want) {
				t.Errorf("the browser deployment module's %s no longer matches internal/awspolicy. If intended, "+
					"regenerate with UPDATE_TF_POLICY=1 and review the diff.\nGot:\n%s", path, got)
			}
		})
	}
}

// THE MODULE REPLACES EVERY PLACEHOLDER IT READS, and no rendering names one it does not: a grant left
// naming a placeholder would authorize nothing real, or, for the region, the wrong one.
func TestTheBrowserDeploymentModuleReplacesEveryPlaceholder(t *testing.T) {
	main, err := os.ReadFile("../../terraform/modules/browser-deployment/iam.tf")
	if err != nil {
		t.Fatal(err)
	}

	// THE ACCOUNT AND THE REGION ARE REPLACED FIRST, as quoted literals, and each whole ARN then by its
	// form after them, so the ARNs appear by their tokens.
	for _, p := range []string{`"` + browserAccountPlaceholder + `"`, `"` + browserRegionPlaceholder + `"`,
		":network-connector:TFCONNECTOR", ":role/TFIMAGEBUILDER", ":role/TFBUILDROLE", ":key/TFSEALINGKEY",
		":key/TFBACKUPKEY", `"` + browserArtifactsPlaceholder + `"`, `"` + browserContextsPlaceholder + `"`,
		`"` + browserBackupsPlaceholder + `"`, `"` + browserOwnerPlaceholder + `"`} {
		if !strings.Contains(string(main), p) {
			t.Errorf("iam.tf does not replace %s", p)
		}
	}

	waker, err := os.ReadFile("../../terraform/modules/browser-deployment/waker.tf")
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{`"` + browserAccountPlaceholder + `"`, `"` + browserRegionPlaceholder + `"`,
		`":instance/TFHOST"`, `":schedule/TFWAKEGROUP/TFWAKEPREFIX-"`, `":role/TFWAKEROLE"`, `":TFWAKEQUEUE"`} {
		if !strings.Contains(string(waker), p) {
			t.Errorf("waker.tf does not replace %s", p)
		}
	}

	for name := range browserDeploymentPolicyCases() {
		body, err := os.ReadFile(browserDeploymentPolicyDir + name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		var doc struct{ Statement []json.RawMessage }
		if err := json.Unmarshal(body, &doc); err != nil || len(doc.Statement) == 0 {
			t.Fatalf("%s holds no statement: %v", name, err)
		}
	}
}
