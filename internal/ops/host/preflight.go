package host

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	opsimages "github.com/billet-dev/billet/internal/ops/images"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/ops/cache"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/ec2"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/provider/tart"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/store/ebss3"
	"github.com/billet-dev/billet/internal/thinpool"
	"github.com/billet-dev/billet/internal/wirecert"
	"github.com/billet-dev/billet/internal/workspacenet"
)

// checkEC2Credentials proves this machine can act on its ec2 configuration.
//
// THE SAME DISTINCTION github.ReadPrivateKeyFile MAKES, one credential over: config
// validation proves the block is coherent, and coherence is not the question an
// operator running `billet check` is asking. A node whose credentials do not
// resolve validates perfectly and then fails on the first job of the day, with a
// 403 that names neither the missing environment variable nor the absent instance
// role.
//
// It costs a link-local request on a machine with no AWS environment variables,
// bounded by the metadata client's own short timeout, because the common failure
// is that this is not an EC2 instance at all.
func checkEC2Credentials(
	ctx context.Context, env cli.Env, cfg *config.Config, bundle *wirecert.Bundle,
	authorize, maintenanceProbe bool,
) error {
	// FIRST, before credentials resolve or anything dials AWS: during the
	// upgrade transaction's stopped-service window, an AWS or IMDS blip must
	// not read as a broken host and roll the upgrade back. The reachability
	// call used to survive the skip; it is a network call like the rest, and
	// the probe's job is the ledger and the config, not the cloud.
	if maintenanceProbe {
		fmt.Fprintf(env.Stdout, "aws      (all AWS checks skipped during maintenance)\n")

		return nil
	}

	ec2cfg := *cfg.Node.EC2
	ec2cfg.NodeName = cfg.Node.Name

	creds, err := awscreds.Default().Credentials(ctx)
	if err != nil {
		return fmt.Errorf("node.ec2: this host cannot resolve aws credentials, so it could not "+
			"launch anything: %w", err)
	}

	// RESOLVING IS NOT WORKING, so the credentials are then USED. One read-only
	// DescribeInstances proves the region and endpoint answer and that this
	// identity is permitted to ask — which is the difference between a config that
	// parses and a node that can do its job, and the same distinction
	// github.ReadPrivateKeyFile makes by parsing the key rather than stat-ing it.
	//
	// The same credentials that were just reported, so what is proved is what was
	// named rather than whatever a second resolution might return.
	if err := ec2.CheckReachable(ctx, ec2cfg,
		ec2.WithCredentials(awscreds.Static(creds))); err != nil {
		// MEASURED TRAP: a region that is not enabled on the account answers
		// AuthFailure with credential-shaped prose, so an operator whose key
		// works elsewhere would rotate credentials that were never wrong.
		if ec2.RegionMayBeDisabled(err) {
			return fmt.Errorf("node.ec2: the api in %s refused with a credential-shaped error, "+
				"which is ALSO exactly what a region that is not enabled on this account "+
				"returns. If these credentials work in another region, enable %s on the "+
				"account (or pick an enabled region) before rotating anything: %w",
				ec2cfg.Region, ec2cfg.Region, err)
		}

		return fmt.Errorf("node.ec2: credentials for %s resolved but could not call the ec2 api "+
			"in %s: %w", creds.AccessKeyID, ec2cfg.Region, err)
	}

	// THE ACCESS KEY ID AND NOTHING ELSE. It is an identifier rather than a
	// secret, and printing it is the difference between "billet is using the wrong
	// role" and an operator staring at a working config. The secret and the
	// session token are never rendered anywhere.
	// THE ACCOUNT'S OWN CEILING, once the credentials are known to work. It is
	// read with the SAME credentials that were just proved, so what it reports is
	// what this node will run as. Advisory; see reportQuotas.
	if p, err := ec2.New(deploymentid.Preflight, ec2cfg,
		ec2.WithCredentials(awscreds.Static(creds))); err == nil {
		reportQuotas(ctx, env, cfg, p)
	}

	fmt.Fprintf(env.Stdout, "aws      %s in %s, subnet %s, %d instance shape(s), credentials %s (can describe)\n",
		spotLabel(ec2cfg.Spot), ec2cfg.Region, ec2cfg.SubnetID, len(ec2cfg.InstanceTypes),
		creds.AccessKeyID)

	// SAID, BECAUSE THE CHECK IS NARROWER THAN IT LOOKS. A read-only call says
	// nothing about permission to LAUNCH, and an operator who reads "ok" and then
	// watches every job fail on an IAM denial has been misled by this line.
	fmt.Fprintf(env.Stdout, "         (describe only — launching also needs at least ec2:RunInstances, "+
		"ec2:TerminateInstances, ec2:CreateTags and ec2:DescribeImages, plus iam:PassRole "+
		"if node.ec2.instance_profile is set)\n")
	if ec2cfg.Spot {
		fmt.Fprintf(env.Stdout, "         spot warnings are consumed from interruption_queue_url; the role also "+
			"needs sqs:ReceiveMessage, sqs:DeleteMessage and sqs:GetQueueAttributes on that queue\n")
	}

	// SAID OUT LOUD RATHER THAN INFERRED FROM AN ABSENT KEY. A deployment that
	// expected to run fork pull requests on rented machines and finds them queuing
	// forever has no other way to see why.
	if len(ec2cfg.UntrustedSecurityGroupIDs) == 0 {
		fmt.Fprintf(env.Stdout, "         untrusted work will be refused: no untrusted_security_group_ids\n")
	}

	return ec2Preflight(ctx, env, cfg, ec2cfg, awscreds.Static(creds), bundle, authorize)
}

