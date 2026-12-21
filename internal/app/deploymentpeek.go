package app

import (
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/wirecert"
)

// ec2Authorize dry-runs the launch a job needs, to prove the role may RunInstances
// — the one thing the read-only describes cannot. A DryRun has no side effect (AWS
// validates and checks IAM, then refuses and starts nothing), which is why this is
// opt-in behind --authorize rather than run by default: it is the only probe here
// that asks a write-shaped question, and an operator should choose to. Teardown is
// NOT dry-run here: a DryRun TerminateInstances validates the instance id before
// the permission verdict (measured), so ec2:TerminateInstances cannot be proved
// without a real instance and stays advisory.
// authorizeOwner resolves the deployment identity the dry-run must tag as, the way
// the node runtime does (nodeDeploymentID): the certificate outranks the config,
// because the certificate is what the control plane actually checks. It PEEKS only
// — a diagnostic must never mint an identity — so an unenrolled, never-started
// deployment returns "" and the caller skips the probe rather than tagging a
// value a per-deployment policy would reject.
func AuthorizeOwner(cfg *config.Config, bundle *wirecert.Bundle) (string, error) {
	if bundle != nil {
		return bundle.Deployment()
	}

	// AN ESTABLISHED IDENTITY ALONE: a destructive caller never acts as the configured one
	// before anything was made under it.
	id, _, err := PeekConfiguredDeployment(cfg, false)

	return id, err
}

// PeekConfiguredDeployment is this configuration's deployment identity, read and never
// minted: the first its state directories hold, each refused with
// state.ErrDeploymentIDMismatch where it is not the one server.deployment_id names (#2367),
// so no command acts as another deployment than the configuration's. Where none is held
// yet, it answers the configured identity when orConfigured asks for it (a policy or a
// build that must name the deployment before billet's first start), and "" otherwise.
// found says the identity was read from a state directory.
func PeekConfiguredDeployment(cfg *config.Config, orConfigured bool) (string, bool, error) {
	configured := ""
	if cfg.Server != nil {
		configured = cfg.Server.DeploymentID
	}

	for _, dir := range cfg.DeploymentStateDirs() {
		id, found, err := state.PeekServerDeploymentID(dir, configured)
		if err != nil {
			return "", false, err
		}

		if found {
			return id, true, nil
		}
	}

	if orConfigured {
		return configured, false, nil
	}

	return "", false, nil
}
