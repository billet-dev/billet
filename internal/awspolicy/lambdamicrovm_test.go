package awspolicy

import (
	"slices"
	"strings"
	"testing"
)

const (
	mvmEgress  = "arn:aws:lambda:us-west-2:123456789012:network-connector:nc-0123456789abcdef0"
	mvmRole    = "arn:aws:iam::123456789012:role/billet-microvm-build"
	mvmBuilder = "arn:aws:iam::123456789012:role/billet-image-builder"
)

func microVMInputs(owner string) Inputs {
	return Inputs{
		Region: "us-west-2", NoCompute: true, Owner: owner,
		LambdaMicroVM: &LambdaMicroVM{
			Account: "123456789012", EgressConnector: mvmEgress,
			Build: &LambdaMicroVMBuild{BuilderRole: mvmBuilder, Bucket: "billet-artifacts"},
		},
	}
}

// A LAMBDA-MICROVM NODE'S GRANT, WHOLE: its MicroVMs' every action on its deployment's own golden
// images by their owner tag, the images' reads and listings, the two connectors a run names and
// never Lambda's own to the internet, no suspend or resume, the builder role assumed and never an
// image's create of its own, the delete only of an image carrying the owner tag, and the code
// artifacts. Nothing of EC2's.
func TestALambdaMicroVMNodesGrantIsItsDeploymentsImages(t *testing.T) {
	t.Parallel()

	p, err := microVMInputs("dep-1").Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	samePolicy(t, "lambda-microvm node", p, `{"Version":"2012-10-17","Statement":[
{"Sid":"BilletMicroVMList","Effect":"Allow","Action":["lambda:ListMicrovms","lambda:ListMicrovmImages"],
 "Resource":["*"]},
{"Sid":"BilletMicroVMImageRead","Effect":"Allow",
 "Action":["lambda:GetMicrovmImage","lambda:GetMicrovmImageVersion"],
 "Resource":["arn:aws:lambda:us-west-2:123456789012:microvm-image:billet-*"]},
{"Sid":"BilletMicroVMRun","Effect":"Allow",
 "Action":["lambda:RunMicrovm","lambda:GetMicrovm","lambda:TerminateMicrovm","lambda:CreateMicrovmAuthToken"],
 "Resource":["arn:aws:lambda:us-west-2:123456789012:microvm-image:billet-*"],
 "Condition":{"StringEquals":{"aws:ResourceTag/sh.billet.owner":"dep-1"}}},
{"Sid":"BilletMicroVMPassConnectors","Effect":"Allow","Action":["lambda:PassNetworkConnector"],
 "Resource":["arn:aws:lambda:us-west-2:aws:network-connector:aws-network-connector:HTTP_INGRESS",
  "arn:aws:lambda:us-west-2:123456789012:network-connector:nc-0123456789abcdef0",
  "arn:aws:lambda:us-west-2:123456789012:network-connector:nc-0123456789abcdef0:*"]},
{"Sid":"BilletMicroVMConnectorRead","Effect":"Allow","Action":["lambda:GetNetworkConnector"],
 "Resource":["arn:aws:lambda:us-west-2:123456789012:network-connector:nc-0123456789abcdef0",
  "arn:aws:lambda:us-west-2:123456789012:network-connector:nc-0123456789abcdef0:*"]},
{"Sid":"BilletMicroVMNetworkRead","Effect":"Allow",
 "Action":["ec2:DescribeSubnets","ec2:DescribeVpcAttribute","ec2:DescribeSecurityGroups"],"Resource":["*"]},
{"Sid":"BilletMicroVMDenyInternetEgress","Effect":"Deny","Action":["lambda:PassNetworkConnector"],
 "Resource":["arn:aws:lambda:*:aws:network-connector:aws-network-connector:INTERNET_EGRESS",
  "arn:aws:lambda:*:aws:network-connector:aws-network-connector:INTERNET_EGRESS:*"]},
{"Sid":"BilletMicroVMDenySuspend","Effect":"Deny","Action":["lambda:SuspendMicrovm","lambda:ResumeMicrovm"],
 "Resource":["*"]},
{"Sid":"BilletMicroVMAssumeImageBuilder","Effect":"Allow","Action":["sts:AssumeRole"],
 "Resource":["arn:aws:iam::123456789012:role/billet-image-builder"]},
{"Sid":"BilletMicroVMImageDelete","Effect":"Allow","Action":["lambda:DeleteMicrovmImage"],
 "Resource":["arn:aws:lambda:us-west-2:123456789012:microvm-image:billet-*"],
 "Condition":{"StringEquals":{"aws:ResourceTag/sh.billet.owner":"dep-1"}}},
{"Sid":"BilletMicroVMArtifacts","Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],
 "Resource":["arn:aws:s3:::billet-artifacts/billet-microvm-images/dep-1/billet-*"]},
{"Sid":"BilletMicroVMLogCreate","Effect":"Allow","Action":["logs:CreateLogGroup"],
 "Resource":["arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*",
  "arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*:*"],
 "Condition":{"StringEquals":{"aws:RequestTag/sh.billet.owner":"dep-1"},
  "ForAllValues:StringEquals":{"aws:TagKeys":["sh.billet.owner"]}}},
{"Sid":"BilletMicroVMLogTagOwn","Effect":"Allow","Action":["logs:TagResource"],
 "Resource":["arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*",
  "arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*:*"],
 "Condition":{"StringEquals":{"aws:RequestTag/sh.billet.owner":"dep-1","aws:ResourceTag/sh.billet.owner":"dep-1"},
  "ForAllValues:StringEquals":{"aws:TagKeys":["sh.billet.owner"]}}},
{"Sid":"BilletMicroVMLogKeep","Effect":"Allow",
 "Action":["logs:PutRetentionPolicy","logs:DescribeLogStreams","logs:GetLogEvents","logs:DeleteLogGroup"],
 "Resource":["arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*",
  "arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*:*"],
 "Condition":{"StringEquals":{"aws:ResourceTag/sh.billet.owner":"dep-1"}}}]}`)
}