// ec2Preflight proves the subnet, security groups and tier AMIs a launch depends
// on actually exist and fit together, which CheckReachable's single
// DescribeInstances cannot. Read-only describes only: a dry-run launch is a
// write-shaped call a diagnostic should not make by default.
//
// A wrong subnet, a security group in another VPC, or a cache zone that does not
// match the subnet's are FATAL — they are misconfigurations a job would fail on.
// An AMI that does not resolve is a WARNING, because the staged flow deliberately
// writes a placeholder for `billet ami build` to replace, so a not-yet-built image
// is an expected intermediate state rather than a broken config.
func ec2Preflight(
	ctx context.Context, env cli.Env, cfg *config.Config, ec2cfg config.EC2Config, creds awscreds.Source,
	bundle *wirecert.Bundle, authorize bool,
) error {
	region, endpoint := ec2cfg.Region, ec2cfg.Endpoint

	subnet, err := ec2.DescribeSubnet(ctx, region, endpoint, creds, ec2cfg.SubnetID)
	if err != nil {
		return fmt.Errorf("node.ec2: %w", err)
	}

	fmt.Fprintf(env.Stdout, "subnet   %s in vpc %s, zone %s (%s)\n",
		subnet.SubnetID, subnet.VPCID, subnet.AvailabilityZone, subnet.State)

	// AN EBS CACHE VOLUME CANNOT ATTACH ACROSS ZONES, so the cache's zone must be
	// the subnet's. config proves the AZ is IN the region; only the API knows which
	// zone the subnet is actually in.
	if cfg.Node.EBSS3 != nil && subnet.AvailabilityZone != cfg.Node.EBSS3.AvailabilityZone {
		return fmt.Errorf("node.ec2.subnet_id %s is in zone %s, but node.ebs_s3.availability_zone "+
			"is %s; an EBS cache volume cannot attach to an instance in another zone",
			subnet.SubnetID, subnet.AvailabilityZone, cfg.Node.EBSS3.AvailabilityZone)
	}

	groupIDs := slices.Concat(ec2cfg.SecurityGroupIDs, ec2cfg.UntrustedSecurityGroupIDs)
	groups, err := ec2.DescribeSecurityGroups(ctx, region, endpoint, creds, groupIDs)
	if err != nil {
		return fmt.Errorf("node.ec2: %w", err)
	}

	for _, g := range groups {
		if g.VPCID != subnet.VPCID {
			return fmt.Errorf("node.ec2 security group %s is in vpc %s, but the subnet is in vpc "+
				"%s; a launch's security groups must be in the subnet's vpc", g.GroupID, g.VPCID,
				subnet.VPCID)
		}
	}

	fmt.Fprintf(env.Stdout, "groups   %d security group(s), all in vpc %s\n", len(groups), subnet.VPCID)

	amis := distinctEC2TierAMIs(cfg)

	var images []ec2.ImageInfo
	if len(amis) == 0 {
		// A FLEET NODE FILE HAS NO TIERS — they live on the control plane — so there
		// is no AMI to resolve here. Said, rather than passing silently as if the
		// images had been checked. The authorization dry-runs below still run: a
		// fleet node launches and tears down compute too.
		fmt.Fprintf(env.Stdout, "images   no tiers in this file, so no AMI to check "+
			"(a fleet node's tiers live on the control plane)\n")
	} else {
		resolved, err := ec2.DescribeImageStates(ctx, region, endpoint, creds, amis)
		if err != nil {
			return fmt.Errorf("node.ec2: %w", err)
		}
		images = resolved
	}

	for _, img := range images {
		switch {
		case !img.Found:
			reason := img.State
			if reason == "" {
				reason = "not found in this account or region"
			}
			fmt.Fprintf(env.Stdout, "image    %s is not resolvable yet (%s) — build it with `billet ami build` "+
				"and paste the id\n", img.ImageID, reason)
		case img.State != "available":
			fmt.Fprintf(env.Stdout, "image    %s is %s, not yet available\n", img.ImageID, img.State)
		// A WINDOWS IMAGE ANSWERS TO ITS OWN CONTRACT: every gap below names something
		// about a Linux image's Docker store, toolcache or components.
		case img.Windows && img.Contract < ec2.WindowsAMIContract:
			fmt.Fprintf(env.Stdout, "image    %s is a Windows AMI carrying no contract this billet "+
				"accepts, so nothing billet booted says what it carries; `billet ami verify %s` "+
				"boots it and stamps it if it meets contract %d, or rebuild with `billet ami build "+
				"--os windows`\n", img.ImageID, img.ImageID, ec2.WindowsAMIContract)
		case img.Windows:
			fmt.Fprintf(env.Stdout, "image    %s available (Windows AMI contract %d)\n",
				img.ImageID, img.Contract)
		case img.Contract == 0:
			// NO STAMP IS NOT AN OLD BUILD. A current build run with --verify=false,
			// or one whose verification failed, is unstamped as well, so what it
			// carries is unknown rather than what an old contract implies.
			fmt.Fprintf(env.Stdout, "image    %s carries no AMI contract tag, so nothing billet booted "+
				"says what it carries; `billet ami verify %s` boots it and stamps it if it meets "+
				"contract %d, or rebuild with `billet ami build`\n", img.ImageID, img.ImageID, ec2.AMIContract)
		case img.Contract < ec2.AMIContract:
			// A WARNING, NOT A REFUSAL. An image below the contract still runs jobs
			// correctly; what it loses is the Docker cache, silently — every job
			// re-pulls and nothing errors. Failing closed on a performance property
			// would strand a working fleet over a cold cache, so this names the
			// problem and the remedy and lets the deployment run.
			// QUOTED, BECAUSE THIS IS AN OPERATOR-EDITABLE TAG. EC2 permits newlines
			// and control characters in a tag value, and this line is printed into a
			// report an operator reads as billet's own output — so an unquoted value
			// can forge additional report lines. Provenance, not authentication:
			// quoting stops it lying about the REPORT, and nothing stops a tag
			// lying about itself.
			built := strconv.Quote(img.BuiltBy)
			if img.BuiltBy == "" {
				built = "a billet that did not record itself"
			}

			// EVERY GAP IT HAS, BECAUSE THEY ARE DIFFERENT PROBLEMS. Naming only the
			// oldest would send an operator looking for a Docker problem in an image
			// whose Docker is fine and whose toolcache is absent, and naming only
			// the newest would present a credential exposure as a performance note.
			var gaps []string
			if img.Contract < 1 {
				gaps = append(gaps, "its Docker image store may be the containerd one, "+
					"which makes the cache publish with no images in it so every job re-pulls")
			}
			if img.Contract < 2 {
				gaps = append(gaps, "it carries no toolcache, so every setup-node, setup-go, "+
					"setup-python and setup-java step downloads a runtime that a microVM "+
					"tier of this deployment already has baked in")
			}
			if img.Contract < 3 {
				gaps = append(gaps, "it starts the runner with the registration and the "+
					"cache token in an argument list, which any process in the instance "+
					"can read until the runner starts")
			}
			if img.Contract < 4 {
				gaps = append(gaps, "it was built by billet's own installers rather than "+
					"GitHub's template, so it lacks much of what GitHub's image carries (Rust, "+
					"Swift, Haskell, the browsers among it) and carries the Android SDK, and on "+
					"x64 CodeQL, whatever images.accept says; a rebuild installs only what "+
					"images.accept names, and on arm64 leaves the Android SDK and PyPy out as "+
					"GitHub's arm64 image does")
			}
			missing := strings.Join(gaps, "; ")

			fmt.Fprintf(env.Stdout, "image    %s meets AMI contract %d and this billet wants %d (built by "+
				"%s) — %s; rebuild with `billet ami build`\n",
				img.ImageID, img.Contract, ec2.AMIContract, built, missing)
		default:
			// QUOTED, as the built-by tag is: an operator-editable value printed into
			// a report read as billet's own.
			components := "completed with none of the license-restricted components"
			switch {
			case !img.HasComponents:
				components = "with no record of its components"
			case img.Components != "":
				components = "completed with " + strconv.Quote(img.Components)
			}

			fmt.Fprintf(env.Stdout, "image    %s available (AMI contract %d, %s)\n",
				img.ImageID, img.Contract, components)
		}
	}

	// AND WHAT EACH IMAGE BOOTS ON, against the tiers that name it (ADR-022).
	if err := ec2TierArchMismatch(cfg, images); err != nil {
		return err
	}

	if err := ec2TierGuestOSMismatch(cfg, images); err != nil {
		return err
	}

	// THE SPOT QUEUE, READ WITHOUT CONSUMING: a deployment whose interruption
	// queue is missing or unreadable silently loses every two-minute warning,
	// so the probe is fatal — and it is GetQueueAttributes, never
	// ReceiveMessage, which would consume a real warning some node needed.
	if ec2cfg.Spot {
		arn, err := ec2.CheckInterruptionQueue(ctx, region, creds, ec2cfg.InterruptionQueueURL)
		switch {
		case err == nil:
			fmt.Fprintf(env.Stdout, "spot     interruption queue answers (%s)\n", arn)
		case ec2.QueueProbeInconclusive(err):
			// A fact about the CHECKING identity: a role provisioned before
			// sqs:GetQueueAttributes joined the generated grant refuses this
			// probe while consuming warnings perfectly well.
			fmt.Fprintf(env.Stdout, "spot     queue probe INCONCLUSIVE: %v\n", err)
			fmt.Fprintf(env.Stdout, "         (this identity may not read queue attributes — a role from "+
				"before the probe existed lacks sqs:GetQueueAttributes; regenerate it with "+
				"`billet init iam`)\n")
		default:
			return fmt.Errorf("node.ec2: %w", err)
		}
	}

	// The instance profile a trusted job would carry, three-valued: Missing is
	// a misconfiguration the launch WILL fail on; Unknown means this checking
	// identity may not read IAM, which says nothing about the profile and is
	// reported as exactly that.
	if ec2cfg.InstanceProfile != "" {
		verdict, reason, err := ec2.CheckInstanceProfile(ctx, region, iamEndpointOverride, creds,
			ec2cfg.InstanceProfile)
		switch {
		case err != nil:
			fmt.Fprintf(env.Stdout, "profile  %s UNVERIFIED: %v\n", ec2cfg.InstanceProfile, err)
		case verdict == ec2.ProfileFound:
			fmt.Fprintf(env.Stdout, "profile  %s exists\n", ec2cfg.InstanceProfile)
		case verdict == ec2.ProfileMissing:
			return fmt.Errorf("node.ec2.instance_profile %q does not exist in this account (%s); "+
				"a trusted job's launch will fail on it", ec2cfg.InstanceProfile, reason)
		default:
			fmt.Fprintf(env.Stdout, "profile  %s could not be checked (%s) — this says the CHECKING identity "+
				"may not read IAM, not that the profile is wrong. billet's own generated node "+
				"policy deliberately grants no iam:GetInstanceProfile; run check with operator "+
				"credentials to verify the profile\n", ec2cfg.InstanceProfile, reason)
		}
	}

	if err := probeCacheBucket(ctx, env, cfg, creds, bundle); err != nil {
		return err
	}

	if !authorize {
		fmt.Fprintf(env.Stdout, "         (launch authority not checked — pass --authorize to dry-run "+
			"RunInstances; a DryRun has no side effect)\n")

		return nil
	}

	return ec2Authorize(ctx, env, cfg, ec2cfg, creds, bundle, images)
}

// hasEC2Tier reports whether any tier in this file can run on the ec2 provider — a
// fleet node file has none, because its tiers live on the control plane.
func hasEC2Tier(cfg *config.Config) bool {
	for i := range cfg.Tiers {
		if cfg.Tiers[i].AcceptsProvider(config.ProviderEC2) {
			return true
		}
	}

	return false
}

