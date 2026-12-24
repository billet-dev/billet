package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/awsefs"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/efshome"
)

// ErrEFSUnclaimed is a homes file system no tag names a deployment on, and that holds no
// home of this one's.
var ErrEFSUnclaimed = errors.New("no " + efshome.TagDeployment + " tag names the deployment whose homes it keeps")

// JudgeEFSClaim holds a homes file system to being claimed for deployment (#1209): its own
// billet:deployment tag, which an administrator writes and billet only reads, names the one
// deployment that may keep homes on it. Two deployments pointed at one empty file system
// would each find no access point of the other's, and each give their first owners the same
// uids; the tag is what tells them apart before either has made anything.
//
// A TAG NAMING ANYTHING BUT THIS DEPLOYMENT IS ANOTHER'S CLAIM, an empty one and one that
// is no deployment's identity among them. WITH NO TAG, another deployment's access point is
// refused; this deployment's own homes, which aps shows made under its own tokens, admit it
// with a warning, since every file system from before the claim has no tag; and neither is
// ErrEFSUnclaimed. aps is EFS's whole listing, never the ledger's word, which a restored
// ledger could have wrong.
//
// deployment "" (billet check, on a host whose identity is absent) refuses only a tag that
// is no identity, and warns of the rest.
func JudgeEFSClaim(cfg config.EFSHomesConfig, fs awsefs.FileSystem, aps []efshome.AccessPoint, deployment string,
) (string, error) {
	// NO TAG LIST IS NOT NO TAG.
	if fs.Tags == nil {
		return "", fmt.Errorf("EFS described %s with no whole tag list, so whose homes it keeps could not be told",
			cfg.FileSystemID)
	}

	claim, claimed := fs.Tags[efshome.TagDeployment]
	malformed := claimed && deploymentid.Validate(claim) != nil

	if deployment == "" {
		switch {
		case malformed:
			return "", fmt.Errorf("%s's %s tag is %q, which is no deployment's identity", cfg.FileSystemID,
				efshome.TagDeployment, claim)
		case claimed:
			return fmt.Sprintf("%s is claimed for deployment %s, and this host has no identity yet to hold it to",
				cfg.FileSystemID, claim), nil
		default:
			return fmt.Sprintf("%s: %v, and this host has no identity yet to name; no home is made there until it "+
				"is written", cfg.FileSystemID, ErrEFSUnclaimed), nil
		}
	}

	switch {
	case claimed && claim == deployment:
		return "", nil
	case malformed:
		return "", fmt.Errorf("%s's %s tag is %q, which is not this deployment, %s, so it is taken as another's "+
			"claim; if no other deployment keeps homes there, an administrator writes it again: %s", cfg.FileSystemID,
			efshome.TagDeployment, claim, deployment, claimEFSCommand(cfg, deployment))
	case claimed:
		return "", fmt.Errorf("%s is claimed for deployment %s by its %s tag, and this is deployment %s: a homes "+
			"file system is one deployment's alone, so give this one a file system of its own", cfg.FileSystemID,
			claim, efshome.TagDeployment, deployment)
	}

	var (
		others []string
		ours   int
	)

	for _, ap := range aps {
		tag := ap.Tags[efshome.TagDeployment]
		if tag != "" && tag != deployment {
			others = append(others, tag)

			continue
		}

		owner, ok := efshome.ParseHomeTag(ap.Tags[efshome.TagHome])
		if ok && tag == deployment && efshome.TokenOwnedBy(ap.ClientToken, deployment, cfg.FileSystemID, owner) {
			ours++
		}
	}

	if len(others) > 0 {
		slices.Sort(others)
		others = slices.Compact(others)
		shown := others[:min(len(others), 5)]

		return "", fmt.Errorf("%s holds access points of deployment %s, and this is deployment %s, with %d homes "+
			"there: a homes file system is one deployment's alone, and no %s tag says whose", cfg.FileSystemID,
			strings.Join(shown, ", "), deployment, ours, efshome.TagDeployment)
	}

	if ours > 0 {
		return fmt.Sprintf("%s: %v; it holds this deployment's homes, so they go on. Set the Terraform module's "+
			"homes_deployment_id, or write it: %s", cfg.FileSystemID, ErrEFSUnclaimed, claimEFSCommand(cfg, deployment)), nil
	}

	return "", fmt.Errorf("%s: %w, and it holds no home of this one's, so no home is made there: another "+
		"deployment pointed at it could give its owners the same uids. If it is this deployment's alone, set the "+
		"Terraform module's homes_deployment_id, or write it: %s", cfg.FileSystemID, ErrEFSUnclaimed,
		claimEFSCommand(cfg, deployment))
}

// claimEFSCommand is the AWS CLI's command that writes the claim.
func claimEFSCommand(cfg config.EFSHomesConfig, deployment string) string {
	return fmt.Sprintf("aws efs tag-resource --region %s --resource-id %s --tags Key=%s,Value=%s", cfg.Region,
		cfg.FileSystemID, efshome.TagDeployment, deployment)
}
