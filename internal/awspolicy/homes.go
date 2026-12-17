package awspolicy

import (
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/awsefs"
	"github.com/billet-dev/billet/internal/efshome"
)

// Homes describes the EFS file system a control plane keeps workspace owners' credential
// homes on (#1176, #1177), and the role each workspace's credential is minted from.
//
// ONLY A HOME'S REMOVAL DELETES (#1465): the control plane creates and describes access points,
// and deletes only an access point it tagged as an owner's home (efshome.TagHome), for a removal
// an operator or the owner asked; an owner's home otherwise outlives their workspaces. It mints a
// credential only by assuming the client role, whose own grant (HomesClientPolicy) is narrowed by
// a session policy to one access point at every mint.
type Homes struct {
	// FileSystemARN is the homes file system's full ARN.
	FileSystemARN string
	// ClientRoleARN is the role a workspace's credential is minted from.
	ClientRoleARN string
}

// homesStatements are a control plane's grant for its homes.
func homesStatements(partition string, h Homes) ([]Statement, error) {
	accessPoints, err := homesAccessPoints(partition, h.FileSystemARN)
	if err != nil {
		return nil, err
	}

	if err := requireARN(h.ClientRoleARN, "iam", "role/", partition, ""); err != nil {
		return nil, fmt.Errorf("homes client role: %w", err)
	}

	// TAGGING AS PART OF A CREATE, AND ONE KEY BESIDE IT: billet tags an access point in the call
	// that makes it, and a standalone tag write that could reach another key could rewrite the
	// deployment and owner tags another deployment's controller judges its access points by. The
	// one standalone write is a home's removal tag (#1465), held to that key alone.
	var calls []string

	for _, a := range awsefs.IAMActions() {
		switch a {
		case "elasticfilesystem:TagResource", "elasticfilesystem:UntagResource",
			"elasticfilesystem:DeleteAccessPoint":
		default:
			calls = append(calls, a)
		}
	}

	return []Statement{
		{
			Sid: "BilletHomesAccessPoints", Effect: "Allow", Action: calls,
			Resource: []string{h.FileSystemARN, accessPoints},
		},
		{
			Sid: "BilletHomesTagOnCreate", Effect: "Allow", Action: []string{"elasticfilesystem:TagResource"},
			Resource: []string{h.FileSystemARN, accessPoints},
			Condition: map[string]any{
				"StringEquals": map[string]any{"elasticfilesystem:CreateAction": "CreateAccessPoint"},
			},
		},
		// A HOME'S REMOVAL TAG ALONE, AND ONLY ON A HOME (#1465): billet:removal, the removal its operator
		// authorized there, written and taken off with no other key, so no standalone write reaches the
		// deployment's or the owner's tag (measured 2026-12-16: another key, two keys at once, an access
		// point that is no home, and an untag of billet:home were each AccessDenied).
		{
			Sid: "BilletHomesRemovalTag", Effect: "Allow",
			Action:   []string{"elasticfilesystem:TagResource", "elasticfilesystem:UntagResource"},
			Resource: []string{accessPoints},
			Condition: map[string]any{
				"Null": map[string]any{
					"aws:ResourceTag/" + efshome.TagHome: "false",
					"aws:TagKeys":                        "false",
				},
				"ForAllValues:StringEquals": map[string]any{"aws:TagKeys": []string{efshome.TagRemoval}},
			},
		},
		// AN OWNER'S HOME ALONE: an access point billet tagged as a home when it made it, which no
		// standalone tag write (held to billet:removal above) could add.
		{
			Sid: "BilletHomesRemove", Effect: "Allow", Action: []string{"elasticfilesystem:DeleteAccessPoint"},
			Resource: []string{accessPoints},
			Condition: map[string]any{
				"Null": map[string]any{"aws:ResourceTag/" + efshome.TagHome: "false"},
			},
		},
		{Sid: "BilletHomesMint", Effect: "Allow", Action: []string{"sts:AssumeRole"}, Resource: []string{h.ClientRoleARN}},
	}, nil
}

// homesAccessPoints is every access point in the file system's account and region, as
// IAM names them; the file system's ARN is checked first.
func homesAccessPoints(partition, fileSystemARN string) (string, error) {
	if err := requireARN(fileSystemARN, "elasticfilesystem", "file-system/fs-", partition, ""); err != nil {
		return "", fmt.Errorf("homes file system: %w", err)
	}

	fields := strings.SplitN(fileSystemARN, ":", 6)
	if fields[3] == "" {
		return "", fmt.Errorf("homes file system: %q names no region", fileSystemARN)
	}

	return fmt.Sprintf("arn:%s:elasticfilesystem:%s:%s:access-point/*", fields[1], fields[3], fields[4]), nil
}

// HomesClientPolicy is the homes client role's own policy: mount and write the file
// system, only through one of its account's access points. A credential minted from it
// is narrowed again, by its session policy, to one owner's access point.
func HomesClientPolicy(fileSystemARN string) (Policy, error) {
	fields := strings.SplitN(fileSystemARN, ":", 6)
	if len(fields) != 6 {
		return Policy{}, errors.New("awspolicy: the homes file system's ARN is not an ARN")
	}

	accessPoints, err := homesAccessPoints(fields[1], fileSystemARN)
	if err != nil {
		return Policy{}, err
	}

	return Policy{Version: policyVersion, Statement: []Statement{{
		Sid: "BilletHomesClient", Effect: "Allow",
		Action:   []string{"elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite"},
		Resource: []string{fileSystemARN},
		Condition: map[string]any{
			"StringLike": map[string]any{"elasticfilesystem:AccessPointArn": accessPoints},
		},
	}}}, nil
}