func ec2Authorize(
	ctx context.Context, env cli.Env, cfg *config.Config, ec2cfg config.EC2Config, creds awscreds.Source,
	bundle *wirecert.Bundle, images []ec2.ImageInfo,
) error {
	// THE PROBE MUST TAG AS THIS DEPLOYMENT, or a per-deployment IAM policy — which
	// conditions ec2:CreateTags on the exact sh.billet.owner value — refuses the
	// launch's TagSpecification and the dry-run fails as UnauthorizedOperation
	// against the very policy `billet init iam` generates. The real launch tags with
	// the deployment id, so the probe must too. Peek, never mint: a diagnostic must
	// not create an identity.
	owner, err := app.AuthorizeOwner(cfg, bundle)
	if err != nil {
		return fmt.Errorf("node.ec2: %w", err)
	}

	if owner == "" {
		fmt.Fprintf(env.Stdout, "         (launch authority not checked — this deployment's identity is not "+
			"known here yet, so a dry-run cannot tag as a per-deployment IAM policy requires; "+
			"enroll this node, or run `billet server` once to mint it, then re-run with "+
			"--authorize)\n")

		return nil
	}

	p, err := ec2.New(owner, ec2cfg, ec2.WithCredentials(creds))
	if err != nil {
		return fmt.Errorf("node.ec2: %w", err)
	}

	available := make(map[string]bool)
	for _, img := range images {
		if img.Found && img.State == "available" {
			available[img.ImageID] = true
		}
	}

	fatal := false
	verdicts := 0 // dry-runs that reached a permission answer (authorized or not)
	probed := 0
	skipped := 0      // ec2 tiers deliberately not probed (untrusted with no network)
	unresolvable := 0 // ec2 tiers whose AMI is not resolvable yet
	seen := make(map[string]bool)

	// Dry-run every launchable combination the config expresses: each ec2 tier's
	// AMI, on the network its trust selects (a trusted launch also exercises
	// iam:PassRole when an instance profile is configured), at the tier's disk, for
	// every declared shape that fits the tier — the same fallback set a real launch
	// walks. Identical requests are asked once.
	for i := range cfg.Tiers {
		t := &cfg.Tiers[i]
		if !t.AcceptsProvider(config.ProviderEC2) {
			continue
		}

		trust := provider.TrustUntrusted
		if t.Trust.Effective() == config.WorkloadTrusted {
			trust = provider.TrustTrusted
		}

		// BOTH blockers are evaluated independently, because ONE tier can carry both
		// — an unresolvable AMI AND an untrusted trust with no untrusted network. If
		// the AMI check short-circuited first, that tier would count only as an AMI
		// problem and the summary would suppress the network remedy the operator also
		// needs. Each blocker prints its own line and bumps its own counter.
		amiBad := !available[t.ImageFor(config.ProviderEC2)]

		// An untrusted launch the node itself would REFUSE (no untrusted network) is
		// not a launch to prove: probing it would put the request on the VPC default
		// security group, so AWS answers about a launch billet never sends — a
		// misleading authorized, or a fatal false NOT-AUTHORIZED against a policy
		// scoped to the untrusted groups. Mirror ec2.Accepts.
		netBad := trust == provider.TrustUntrusted && len(ec2cfg.UntrustedSecurityGroupIDs) == 0

		if netBad {
			fmt.Fprintf(env.Stdout, "authz    %s runs untrusted work but node.ec2.untrusted_security_group_ids "+
				"is empty — the node refuses it, so its launch is not probed\n", t.Label)
			skipped++
		}
		if amiBad {
			unresolvable++ // the image probes above already named it as unresolvable
		}
		if amiBad || netBad {
			continue
		}

		ami := t.ImageFor(config.ProviderEC2)

		for _, shape := range ec2cfg.InstanceTypes {
			if shape.VCPU < t.VCPU || shape.Memory < t.Memory {
				continue // the launch would never pick a shape too small for the tier
			}

			key := ami + "|" + trustName(trust) + "|" + shape.Type + "|" +
				strconv.FormatInt(int64(t.Disk), 10)
			if seen[key] {
				continue
			}
			seen[key] = true

			probed++

			res, err := p.DryRunLaunch(ctx, ami, trust, shape, t.Disk)
			if err != nil {
				return fmt.Errorf("node.ec2: dry-run launch %s on %s: %w", t.Label, shape.Type, err)
			}

			hard, verdict := reportAuthz(env,
				fmt.Sprintf("launch %s on %s (%s)", t.Label, shape.Type, trustName(trust)), res)
			fatal = hard || fatal
			if verdict {
				verdicts++
			}
		}
	}

	switch {
	case probed == 0 && !hasEC2Tier(cfg):
		// A fleet node file: its tiers and AMIs live on the control plane, so there
		// is nothing here to dry-run. Launch authority is genuinely unproven — said,
		// not misdirected to `billet ami build`.
		fmt.Fprintf(env.Stdout, "         (launch authority not checked — this file declares no ec2 tiers, so "+
			"there is no launch to dry-run; a fleet node's tiers live on the control plane)\n")
	case probed == 0 && skipped > 0 && unresolvable == 0:
		// EVERY ec2 tier was SKIPPED (untrusted with no untrusted network), none
		// blocked by an AMI — the skip lines above already said why, so do not
		// misdirect to `billet ami build`.
		fmt.Fprintf(env.Stdout, "         (launch authority not checked — every ec2 tier was skipped above; "+
			"give them an untrusted network to probe)\n")
	case probed == 0 && skipped > 0:
		// A MIX: some tiers skipped for a missing network, some for an unresolvable
		// AMI. Name BOTH remedies rather than misattributing one cause to all.
		fmt.Fprintf(env.Stdout, "         (launch authority not checked — no ec2 tier could be dry-run: build "+
			"the AMIs named above (`billet ami build`) and give untrusted tiers a network)\n")
	case probed == 0:
		fmt.Fprintf(env.Stdout, "authz    no ec2 tier has a resolvable AMI to dry-run a launch with; build one "+
			"with `billet ami build`\n")
	case verdicts == 0:
		// Every dry-run was refused before AWS reached a permission answer (a shape
		// not offered in the zone, say), so launch authority is still unproven — said
		// rather than passing silently as if it had been checked.
		fmt.Fprintf(env.Stdout, "         (launch authority still unproven — every dry-run was refused for a "+
			"non-permission reason before AWS reached an authorization verdict)\n")
	}

	fmt.Fprintf(env.Stdout, "         (ec2:TerminateInstances cannot be dry-run — it validates the instance id "+
		"before the permission verdict, so it needs a real instance; grant it alongside "+
		"RunInstances)\n")

	if fatal {
		return errors.New("node.ec2: the ec2 role is NOT authorized for a launch it will need, " +
			"so jobs would be admitted and then fail — the runtime IAM policy is incomplete. " +
			"`billet init iam` prints exactly what it needs")
	}

	return nil
}

// trustName is the human word for a trust class, for the authz report lines.
func trustName(trust provider.TrustClass) string {
	if trust == provider.TrustTrusted {
		return "trusted"
	}

	return "untrusted"
}

// reportAuthz prints one dry-run outcome and returns (hard, verdict): whether it is
// a hard failure, and whether it reached a permission verdict at all (authorized or
// not).
func reportAuthz(env cli.Env, what string, res ec2.DryRunResult) (bool, bool) {
	switch res.Outcome {
	case ec2.DryRunUnauthorized:
		fmt.Fprintf(env.Stdout, "authz    %s: NOT AUTHORIZED (%s)\n", what, res.Code)

		return true, true
	case ec2.DryRunAuthorized:
		fmt.Fprintf(env.Stdout, "authz    %s: authorized\n", what)

		return false, true
	default:
		// DryRunInconclusive: AWS refused before it reached the permission answer —
		// a shape not offered in the zone, an invalid parameter. NOT a permission
		// verdict, so it is neither a pass nor a fail, and the caller reports that
		// nothing was proved if every probe landed here.
		fmt.Fprintf(env.Stdout, "authz    %s: inconclusive (%s — refused before a permission verdict)\n",
			what, res.Code)

		return false, false
	}
}

// distinctEC2TierAMIs is the set of AMIs the ec2 tiers in this file name, in
// first-seen order.
func distinctEC2TierAMIs(cfg *config.Config) []string {
	seen := make(map[string]bool)

	var amis []string
	for i := range cfg.Tiers {
		t := &cfg.Tiers[i]
		if !t.AcceptsProvider(config.ProviderEC2) {
			continue
		}

		ami := t.ImageFor(config.ProviderEC2)
		if ami == "" || seen[ami] {
			continue
		}

		seen[ami] = true
		amis = append(amis, ami)
	}

	return amis
}

// checkFirecrackerHost proves this machine can act on its microVM configuration.
//
// THE SAME DISTINCTION github.ReadPrivateKeyFile AND checkEC2Credentials MAKE. Config
// validation proves the block is coherent; it cannot prove firecracker is
// installed, that /dev/kvm can be opened, that the jail account exists or that the
// bridge does. A node that is wrong about any of those validates perfectly and
// then fails on the first job of the day.
//
// FATAL, because only a firecracker node reaches here, so this file describes a
// machine that is meant to run jobs and cannot. Reporting it and exiting zero would
// make `billet check` say a host is fine when nothing on it can launch.
//
// AND WITH node.monitoring, a host that cannot prove the jailer can account each
// microVM's memory and io is refused, as the node itself refuses to start on it.
// opts are added after the node's own, for a check of a staged host.
func checkFirecrackerHost(ctx context.Context, env cli.Env, cfg *config.Config, opts ...firecracker.Option) error {
	// A PROVIDER BUILT PURELY TO ASK, so the preflight exercises the constructor an
	// operator's node will use — including the two rules that are easiest to get
	// wrong and invisible afterwards: which directory the jailer will name after
	// this binary, and whether a socket under it would fit in a unix address.
	//
	// The storage is not consulted here; checkCephCluster does that on its own, and
	// a nil disk would make this refuse for the wrong reason.
	p, err := firecracker.New(deploymentid.Preflight, *cfg.Node.Firecracker, noRootDisk{},
		append(app.FirecrackerOptions(cfg), opts...)...)
	if err != nil {
		return err
	}

	// BEFORE THE HOST'S OWN CHECKS, because New has already read the answer and
	// nothing below changes it: a node with node.monitoring refuses to start on
	// this host whatever else is true of it. The line it would have printed
	// below is printed here, so both controllers' states are still read out.
	if err := p.RequireJobAccounting(); err != nil {
		fmt.Fprintf(env.Stdout, "microvm  %s\n", p.Accounting().Summary())

		return err
	}

	report, err := p.CheckHost(ctx, needsFirecrackerRootResize(cfg))
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "microvm  %s, %s\n", report.Firecracker, report.Jailer)
	fmt.Fprintf(env.Stdout, "         jails in %s, one uid per guest from %d (%d available)\n",
		report.JailDir, report.JailUIDMin, report.JailUIDCount)

	if err := checkJailUIDs(env, cfg, jailuid.Host()); err != nil {
		return err
	}

	untrusted := "untrusted work will be refused: no untrusted_bridge"
	if report.UntrustedBridge != "" {
		untrusted = "untrusted work runs on " + report.UntrustedBridge
	}

	fmt.Fprintf(env.Stdout, "         guests on %s; %s\n", report.Bridge, untrusted)
	fmt.Fprintf(env.Stdout, "         %s\n", report.Accounting.Summary())

	// A SUSPENDED WORKSPACE'S ENCRYPTED SCRATCH (#514), SAID AND NEVER FATAL: a host without it
	// suspends nothing, and refuses a suspend before it touches the guest.
	fmt.Fprintf(env.Stdout, "         %s\n", scratchSummary(p.ScratchReady()))

	// THE SUSPENSIONS IT HOLDS (#514 (e)), SAID AND NEVER FATAL: one captured under another Firecracker,
	// kernel or CPU cannot resume here, which the role refuses to cause where it links Firecracker.
	fmt.Fprintf(env.Stdout, "         %s\n", heldSummary(p.HeldDrift()))

	// A VMM WHOSE JAIL IS GONE (#1212), SAID AND NEVER FATAL: what it holds stays charged until it ends.
	fmt.Fprintf(env.Stdout, "         %s\n", withoutJailSummary(p.VMMsWithoutJail()))

	// SAID, BECAUSE THE CHECK IS NARROWER THAN IT LOOKS. Opening /dev/kvm says
	// nothing about the jailer's ability to chroot, mknod or place a cgroup, all of
	// which need root — and an operator who reads "ok" and then watches every
	// launch fail has been misled by this line.
	fmt.Fprintf(env.Stdout, "         (read only — launching also needs root, to chroot, to create the root "+
		"disk's device node inside the jail, and to attach a tap to the bridge)\n")

	if err := checkEgress(ctx, env, cfg); err != nil {
		return err
	}

	if err := judgeWorkspaceRouting(env, *cfg.Node.Firecracker, hostRoutingReads(ctx)); err != nil {
		return err
	}

	// THE GUEST BRIDGES' WAY OUT (GHSA-7m25), SAID AND NEVER FATAL, as the node never refuses a launch on it.
	exits, exitsErr := p.CheckBridgeExit(ctx)
	sayBridgeExit(env, *cfg.Node.Firecracker, exits, exitsErr)

	return checkRootPool(ctx, env, cfg, thinpool.Exec, isRoot(), hostRootPoolOps)
}