func imageBuilderInputs(owner string) Inputs {
	return Inputs{Region: "us-west-2", NoCompute: true, Owner: owner,
		LambdaMicroVMImageBuilder: &LambdaMicroVMImageBuilder{BuildRole: mvmRole}}
}

// THE IMAGE BUILDER'S GRANT, WHOLE: an image's create only under the owner tag alone, its tagging,
// Lambda's own INTERNET_EGRESS connector the image's build has, and the build role passed to Lambda
// alone; nothing that runs, reads or ends a MicroVM.
func TestALambdaMicroVMImageBuildersGrantCreatesAndNothingElse(t *testing.T) {
	t.Parallel()

	p, err := imageBuilderInputs("dep-1").Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	samePolicy(t, "lambda-microvm image builder", p, `{"Version":"2012-10-17","Statement":[
{"Sid":"BilletMicroVMImageCreate","Effect":"Allow","Action":["lambda:CreateMicrovmImage"],"Resource":["*"],
 "Condition":{"StringEquals":{"aws:RequestTag/sh.billet.owner":"dep-1"},
  "ForAllValues:StringEquals":{"aws:TagKeys":["sh.billet.owner"]}}},
{"Sid":"BilletMicroVMImageTagOwn","Effect":"Allow","Action":["lambda:TagResource"],
 "Resource":["*"],
 "Condition":{"StringEquals":{"aws:RequestTag/sh.billet.owner":"dep-1","aws:ResourceTag/sh.billet.owner":"dep-1"},
  "ForAllValues:StringEquals":{"aws:TagKeys":["sh.billet.owner"]}}},
{"Sid":"BilletMicroVMImageBuildEgress","Effect":"Allow","Action":["lambda:PassNetworkConnector"],
 "Resource":["arn:aws:lambda:us-west-2:aws:network-connector:aws-network-connector:INTERNET_EGRESS"]},
{"Sid":"BilletMicroVMPassBuildRole","Effect":"Allow","Action":["iam:PassRole"],
 "Resource":["arn:aws:iam::123456789012:role/billet-microvm-build"],
 "Condition":{"StringEquals":{"iam:PassedToService":"lambda.amazonaws.com"}}},
{"Sid":"BilletMicroVMImageBuilderRunsNothing","Effect":"Deny",
 "Action":["lambda:RunMicrovm","lambda:GetMicrovm","lambda:TerminateMicrovm","lambda:CreateMicrovmAuthToken",
  "lambda:SuspendMicrovm","lambda:ResumeMicrovm","lambda:UpdateMicrovmImage"],
 "Resource":["*"]}]}`)
}

