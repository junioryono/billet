package awspolicy

import (
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/awsefs"
)

// Homes describes the EFS file system a control plane keeps workspace owners' credential
// homes on (#1176, #1177), and the role each workspace's credential is minted from.
//
// NOTHING DELETES: the control plane creates and describes access points and never
// removes one (an owner's home outlives their workspaces), and it mints a credential
// only by assuming the client role, whose own grant (HomesClientPolicy) is narrowed by a
// session policy to one access point at every mint.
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

	// TAGGING ONLY AS PART OF A CREATE: billet tags an access point in the call that makes
	// it, and a standalone tag write could rewrite the deployment and owner tags another
	// deployment's controller judges its access points by.
	var calls []string

	for _, a := range awsefs.IAMActions() {
		if a != "elasticfilesystem:TagResource" {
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