// sayBridgeExit says how each guest bridge's forwarded packets leave the host (GHSA-7m25): routed by main
// or nowhere, never by a device that is not Ethernet but main's own default's, or by the host's own
// routing as asked; and WARNING what of that is not as the node keeps it, or what of main's way out a
// guest is not given.
func sayBridgeExit(env cli.Env, fc config.FirecrackerConfig, report firecracker.BridgeExitReport, err error) {
	if fc.Bridge != "" && fc.BridgeRouting == config.BridgeRoutingHost {
		fmt.Fprintf(env.Stdout, "bridges  guests on %s leave by this host's own routing, as "+
			"node.firecracker.bridge_routing asks\n", fc.Bridge)
	}

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "bridges  WARNING: whether guests on the bridges leave only by the main table could "+
			"not be told: %v\n", err)

		return
	case report.Note != "":
		fmt.Fprintf(env.Stdout, "bridges  WARNING: %s\n", report.Note)
	}

	// MAIN'S OWN DEFAULT DEVICES, which the drop lets out, said where one is not Ethernet.
	if !report.Ethernet && len(report.Through) > 0 {
		fmt.Fprintf(env.Stdout, "bridges  the main table's default route leaves by %s, this host's own way out, "+
			"which guests on the bridges are let out by too\n", strings.Join(report.Through, ", "))
	}

	// NOT ETHERNET BUT MAIN'S OWN, where main's default is a tunnel: said in every line.
	never := "never by a device that is not Ethernet"
	if !report.Ethernet && len(report.Through) > 0 {
		never += " but main's own (" + strings.Join(report.Through, ", ") + ")"
	}

	neverLeave := "never leave by" + strings.TrimPrefix(never, "never by")

	for _, bridge := range report.Bridges {
		route, read := report.Routed[bridge]

		switch {
		case report.DropErr != nil:
			fmt.Fprintf(env.Stdout, "bridges  WARNING: whether a drop keeps guests on %s from leaving by a device "+
				"that is not Ethernet could not be told: %v\n", bridge, report.DropErr)
		case !report.Dropped:
			fmt.Fprintf(env.Stdout, "bridges  WARNING: no drop keeps guests on %s from leaving by a device that is "+
				"not Ethernet, or not as billet writes it; the node writes it at its start, each launch and each "+
				"sweep\n", bridge)
		case !read:
			fmt.Fprintf(env.Stdout, "bridges  WARNING: how guests on %s are routed could not be told (%v); they "+
				"%s\n", bridge, report.NetworksErr, neverLeave)
		case !route.Routed && route.Blocked != "":
			fmt.Fprintf(env.Stdout, "bridges  WARNING: guests on %s are not routed by the main table, since %s; "+
				"they %s\n", bridge, route.Blocked, neverLeave)
		case !route.Routed:
			fmt.Fprintf(env.Stdout, "bridges  WARNING: guests on %s are not routed by the main table until the node "+
				"puts its rules in place; they %s\n", bridge, neverLeave)
		default:
			fmt.Fprintf(env.Stdout, "bridges  guests on %s leave by the main table alone, and %s\n", bridge, never)
		}
	}
}

// routingReads is what judgeWorkspaceRouting reads of this host: billet's policy rules, how the main
// table leaves it, and which table its own routing reaches each of its storage networks by (#2088).
type routingReads struct {
	rules         func() (egress.RouteRules, error)
	exit          func() (egress.MainExit, error)
	storage       func() (map[netip.Addr]string, error)
	storageTables func() ([]string, error)
	narrow        func() ([]netip.Prefix, error)
}

// hostRoutingReads reads them from this host: the kernel over rtnetlink, the guard's storage set, and
// `ip route get`.
func hostRoutingReads(ctx context.Context) routingReads {
	return routingReads{
		rules:         egress.ReadRouteRules,
		exit:          egress.ReadMainExit,
		storageTables: func() ([]string, error) { return egress.ReadStorageTables(ctx) },
		narrow:        egress.ReadNarrowRoutes,
		storage: func() (map[netip.Addr]string, error) {
			addrs, err := egress.ReadStorageAddresses(ctx)
			if err != nil {
				return nil, err
			}

			out := make(map[netip.Addr]string, len(addrs))

			for _, a := range addrs {
				listing, err := exec.CommandContext(ctx, "ip", "-4", "-j", "route", "get", a.String()).Output() //nolint:gosec // G204: a fixed command given one address billet parsed
				if err != nil {
					return nil, fmt.Errorf("ask this host's route to %s: %w", a, err)
				}

				if out[a], err = workspacenet.RouteGetTable(listing); err != nil {
					return nil, err
				}
			}

			return out, nil
		},
	}
}

// judgeWorkspaceRouting says how a guest in a namespace of its own leaves this host (#2088). Routed by
// main, it FAILS where the node would not route it so (another policy rule decides first, the rules
// cannot be read, a storage network the host reaches by another table) and where main's default route
// leaves by no Ethernet device, since the host's rules then refuse every such guest's packet a way out.
// Billet's rules not yet there, or for another range than this node's, are the node's to put in place,
// said as such. Routed by the host, billet's rules left from an earlier routing are said, never fatal: the
// node takes them away once no guest's own rules may still be main's.
func judgeWorkspaceRouting(env cli.Env, fc config.FirecrackerConfig, read routingReads) error {
	r, rulesErr := read.rules()

	if fc.WorkspaceRouting != config.WorkspaceRoutingMain {
		// BILLET'S UNREACHABLE RULE WITHOUT ITS LOOKUP answers every guest in a namespace unreachable.
		if rulesErr == nil && r.Unreachable && !r.Main {
			return fmt.Errorf("billet's policy rule answering %s unreachable is here without its lookup of main, so "+
				"guests in namespaces of their own reach nothing; the node takes it away at its next write, and "+
				"launches none until it has", r.Source)
		}

		if rulesErr == nil && (r.Main || r.Unreachable) {
			fmt.Fprintf(env.Stdout, "routing  guests in namespaces of their own leave by this host's policy "+
				"routing; billet's rules for routing them by main are still here, and the node takes them away\n")
		}

		return nil
	}

	pool, err := config.ParseWorkspaceNetwork(fc.WorkspaceNetwork)
	if err != nil {
		return fmt.Errorf("node.firecracker.workspace_routing is main, and node.firecracker.workspace_network "+
			"names no range to route: %w", err)
	}

	var errs []error

	switch {
	case rulesErr != nil:
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and this host's policy rules "+
			"could not be read: %w", rulesErr))
	case r.Blocked != "":
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and %s, so the node adds "+
			"none of billet's policy rules and refuses to launch a guest in a namespace of its own", r.Blocked))
	case r.Source.IsValid() && r.Source != pool.Masked():
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and billet's policy rules route "+
			"%s, a range given before, not %s: the node replaces them only once no guest in a namespace of its own "+
			"runs, and launches none until then", r.Source, pool.Masked()))
	case r.Proved() && r.Source == pool.Masked():
		fmt.Fprintf(env.Stdout, "routing  guests in namespaces of their own leave by the main table alone: "+
			"billet's policy rules route %s by main or nowhere\n", pool.Masked())
	default:
		fmt.Fprintf(env.Stdout, "routing  guests in namespaces of their own leave by the main table alone once "+
			"the node puts billet's policy rules for %s in place\n", pool.Masked())
	}

	switch tables, err := read.storage(); {
	case err != nil:
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and how this host reaches its "+
			"storage network could not be read: %w", err))
	default:
		for a, table := range tables {
			if table != "main" && table != "local" {
				errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and this host reaches "+
					"its storage network at %s by table %s, not main, so a guest routed by main would not reach it",
					a, table))
			}
		}
	}

	switch others, err := read.storageTables(); {
	case err != nil:
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and what routes into this "+
			"host's storage network could not be read: %w", err))
	case len(others) > 0:
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and %s routes into this host's "+
			"storage network otherwise than main does, so a guest routed by main would not reach all of it as the "+
			"host does", others[0]))
	}

	// WHAT A GUEST ROUTED BY MAIN IS REFUSED, read as the node reads it at a launch.
	if _, err := read.narrow(); err != nil {
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and which networks a guest "+
			"routed by main is refused could not be read: %w", err))
	}

	e, err := read.exit()

	switch why := e.Fit(); {
	case err != nil:
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and how the main table "+
			"leaves this host could not be read: %w", err))
	case why != "":
		errs = append(errs, fmt.Errorf("node.firecracker.workspace_routing is main, and %s", why))
	default:
		fmt.Fprintf(env.Stdout, "         the main table's default route leaves by %s\n", strings.Join(e.Devices, ", "))
	}

	return errors.Join(errs...)
}