// ACCOUNT-WIDE, EACH OWNER CONDITION IS THE TAG'S PRESENCE, and no statement tags an image carrying
// no owner tag: a create's tagging already sees the new image's (measured 2026-12-21, #2367).
func TestALambdaMicroVMGrantAccountWideAsksTheOwnerTagsPresence(t *testing.T) {
	t.Parallel()

	p, err := microVMInputs("").Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	for _, sid := range []string{"BilletMicroVMRun", "BilletMicroVMImageDelete"} {
		if keys := nullKeys(t, stmt(t, p, sid)); len(keys) != 1 || keys[0] != "aws:ResourceTag/sh.billet.owner" {
			t.Errorf("%s asks %v, want the owner tag present", sid, keys)
		}
	}

	if r := stmt(t, p, "BilletMicroVMArtifacts").Resource; len(r) != 1 ||
		r[0] != "arn:aws:s3:::billet-artifacts/billet-microvm-images/*/billet-*" {
		t.Errorf("the artifacts account-wide are %v, want every deployment's", r)
	}

	for sid, want := range map[string][]string{
		"BilletMicroVMLogCreate": {"aws:RequestTag/sh.billet.owner"},
		"BilletMicroVMLogTagOwn": {"aws:RequestTag/sh.billet.owner", "aws:ResourceTag/sh.billet.owner"},
		"BilletMicroVMLogKeep":   {"aws:ResourceTag/sh.billet.owner"},
	} {
		keys := nullKeys(t, stmt(t, p, sid))
		slices.Sort(keys)

		if !slices.Equal(keys, want) {
			t.Errorf("%s asks %v, want %v present", sid, keys, want)
		}
	}

	p, err = Inputs{Region: "us-west-2", NoCompute: true,
		LambdaMicroVMBuildRole: &LambdaMicroVMBuildRole{Account: "123456789012", Bucket: "billet-artifacts"}}.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if keys := nullKeys(t, stmt(t, p, "BilletMicroVMBuildLog")); !slices.Equal(keys, []string{"aws:ResourceTag/sh.billet.owner"}) {
		t.Errorf("the build role's log asks %v, want the owner tag present", keys)
	}

	if r := stmt(t, p, "BilletMicroVMBuildArtifacts").Resource; len(r) != 1 ||
		r[0] != "arn:aws:s3:::billet-artifacts/billet-microvm-images/*/billet-*" {
		t.Errorf("the build role's artifacts account-wide are %v, want every deployment's", r)
	}

	p, err = imageBuilderInputs("").Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if keys := nullKeys(t, stmt(t, p, "BilletMicroVMImageCreate")); len(keys) != 1 ||
		keys[0] != "aws:RequestTag/sh.billet.owner" {
		t.Errorf("the create asks %v, want its owner tag present", keys)
	}

	for _, st := range p.Statement {
		if null, ok := st.Condition["Null"].(map[string]any); ok && null["aws:ResourceTag/sh.billet.owner"] == "true" {
			t.Errorf("%s tags an image carrying no owner tag, which a create never asks: %v", st.Sid, st.Condition)
		}
	}

	own := stmt(t, p, "BilletMicroVMImageTagOwn")
	ownNull, ok := own.Condition["Null"].(map[string]any)
	only, onlyOK := own.Condition["ForAllValues:StringEquals"].(map[string]any)

	if !ok || !onlyOK || len(own.Condition) != 2 || len(ownNull) != 2 || ownNull["aws:RequestTag/sh.billet.owner"] != "false" ||
		ownNull["aws:ResourceTag/sh.billet.owner"] != "false" || len(only) != 1 {
		t.Errorf("the retagging asks %v, want the request's and the image's owner tags present and the owner "+
			"key alone", own.Condition)
	}
}