// checkEgress says whether this host can enforce a tier's allowlist and record the
// names its guests resolve. A host that cannot only fails the check when a tier here
// asks for a list: names are best effort, and a node with neither runs as it did.
func checkEgress(ctx context.Context, env cli.Env, cfg *config.Config) error {
	return checkEgressWith(ctx, env, cfg, egressReads{
		check: egress.Check, look: egress.LookAtExclusion, foreign: egress.ForeignRules,
		lastGuests: egress.LastOwnersGuests, record: egress.CheckHolderRecord,
	})
}

// egressReads are what checkEgress reads of this host, each changing nothing: the egress
// package's own, which a test steers.
type egressReads struct {
	check      func(context.Context) error
	look       func() (egress.ExclusionState, error)
	foreign    func(context.Context, string) ([]egress.ForeignRule, error)
	lastGuests func(egress.Holder) ([]egress.ForeignRule, error)
	record     func(string) error
}

// checkEgressWith is checkEgress over reads.
func checkEgressWith(ctx context.Context, env cli.Env, cfg *config.Config, reads egressReads) error {
	capable := judgeEgress(env, cfg, reads.check(ctx))

	// WHO OWNS THE TABLES IS SAID EITHER WAY: a host that cannot apply a list now may be
	// one whose owner is the reason.
	var owned egressOwnership

	owned.state, owned.stateErr = reads.look()
	owned.foreign, owned.foreignErr = reads.foreign(ctx, app.EgressStateDir(cfg))

	own, err := filepath.Abs(app.EgressStateDir(cfg))
	if err != nil {
		own = app.EgressStateDir(cfg)
	}

	if last := owned.state.Last; owned.stateErr == nil && !owned.state.Held && last.StateDir != "" &&
		!last.Names(own) {
		owned.lastGuests, owned.lastErr = reads.lastGuests(last)
	}

	// THE BOUND A NODE'S START APPLIES TO ITS RECORD, so a state directory too long to name
	// there fails here and not at the start (#1297).
	owned.recordErr = reads.record(own)

	return errors.Join(capable, judgeEgressOwner(env, cfg, owned))
}

// egressOwnership is what a look at this network namespace's egress tables found,
// changing nothing (#1197): who owns them, and the guests whose rules this node's state
// directory holds no record of.
type egressOwnership struct {
	state      egress.ExclusionState
	stateErr   error
	foreign    []egress.ForeignRule
	foreignErr error
	// lastGuests are the guests the last owner, another node, holds a record of while
	// nobody holds the tables: a flush empties the tables of them, never its records.
	lastGuests []egress.ForeignRule
	lastErr    error
	// recordErr says this node's state directory is one the exclusion's record cannot name,
	// so its egress host would never take the tables.
	recordErr error
}

// judgeEgressOwner says who owns this network namespace's egress tables and which rules
// this node holds no record of, failing the check, as a host that cannot apply a list
// does, where a tier has a list and this node would not own the tables: another node owns
// them, a running guest of another node's still holds rules there while nobody does, or
// either could not be told.
func judgeEgressOwner(env cli.Env, cfg *config.Config, owned egressOwnership) error {
	// AS THE RECORD NAMES IT: absolutely.
	own := app.EgressStateDir(cfg)
	if abs, err := filepath.Abs(own); err == nil {
		own = abs
	}

	var refused []error

	switch {
	case owned.stateErr != nil:
		refused = append(refused, fmt.Errorf("who owns this network namespace's egress tables could not be told: %w",
			owned.stateErr))
		fmt.Fprintf(env.Stdout, "         who owns this network namespace's egress tables could not be told: %v\n",
			owned.stateErr)
	case !owned.state.Held && owned.state.Last.Names(own):
		fmt.Fprintf(env.Stdout, "         no node owns this network namespace's egress tables now, and this one "+
			"owned them last, so it takes them back whatever runs\n")
	case !owned.state.Held:
		fmt.Fprintf(env.Stdout, "         no node owns this network namespace's egress tables now\n")
	case owned.state.Holder.Names(own):
		fmt.Fprintf(env.Stdout, "         this node owns this network namespace's egress tables (%s)\n",
			owned.state.Holder)
	default:
		another := fmt.Errorf("%w: %s, not this node's %s", egress.ErrExclusionHeld, owned.state.Holder, own)
		refused = append(refused, another)
		fmt.Fprintf(env.Stdout, "         another node owns this network namespace's egress tables, so this one "+
			"applies no list and records no names while it does: %v\n", another)
	}

	// A NODE THAT DOES NOT OWN THE TABLES TAKES THEM ONLY ONCE NO GUEST OF ANOTHER'S HOLDS
	// AN INTERFACE THERE, and one that does refuses an attach on such an interface.
	mine := owned.stateErr == nil && ((owned.state.Held && owned.state.Holder.Names(own)) ||
		(!owned.state.Held && owned.state.Last.Names(own)))

	if owned.recordErr != nil {
		refused = append(refused, owned.recordErr)
		fmt.Fprintf(env.Stdout, "         this node could not take the egress tables: %v\n", owned.recordErr)
	}

	if owned.foreignErr != nil {
		refused = append(refused, fmt.Errorf("which guests' rules this node holds no record of could not be told: %w",
			owned.foreignErr))
		fmt.Fprintf(env.Stdout, "         which guests' rules this node holds no record of could not be told: %v\n",
			owned.foreignErr)
	}

	for _, r := range owned.foreign {
		switch {
		case r.RecordErr != nil && !mine:
			// THIS ONE RULE COULD NOT BE TOLD (#1297): a takeover judges it as another's, by its
			// device, and an owner refuses an attach on its name and applies lists on every other.
			fmt.Fprintf(env.Stdout, "         %s carries the rules of %s, whose record here could not be read: %v\n",
				r.Interface, r.Key, r.RecordErr)

			switch {
			case r.PresentErr != nil:
				refused = append(refused, fmt.Errorf("whether a device holds %s, which carries the rules of %s "+
					"whose record could not be read, could not be told: %w", r.Interface, r.Key,
					errors.Join(r.PresentErr, r.RecordErr)))
			case r.Present:
				refused = append(refused, fmt.Errorf("%w: %s on %s, whose record could not be read: %w",
					egress.ErrTablesInUse, r.Key, r.Interface, r.RecordErr))
			}
		case r.RecordErr != nil:
			fmt.Fprintf(env.Stdout, "         %s carries the rules of %s, whose record here could not be read, so a "+
				"launch given that name is refused: %v\n", r.Interface, r.Key, r.RecordErr)
		case r.PresentErr != nil:
			// A TAKEOVER'S FAILURE, never an owner's: an owner keeps the name refused and applies
			// lists on every other.
			if !mine {
				refused = append(refused, fmt.Errorf("whether a device holds %s, which carries the rules of %s, "+
					"could not be told: %w", r.Interface, r.Key, r.PresentErr))
			}

			fmt.Fprintf(env.Stdout, "         %s carries the rules of %s, which %s holds no record of, and whether "+
				"a device holds it could not be told: %v\n", r.Interface, r.Key, own, r.PresentErr)
		case r.Present:
			if !mine {
				refused = append(refused, fmt.Errorf("%w: %s on %s", egress.ErrTablesInUse, r.Key, r.Interface))
			}

			fmt.Fprintf(env.Stdout, "         %s carries the rules of %s, which %s holds no record of, and a device "+
				"holds it: perhaps another node's running guest; a node that does not own the tables waits for it "+
				"to end, and a launch given that name is refused while it runs\n", r.Interface, r.Key, own)
		default:
			fmt.Fprintf(env.Stdout, "         %s carries the rules of %s, which %s holds no record of, and no "+
				"device holds it: the node that owns the tables takes them off\n", r.Interface, r.Key, own)
		}
	}

	if owned.lastErr != nil {
		refused = append(refused, fmt.Errorf("which guests the last owner, %s, holds a record of could not be "+
			"told: %w", owned.state.Last.StateDir, owned.lastErr))
		fmt.Fprintf(env.Stdout, "         which guests the last owner, %s, holds a record of could not be told: %v\n",
			owned.state.Last.StateDir, owned.lastErr)
	}

	for _, g := range owned.lastGuests {
		switch {
		case g.PresentErr != nil:
			refused = append(refused, fmt.Errorf("whether a device holds %s, the last owner's guest %s's, could "+
				"not be told: %w", g.Interface, g.Key, g.PresentErr))
			fmt.Fprintf(env.Stdout, "         %s, the last owner's guest %s's, may still be a device: %v\n",
				g.Interface, g.Key, g.PresentErr)
		case g.Present:
			refused = append(refused, fmt.Errorf("%w: %s on %s, of which %s holds a record", egress.ErrTablesInUse,
				g.Key, g.Interface, owned.state.Last.StateDir))
			fmt.Fprintf(env.Stdout, "         %s is still a device of %s, a guest the last owner, %s, holds a "+
				"record of: this node waits for it to end\n", g.Interface, g.Key, owned.state.Last.StateDir)
		}
	}

	if len(refused) == 0 {
		return nil
	}

	for i := range cfg.Tiers {
		if cfg.Tiers[i].NeedsEgressAwareNode() {
			return fmt.Errorf("tier %q has an allowlist and this node would not own this host's egress tables: %w",
				cfg.Tiers[i].Label, errors.Join(refused...))
		}
	}

	return nil
}

// judgeEgress is checkEgress given what the host answered.
func judgeEgress(env cli.Env, cfg *config.Config, err error) error {
	if err == nil {
		fmt.Fprintf(env.Stdout, "egress   a tier's allowlist can be enforced and guests' names recorded\n")

		return nil
	}

	fmt.Fprintf(env.Stdout, "egress   a tier's allowlist cannot be enforced here, and guests' names are not "+
		"recorded: %v\n", err)

	for i := range cfg.Tiers {
		if cfg.Tiers[i].NeedsEgressAwareNode() {
			return fmt.Errorf("tier %q has an allowlist and this host cannot apply one: %w", cfg.Tiers[i].Label, err)
		}
	}

	return nil
}

// needsFirecrackerRootResize reports whether this deployment can send a tier
// with an explicit root capacity to this backend. A zero-disk catalogue keeps the
// image default and must not acquire resize2fs as a preflight dependency.
func needsFirecrackerRootResize(cfg *config.Config) bool {
	for i := range cfg.Tiers {
		tier := &cfg.Tiers[i]
		if tier.Disk > 0 && tier.AcceptsProvider(config.ProviderFirecracker) {
			return true
		}
	}

	return false
}

// checkTartHost proves this machine can act as a tart node.
//
// FATAL for the firecracker preflight's reason: only a tart node reaches here,
// so a failure describes a machine that is meant to run jobs and cannot, and
// reporting it while exiting zero would make `billet check` say a host is fine
// when nothing on it can launch.
func checkTartHost(ctx context.Context, env cli.Env, cfg *config.Config, skipNetwork bool) error {
	var tartCfg config.TartConfig
	if cfg.Node.Tart != nil {
		tartCfg = *cfg.Node.Tart
	}

	// Normalized so what is REPORTED is what a launch would use. Load already
	// did this for a config read from a file; doing it again costs nothing and
	// keeps the report honest for one built any other way.
	tartCfg.Normalize()

	// THE ACCOUNT'S DEFAULT STORE, as the node's start reads it, so what the check says a first start would
	// refuse is what it would (#1460); an account whose home cannot be looked up is said so below.
	opts := []tart.Option{tart.WithConfig(tartCfg)}

	accountHome, homeErr := tart.AccountHome()
	if homeErr == nil {
		opts = append(opts, tart.WithDefaultStore(tart.AccountDefaultStore(accountHome)),
			tart.WithAccountLock(tart.AccountStoreLock(accountHome)))
	}

	p, err := tart.New(deploymentid.Preflight, opts...)
	if err != nil {
		return err
	}

	report, err := p.CheckHost(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "tart     %s, %d local VMs\n", report.Version, report.VMs)

	// WHERE THE STORE IS, AND WHAT IT WEARS (#1460): every image, clone and job's disk is written there.
	switch {
	case report.StoreMount != "":
		fmt.Fprintf(env.Stdout, "         volume   %s on %s, an APFS volume of its own with ownership on "+
			"(node.tart.storage_dir)\n", report.Store, report.StoreMount)
	case report.StoreOnBootVolume:
		fmt.Fprintf(env.Stdout, "         volume   %s is on the boot volume, whose disk cannot be replaced; "+
			"node.tart.storage_dir puts the store on an external APFS volume, whose ownership is turned on first "+
			"with `sudo diskutil enableOwnership <volume>`\n", report.Store)
	}

	// WHETHER THE NODE WOULD START ON THIS STORE (#1460), read and changing nothing: a node refuses any store
	// but the one it recorded, and the line names the command that moves it. Said, not failed, since a move is
	// made with the node stopped, after this check.
	switch problem, err := p.StoreRecordProblem(ctx, cfg.Node.StateDir); {
	case homeErr != nil:
		fmt.Fprintf(env.Stdout, "         record   could not tell whether the node would start on %s: %v\n",
			report.Store, homeErr)
	case err != nil:
		fmt.Fprintf(env.Stdout, "         record   could not tell whether the node would start on %s: %v\n",
			report.Store, err)
	case problem != "":
		fmt.Fprintf(env.Stdout, "         record   %s\n", problem)
	}

	// SAID EVERY TIME, like softnet's grant. Which billets serialize against each
	// other is decided by TART_HOME, so two processes that disagree about the
	// store take different locks and exclude nothing — printing the path is what
	// makes that a comparison an operator can make rather than an inference.
	//
	// AND AN UNPROVED LOCK IS NOT REPORTED AS A PROVED ONE. A held lock is what a
	// busy node looks like and also what a wedged store looks like, so the line
	// says which of the two billet established.
	if report.StoreLockProved {
		fmt.Fprintf(env.Stdout, "         store    %s serializes every lease-name rename and delete\n",
			report.StoreLock)
	} else {
		fmt.Fprintf(env.Stdout, "         store    %s NOT PROVED: %s\n",
			report.StoreLock, report.StoreLockWhy)
	}

	// SAID EVERY TIME, not only when broken. softnet's grant is host
	// provisioning that survives nothing — `brew upgrade softnet` replaces the
	// binary and resets its ownership — so an operator has to be able to see its
	// state on an ordinary check rather than discover it on the first untrusted
	// job of the day.
	switch {
	case report.Softnet.GrantConfigured && report.Softnet.Why == "":
		// NOT "isolation available": the check proves a setuid bit and an owner,
		// which says softnet could start and nothing about what its policy then
		// permits. Only a probe from inside a guest can say that.
		fmt.Fprintf(env.Stdout, "         softnet  %s: setuid-root grant configured\n", report.Softnet.Path)
	case report.Softnet.GrantConfigured:
		fmt.Fprintf(env.Stdout, "         softnet  %s: grant configured, but it %s\n",
			report.Softnet.Path, report.Softnet.Why)
	case report.Softnet.Path != "":
		fmt.Fprintf(env.Stdout, "         softnet  %s %s\n", report.Softnet.Path, report.Softnet.Why)
	default:
		fmt.Fprintf(env.Stdout, "         softnet  %s\n", report.Softnet.Why)
	}

	if report.Softnet.Path != "" && !report.Softnet.HostBlockSupported {
		fmt.Fprintf(env.Stdout, "         softnet  %s\n", report.Softnet.HostBlockWhy)
	}

	// WHAT THIS NODE WILL DO WITH A FORK'S PULL REQUEST, in one line, because the
	// answer is a decision the operator made in config and not a property of the
	// host — and a node that silently ran untrusted work on the default NAT
	// would look exactly like one that refused it.
	switch {
	case tartCfg.UntrustedIsolation == "":
		fmt.Fprintf(env.Stdout, "         untrusted work will be refused: node.tart.untrusted_isolation "+
			"is not set, and tart's default NAT reaches the host\n")

	case !report.Softnet.GrantConfigured:
		// FATAL, and this is the case the whole block exists for: the config
		// says this node accepts untrusted work, and the host cannot confine
		// it. Reporting it and exiting zero is how a deployment believes it has
		// isolation it does not have.
		return fmt.Errorf("node.tart.untrusted_isolation is %q, so this node offers to run "+
			"untrusted work, but softnet %s — every untrusted launch would fail, and the "+
			"promise in the config is one this host cannot keep",
			tartCfg.UntrustedIsolation, report.Softnet.Why)

	case !report.Softnet.HostBlockSupported:
		// FATAL FOR THE SAME REASON: every untrusted launch passes
		// --net-softnet-block=@host, so a softnet that refuses the alias fails
		// each one, and a check that passed would be a promise the host breaks.
		return fmt.Errorf("node.tart.untrusted_isolation is %q, but softnet %s",
			tartCfg.UntrustedIsolation, report.Softnet.HostBlockWhy)

	default:
		fmt.Fprintf(env.Stdout, "         untrusted work runs under %s, resolving through %s\n",
			tartCfg.UntrustedIsolation, strings.Join(tartCfg.UntrustedDNS, ", "))
	}

	// THE IMAGES THIS NODE'S TIERS NAME, BY NAME. A launch REFUSES an image that
	// is not present rather than fetching one — tens of gigabytes must not travel
	// the node's single command queue — so "not pulled" is a tier that cannot run
	// a job, and it is worth saying before the first job rather than as its
	// failure. `billet images pull` is what fetches them.
	var missing []string

	// The SAME selection `billet images pull` makes, identity resolution
	// included — a check that listed different images from the command that
	// fetches them would send an operator in a circle.
	tierImages, err := opsimages.TartTierImages(cfg)
	if err != nil {
		return err
	}

	recorded := tartRecordedKeys(ctx, cfg)

	for _, image := range tierImages {
		// A verified image is in no shared cache; reportTartVerified says what it is.
		if _, verified := config.TartVerifiedImage(image); verified {
			continue
		}

		if !reportPlainTartImage(env, image, p.Pulled(ctx, image), recorded[config.TartImageKey(image)]) {
			missing = append(missing, image)
		}
	}

	if len(missing) > 0 {
		fmt.Fprintf(env.Stdout, "         fetch them with `billet images pull` (each is tens of GB)\n")
	}

	reportTartVerified(ctx, env, cfg, tierImages, skipNetwork)

	// SAID, BECAUSE THE CHECK IS STILL NARROWER THAN IT LOOKS: a pulled image is
	// not proof that its guest carries the tart guest agent the registration
	// delivery needs, nor that a macOS guest slot is free under Apple's two-guest
	// licence. Both surface at launch, not here.
	fmt.Fprintf(env.Stdout, "         (an image nobody verified also needs the tart guest "+
		"agent inside it, and every macOS start a free guest slot under Apple's two-VM licence)\n")

	return nil
}