// A NODE THAT BUILDS NOTHING HOLDS NO IMAGE WRITE, NO ARTIFACT AND NO ROLE.
func TestALambdaMicroVMNodeWithoutABuildHoldsNoImageWrite(t *testing.T) {
	t.Parallel()

	in := microVMInputs("dep-1")
	in.LambdaMicroVM.Build = nil

	p, err := in.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	for _, s := range p.Statement {
		if s.Effect != "Allow" {
			continue
		}

		for _, a := range s.Action {
			if strings.Contains(a, "Create") && a != "lambda:CreateMicrovmAuthToken" ||
				strings.Contains(a, "Delete") || strings.Contains(a, "Tag") || strings.HasPrefix(a, "s3:") ||
				strings.HasPrefix(a, "iam:") {
				t.Errorf("a node that builds nothing holds %s in %s", a, s.Sid)
			}
		}
	}

	if len(p.Statement) != 8 {
		// THE SIX RUN STATEMENTS.
		t.Errorf("the grant is %v, want its eight run and proof statements alone", sids(p))
	}
}

// THE BUILD ROLE READS THE CODE ARTIFACTS AND WRITES ITS LOG to a group tagged as its deployment's,
// and makes no group (#2459).
func TestALambdaMicroVMBuildRoleReadsTheArtifactsAndWritesItsLog(t *testing.T) {
	t.Parallel()

	p, err := Inputs{Region: "us-west-2", NoCompute: true, Owner: "dep-1",
		LambdaMicroVMBuildRole: &LambdaMicroVMBuildRole{Account: "123456789012", Bucket: "billet-artifacts"}}.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	samePolicy(t, "lambda-microvm build role", p, `{"Version":"2012-10-17","Statement":[
{"Sid":"BilletMicroVMBuildArtifacts","Effect":"Allow","Action":["s3:GetObject"],
 "Resource":["arn:aws:s3:::billet-artifacts/billet-microvm-images/dep-1/billet-*"]},
{"Sid":"BilletMicroVMBuildLog","Effect":"Allow","Action":["logs:CreateLogStream","logs:PutLogEvents"],
 "Resource":["arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*",
  "arn:aws:logs:us-west-2:123456789012:log-group:/aws/lambda-microvms/billet-*:*"],
 "Condition":{"StringEquals":{"aws:ResourceTag/sh.billet.owner":"dep-1"}}}]}`)
}