// noRootDisk stands in for the storage a preflight does not use.
//
// The provider refuses a nil one — every guest boots from a clone, so a nil
// interface would panic on the first job — and `billet check` proves the cluster
// separately, through the ceph client, where the diagnostic is about storage rather
// than about microVMs.
type noRootDisk struct{}

func (noRootDisk) ResolveGeneration(_ context.Context, image, _ string) (string, error) {
	return image, nil
}

func (noRootDisk) CloneRoot(context.Context, string, string, config.ByteSize) (string, error) {
	return "", errors.New("billet: the preflight does not clone a root disk")
}

func (noRootDisk) DiscardRoot(context.Context, string) error { return nil }

// KernelFor answers "nothing recorded", which is the truthful answer from a node
// with no cluster to have recorded anything in — and the caller treats it as the
// fallback case rather than an error.
func (noRootDisk) KernelFor(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}

// GenerationGone is false: a node with no cluster has no generations to lose, and
// answering true would have the launch re-resolve an alias forever.
func (noRootDisk) GenerationGone(error) bool { return false }

// checkCephCluster proves this machine can act on its storage configuration.
//
// THE SAME DISTINCTION github.ReadPrivateKeyFile AND checkEC2Credentials MAKE, one backend
// over. Config validation proves the block is coherent; it cannot prove the
// monitors answer, the keyring authenticates, or the pools were ever created. A
// node that is wrong about any of those validates perfectly and then fails on the
// first job of the day, with a librados error naming none of them.
//
// A MISSING rbd IS FATAL, and the reason is which configs reach here. Only a
// firecracker node may carry a ceph block, so this file describes a machine that
// is meant to run jobs — and one without the client package cannot map a single
// volume. A control plane is not affected: with no node section there is nothing
// to check. Reporting it and exiting zero would make `billet check` say a host is
// fine when nothing on it can launch.
func checkCephCluster(ctx context.Context, env cli.Env, cfg *config.CephConfig, fillPercent int) error {
	client, err := ceph.New(*cfg, ceph.WithPoolFillPercent(fillPercent))
	if err != nil {
		// WHAT THE CONFIG NAMES, and nothing the sentinel already says. Every
		// wrapper renders the message beneath it, so repeating the remedy here put
		// "install ceph-common" on the operator's terminal twice in one sentence.
		if errors.Is(err, ceph.ErrNoClient) {
			return fmt.Errorf("node.ceph names %s and %s, so this host is meant to run jobs and "+
				"cannot map a volume: %w", cfg.ImagePool, cfg.CachePool, err)
		}

		return err
	}

	if err := checkDeclaredCluster(ctx, env, cfg, client); err != nil {
		return err
	}

	// THE REPORT IS PRINTED EVEN WHEN THE CHECK FAILS, when there is one. A cluster
	// billet reached and then refused has told the operator something — which pools
	// it found, how they are replicated — and throwing that away because the last
	// question answered badly makes the diagnostic harder to act on, not easier.
	report, err := client.CheckReachable(ctx)
	if report.User != "" {
		printCephReport(env, cfg, report)
	}

	if err != nil {
		if errors.Is(err, ceph.ErrCloneV1) {
			return fmt.Errorf("node.ceph: %w", err)
		}

		// HONEST ABOUT WHAT FAILED, which is not always the pools. This wrapper said
		// "could not read the pools" for every failure, including ones where both
		// pools listed perfectly and it was a later cluster fact that billet could
		// not make sense of — telling an operator to go and look at the one thing
		// that worked. The inner error already names the step; this one says only
		// what the CLI knows, which is that the preflight did not finish.
		return fmt.Errorf("node.ceph: the ceph preflight did not complete, so billet cannot say "+
			"this host could launch anything: %w", err)
	}

	// THE CACHE POOL ONLY WHERE THIS NODE KEEPS ITS CACHES: a node on AWS metal keeps them
	// in EBS and S3, and its Ceph holds its guests' root disks alone.
	if fillPercent > 0 {
		reportCachePoolFill(ctx, env, cfg, client)
	}

	// A NODE'S HOMES ARE ITS REACH ALONE (#1157): what provisions them is proved on the
	// control plane's host, and the guard's admission of the storage mark by the egress
	// check.
	if cfg.Homes != nil {
		fmt.Fprintf(env.Stdout, "homes    a guest carrying its owner's home reaches %v; the control plane "+
			"provisions every home\n", cfg.Homes.PublicNetwork)
	}

	return nil
}

// clusterReached says which cluster a configuration reaches: the Ceph client, or a test's.
type clusterReached interface {
	ReachedFSID(ctx context.Context) (string, error)
}

// checkDeclaredCluster compares the cluster cfg reaches with the one it declares (node.ceph.fsid, #2398): another is a
// failure, one that could not be read is said and left to the preflight, which reads the cluster next, and a
// configuration that declares none is told what to declare.
func checkDeclaredCluster(ctx context.Context, env cli.Env, cfg *config.CephConfig, client clusterReached) error {
	fsid, err := client.ReachedFSID(ctx)

	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "cluster  UNCHECKED: could not read which cluster %s reaches: %v\n",
			cfg.ConfPathOrDefault(), err)
	case cfg.FSID == "":
		fmt.Fprintf(env.Stdout, "cluster  WARNING: node.ceph.fsid is not set, so this node's storage is whichever "+
			"cluster %s names; it names %s now, and `fsid: %s` under node.ceph refuses every other\n",
			cfg.ConfPathOrDefault(), fsid, fsid)
	case fsid != cfg.FSID:
		return fmt.Errorf("node.ceph: %s reaches the cluster %s, and node.ceph.fsid declares %s: this node would "+
			"refuse to start; point it at the declared cluster, or declare the one it reaches if this node's storage "+
			"was moved on purpose", cfg.ConfPathOrDefault(), fsid, cfg.FSID)
	default:
		fmt.Fprintf(env.Stdout, "cluster  %s, as node.ceph.fsid declares\n", fsid)
	}

	return nil
}

// cachePoolFiller is what reportCachePoolFill reads: the Ceph client, or a test's.
type cachePoolFiller interface {
	PoolFill(ctx context.Context) (ceph.PoolReading, error)
	FillTarget() float64
	Threshold(reading ceph.PoolReading) float64
}

// reportCachePoolFill says how full the cache pool is against the fill at which
// eviction stops waiting for retention, which node.cache.pool_fill_percent sets and
// Ceph's nearfull may bind lower (#1524), and warns at or past it. ADVISORY: a fill it
// cannot read is said, a ceiling it cannot read is said, and neither fails anything.
//
// SAID BEFORE CEPH SAYS IT. On 2026-11-07 the reference cluster went HEALTH_ERR with
// its cache pool full, and on 2026-11-12 its fuller OSD passed nearfull, each first
// seen as Ceph's own warning (#798). Pressure eviction now acts on this same
// reading; this puts it where an operator looks.
func reportCachePoolFill(ctx context.Context, env cli.Env, cfg *config.CephConfig, client cachePoolFiller) {
	reading, err := client.PoolFill(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "pool     UNCHECKED: could not read how full %s is: %v\n", cfg.CachePool, err)

		return
	}

	target, threshold := client.FillTarget(), client.Threshold(reading)

	switch {
	case !reading.CeilingRead:
		why := "it was not read"
		if reading.CeilingUnread != nil {
			why = reading.CeilingUnread.Error()
		}

		fmt.Fprintf(env.Stdout, "ceiling  UNCHECKED: could not tell the fill at which %s reaches Ceph's nearfull "+
			"(%s); the node evicts at its configured %.0f%% alone\n", cfg.CachePool, why, target*100)
	case reading.Ceiling == 0:
		fmt.Fprintf(env.Stdout, "ceiling  WARNING: the fullest OSD %s maps to is past Ceph's nearfull already, so the "+
			"node evicts at any fill\n", cfg.CachePool)
	case threshold < target:
		fmt.Fprintf(env.Stdout, "ceiling  WARNING: %s would reach Ceph's nearfull at %.0f%% full, below the "+
			"configured %.0f%%, so the node evicts from %.0f%%\n", cfg.CachePool, reading.Ceiling*100, target*100,
			threshold*100)
	default:
		fmt.Fprintf(env.Stdout, "ceiling  %s would reach Ceph's nearfull at %.0f%% full\n", cfg.CachePool,
			reading.Ceiling*100)
	}

	if reading.Fill >= threshold {
		fmt.Fprintf(env.Stdout, "pool     WARNING: %s is %.0f%% full, at or past the %.0f%% where the node evicts the "+
			"least recently used cache generations whatever their retention; if it keeps rising, the cache "+
			"outgrows this cluster\n", cfg.CachePool, reading.Fill*100, threshold*100)

		return
	}

	fmt.Fprintf(env.Stdout, "pool     %s is %.0f%% full (eviction under pressure starts at %.0f%%)\n",
		cfg.CachePool, reading.Fill*100, threshold*100)
}

// printCephReport puts what the cluster said on the operator's terminal.
func printCephReport(env cli.Env, cfg *config.CephConfig, report ceph.Report) {
	fmt.Fprintf(env.Stdout, "ceph     client.%s -> %s\n", report.User, cfg.ConfPathOrDefault())

	for _, p := range report.Pools {
		// THE REPLICATION IS SHOWN RATHER THAN JUDGED, with one exception below.
		// How many copies a pool keeps is the operator's decision and billet has no
		// standing to refuse it — but it is invisible from the config file, and an
		// operator who believes their golden images are mirrored deserves to find
		// out here rather than after a drive dies.
		replication := "replication unknown"
		if p.Size > 0 {
			replication = fmt.Sprintf("size %d, min_size %d", p.Size, p.MinSize)
		}

		// THE CLONE FORMAT ONLY WHEN SOMEBODY HAS OVERRIDDEN IT. `auto` is the
		// default and the common case, and a column that says `auto` on every line
		// of every healthy deployment is a column nobody reads.
		override := ""
		if p.CloneFormat != "" && p.CloneFormat != "auto" {
			override = fmt.Sprintf("  clone format forced to %s", p.CloneFormat)
		}

		fmt.Fprintf(env.Stdout, "         %-16s %3d image(s)  %-24s %s%s\n",
			p.Name, p.Images, replication, p.Purpose, override)
	}

	for _, p := range report.Pools {
		if p.Size == 1 {
			fmt.Fprintf(env.Stdout, "         %s keeps ONE copy: a single drive failure loses everything in "+
				"it\n", p.Name)
		}
	}

	if report.CloneV2 {
		// BOTH SETTINGS, because either can be the one making it true. A cluster on
		// luminous with rbd_default_clone_format forced to 2 clones the new way, and
		// printing only the release would have an operator reading "luminous" beside
		// "clone v2" with no way to see why they agree.
		fmt.Fprintf(env.Stdout, "         clone v2 (require-min-compat-client %s), so a cache generation can "+
			"be reclaimed while a job still holds a clone of it\n", report.MinCompatClient)
	}

	// SAID, BECAUSE THE CHECK IS NARROWER THAN IT LOOKS. Listing a pool proves the
	// monitors answered and the keyring authenticated; it proves nothing about
	// permission to create, clone or remove an image, which is what a launch does.
	fmt.Fprintf(env.Stdout, "         (read only — launching also needs create, clone, snapshot and remove in "+
		"both pools; `ceph auth get-or-create client.<user> mon 'profile rbd' osd 'profile rbd "+
		"pool=<images>, profile rbd pool=<cache>'` grants exactly that; its output is the keyring, key included, "+
		"so write it under umask 077 to a new file, never a terminal)\n")
}

// iamEndpointOverride points the instance-profile probe at a fake for tests —
// production always derives the partition-global IAM endpoint from the region.
var iamEndpointOverride = ""

// checkMetalCacheStore checks what a Firecracker node on AWS metal needs of its site's
// ebs-s3 store: an instance of its own to attach the volumes to, in the store's zone, and
// a bucket that answers under this deployment's prefix.
//
// instance is how it learns which instance it is on: app.ThisInstance, or a test's.
func checkMetalCacheStore(
	ctx context.Context, env cli.Env, cfg *config.Config, bundle *wirecert.Bundle,
	instance func(context.Context) (ebss3.Host, error), unmarked unmarkedGuestVolumes,
) error {
	host, err := instance(ctx)
	if err != nil {
		return fmt.Errorf("node.ebs_s3: this node attaches its cache volumes to its own instance, and "+
			"could not read which instance that is: %w", err)
	}

	if err := ebss3.CheckHost(*cfg.Node.EBSS3, host); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "cache    ebs-s3 volumes attach to this instance, %s in %s\n",
		host.InstanceID, host.AvailabilityZone)

	probeErr := probeCacheBucket(ctx, env, cfg, awscreds.Default(), bundle)

	// JUDGED WHATEVER THE BUCKET SAID: what the host's udev reads of a guest's volume is
	// not the bucket's to hide.
	reportGuestVolumesMount(env, "/", ebss3.GuestVolumesDir)

	owner := func() (string, error) { return app.AuthorizeOwner(cfg, bundle) }

	return errors.Join(probeErr, checkGuestVolumeMarks(ctx, env, cfg, owner, host, unmarked))
}

// probeCacheBucket reads the site's ebs-s3 bucket under this deployment's own prefix,
// the grant a job will actually use: an ec2 node's, and a Firecracker node's on AWS
// metal (ADR-030). Skipped when no identity is minted yet, because the prefix is
// derived from it.
func probeCacheBucket(
	ctx context.Context, env cli.Env, cfg *config.Config, creds awscreds.Source, bundle *wirecert.Bundle,
) error {
	if cfg.Node.EBSS3 == nil {
		return nil
	}

	owner, err := app.AuthorizeOwner(cfg, bundle)
	switch {
	case err != nil:
		return fmt.Errorf("node.ebs_s3: resolve the deployment identity: %w", err)
	case owner == "":
		fmt.Fprintf(env.Stdout, "cache    bucket probe skipped: no deployment identity minted yet "+
			"(it is minted on the server's first start)\n")
	default:
		// The SAME namespace the runtime and decommission use, or the probe
		// reads a prefix no job ever touches.
		store, err := ebss3.New(*cfg.Node.EBSS3, app.CacheNamespace(owner, cfg.Node.Site), creds)
		if err != nil {
			return fmt.Errorf("node.ebs_s3: %w", err)
		}
		// THE VERDICT IS judgeCacheProbe's, not this switch's. What each
		// answer means is in cacheprobe.go, where a test can reach it.
		probeErr := store.CheckAccess(ctx)
		switch cache.JudgeProbe(probeErr) {
		case cache.ProbeAnswered:
			// A BUCKET THAT ANSWERS IS NOT A CACHE. Without a node.cache
			// listener nothing on this host ever reads or writes that prefix,
			// and this line read as though the cache were working — which is
			// most of why the whole shape was silent. The refusal is above;
			// this stops the report contradicting it three lines later.
			reachable := ""
			if cfg.Node.Cache == nil {
				reachable = " (but nothing on this node serves it — see the cache " +
					"line above)"
			}

			fmt.Fprintf(env.Stdout, "cache    bucket %s answers under this deployment's prefix%s\n",
				cfg.Node.EBSS3.Bucket, reachable)
		case cache.ProbeInconclusive:
			fmt.Fprintf(env.Stdout, "cache    bucket probe INCONCLUSIVE: %v\n", probeErr)
			fmt.Fprintf(env.Stdout, "         (a 403 here is EITHER a refused identity OR a healthy miss "+
				"under billet's minimal grant, whose prefix-conditioned ListBucket cannot "+
				"match a GetObject; a real job read will settle it)\n")
		case cache.ProbeFailed:
			return fmt.Errorf("node.ebs_s3: %w", probeErr)
		}
	}

	return nil
}

// scratchSummary says whether this host can make a suspended workspace's encrypted scratch,
// from the provider's answer: what is missing when it cannot, and what could not be told apart
// from it, never read as missing. One line, each of the provider's lines its own clause.
func scratchSummary(err error) string {
	if err == nil {
		return "workspace suspensions: an encrypted scratch can be made here (dmsetup, losetup, mkfs.ext4, dm_crypt)"
	}

	var clauses []string

	for line := range strings.Lines(err.Error()) {
		if clause := strings.ReplaceAll(strings.TrimSpace(line), "firecracker: ", ""); clause != "" {
			clauses = append(clauses, clause)
		}
	}

	said := strings.Join(clauses, "; ")
	if errors.Is(err, firecracker.ErrScratchUntold) && !errors.Is(err, firecracker.ErrScratchMissing) {
		return "workspace suspensions: could not tell whether this host can make them, " + said
	}

	return "workspace suspensions: none here, " + said
}

// heldSummary says what the suspensions a node holds say of its host (#514 (e)): none, how many, and
// which of them were captured on a host this one no longer is (its Firecracker, its kernel or its CPU),
// which cannot resume here; could-not-tell is said as such, never as none.
func heldSummary(drift firecracker.HeldDrift, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("WARNING: whether the suspended workspaces this node holds can resume here could not be "+
			"told: %v", err)
	case len(drift.Held) == 0:
		return "suspended workspaces: none held here"
	case len(drift.Stranded) == 0:
		return fmt.Sprintf("suspended workspaces: %d held here, each captured under this host's Firecracker and "+
			"kernel", len(drift.Held))
	}

	names := make([]string, 0, len(drift.Stranded))
	for i := range drift.Stranded {
		names = append(names, fmt.Sprintf("workspace %s (%s)", drift.Stranded[i].Workspace, drift.Why[i]))
	}

	return fmt.Sprintf("WARNING: suspended workspaces: %d held here, %d of them captured on a host this one no "+
		"longer is (judged by the Firecracker its node takes at its next start), which cannot resume here: %s; "+
		"their owners remove them, or the host goes back to the "+
		"Firecracker, kernel and CPU they were captured under", len(drift.Held), len(drift.Stranded),
		strings.Join(names, "; "))
}

// withoutJailSummary says which microVMs still run here with no jail under this node's chroot base
// (#1212), and where an operator reads what to do; could-not-tell is said as such, never as none.
func withoutJailSummary(cgroups []string, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("WARNING: whether a microVM runs here without its jail could not be told: %v", err)
	case len(cgroups) == 0:
		return "microVMs without a jail: none"
	}

	return fmt.Sprintf("WARNING: microVMs without a jail: %d still run with none under this node's chroot base, so "+
		"what they hold stays charged until they end, and a drained stop or an upgrade of this node waits for a job's, "+
		"never for a workspace's (another "+
		"deployment's on this host has its jail under its own base): %s; if the chroot base was unmounted, mount it "+
		"again; if a jail was removed, end its microVM as root with `echo 1 > <cgroup>/cgroup.kill`, which its guest "+
		"loses unwritten work to (docs/operating/workspaces.md, \"A VMM whose jail is gone\")",
		len(cgroups), strings.Join(cgroups, ", "))
}