// WHAT A LAMBDA-MICROVM GRANT REFUSES, each by the clause that names it.
func TestALambdaMicroVMGrantRefusesWhatItCannotScope(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		edit  func(*Inputs)
		claim string
	}{
		{"launches", func(in *Inputs) { in.NoCompute = false }, "NoCompute"},
		{"both principals", func(in *Inputs) {
			in.LambdaMicroVMBuildRole = &LambdaMicroVMBuildRole{Bucket: "b"}
		}, "three principals"},
		{"another partition", func(in *Inputs) { in.Partition = "aws-cn" }, "aws partition alone"},
		{"a region of another partition", func(in *Inputs) { in.Region = "cn-north-1" }, "region in the aws partition"},
		{"no region", func(in *Inputs) { in.Region = "" }, "region in the aws partition"},
		{"no account", func(in *Inputs) { in.LambdaMicroVM.Account = "" }, "12-digit"},
		{"an account with a wildcard", func(in *Inputs) { in.LambdaMicroVM.Account = "12345678901*" }, "12-digit"},
		{"lambda's internet egress", func(in *Inputs) {
			in.LambdaMicroVM.EgressConnector = "arn:aws:lambda:us-west-2:aws:network-connector:" +
				"aws-network-connector:INTERNET_EGRESS"
		}, "way around the gateway"},
		{"a connector in another region", func(in *Inputs) {
			in.LambdaMicroVM.EgressConnector = strings.Replace(mvmEgress, "us-west-2", "us-east-1", 1)
		}, "the egress connector"},
		{"a connector with a wildcard", func(in *Inputs) {
			in.LambdaMicroVM.EgressConnector = "arn:aws:lambda:us-west-2:123456789012:network-connector:*"
		}, "wildcard"},
		{"a builder role that is no role", func(in *Inputs) {
			in.LambdaMicroVM.Build.BuilderRole = "arn:aws:iam::123456789012:user/someone"
		}, "the builder role"},
		{"the node and its image builder", func(in *Inputs) {
			in.LambdaMicroVMImageBuilder = &LambdaMicroVMImageBuilder{BuildRole: mvmRole}
		}, "three principals"},
		{"no artifact bucket", func(in *Inputs) { in.LambdaMicroVM.Build.Bucket = "" }, "artifact bucket"},
		{"an artifact bucket with a wildcard", func(in *Inputs) { in.LambdaMicroVM.Build.Bucket = "b*" }, "wildcard"},
		{"a deployment with a wildcard", func(in *Inputs) { in.Owner = "dep-*" }, "wildcard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			in := microVMInputs("dep-1")
			tc.edit(&in)

			if _, err := in.Build(); err == nil || !strings.Contains(err.Error(), tc.claim) {
				t.Errorf("Build: %v, want a refusal naming %q", err, tc.claim)
			}
		})
	}

	for _, tc := range []struct {
		name, region, account, bucket, claim string
	}{
		{"no bucket", "us-west-2", "123456789012", "", "artifact bucket"},
		{"a wildcard", "us-west-2", "123456789012", "b*", "wildcard"},
		{"no region", "", "123456789012", "b", "region in the aws partition"},
		{"no account", "us-west-2", "", "b", "12-digit"},
	} {
		t.Run("build role/"+tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := Inputs{Region: tc.region, NoCompute: true,
				LambdaMicroVMBuildRole: &LambdaMicroVMBuildRole{Account: tc.account, Bucket: tc.bucket}}.Build()
			if err == nil || !strings.Contains(err.Error(), tc.claim) {
				t.Errorf("Build: %v, want a refusal naming %q", err, tc.claim)
			}
		})
	}
}

// A CONDITION NAMED TWICE IS REFUSED, never one of the two narrowed away; operators' keys are
// otherwise put together.
func TestMergingConditionsRefusesAKeyNamedTwice(t *testing.T) {
	t.Parallel()

	got, err := mergeConditions(map[string]any{"Null": map[string]any{"a": "false"}},
		map[string]any{"Null": map[string]any{"b": "true"}, "StringEquals": map[string]any{"c": "d"}})
	if null, ok := got["Null"].(map[string]any); err != nil || !ok || len(null) != 2 || len(got) != 2 {
		t.Errorf("mergeConditions: %v %v, want both Null keys and the StringEquals", got, err)
	}

	if _, err := mergeConditions(map[string]any{"Null": map[string]any{"a": "false"}},
		map[string]any{"Null": map[string]any{"a": "true"}}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("mergeConditions of a key named twice: %v, want it refused", err)
	}

	if _, err := mergeConditions(map[string]any{"Null": "x"}, nil); err == nil {
		t.Error("mergeConditions of an operator holding no keys was not refused")
	}
}

// WHAT THE IMAGE BUILDER'S GRANT REFUSES, each by the clause that names it.
func TestALambdaMicroVMImageBuildersGrantRefusesWhatItCannotScope(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		edit  func(*Inputs)
		claim string
	}{
		{"launches", func(in *Inputs) { in.NoCompute = false }, "NoCompute"},
		{"no region", func(in *Inputs) { in.Region = "" }, "region in the aws partition"},
		{"another partition", func(in *Inputs) { in.Partition = "aws-cn" }, "aws partition alone"},
		{"a build role that is no role", func(in *Inputs) {
			in.LambdaMicroVMImageBuilder.BuildRole = "arn:aws:iam::123456789012:user/someone"
		}, "the build role"},
		{"a build role with a wildcard", func(in *Inputs) {
			in.LambdaMicroVMImageBuilder.BuildRole = "arn:aws:iam::123456789012:role/*"
		}, "wildcard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			in := imageBuilderInputs("dep-1")
			tc.edit(&in)

			if _, err := in.Build(); err == nil || !strings.Contains(err.Error(), tc.claim) {
				t.Errorf("Build: %v, want a refusal naming %q", err, tc.claim)
			}
		})
	}
}
