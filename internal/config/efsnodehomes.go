package config

import (
	"errors"
	"fmt"
)

// NodeEFSHomesConfig says a workspace node carries its workspaces' owners' homes to one
// EFS file system, through a tunnel of its own per workspace (#1178): the file system
// the deployment's server.workspaces.homes.efs names, and its region.
//
// THE NODE'S OWN WORD FOR WHERE ITS TUNNELS MAY GO. The control plane hands the node an
// access point, its mount targets and a credential for each workspace; a node carries
// a guest's NFS only to the file system named here, and refuses a home on any other, so
// a control plane that named another file system reaches nothing through it. A node
// whose block is absent attaches no EFS home and says none at registration.
type NodeEFSHomesConfig struct {
	// Region is the file system's region.
	Region string `yaml:"region"`
	// FileSystemID is the file system, `fs-` and its hex id.
	FileSystemID string `yaml:"file_system_id"`
}

// validateNodeEFSHomes checks node.efs_homes: a Firecracker node's alone, since only one
// runs a workspace, naming a file system in a region.
func (c *Config) validateNodeEFSHomes() []error {
	if c.Node == nil || c.Node.EFSHomes == nil {
		return nil
	}

	h := c.Node.EFSHomes

	var errs []error

	if c.Node.Provider != ProviderFirecracker {
		errs = append(errs, fmt.Errorf("node.efs_homes needs node.provider: firecracker, which alone runs a "+
			"workspace; a %s node carries no home", c.Node.Provider))
	}

	if !awsRegionRe.MatchString(h.Region) {
		errs = append(errs, errors.New("node.efs_homes.region is not an AWS region"))
	}

	if !fsIDRe.MatchString(h.FileSystemID) {
		errs = append(errs, errors.New("node.efs_homes.file_system_id is not an EFS file system id (fs- and its "+
			"hex id)"))
	}

	// ONE FILE SYSTEM PER DEPLOYMENT: a node configured beside a server whose homes are
	// another file system's would be placed workspaces whose homes it refuses.
	if c.Server != nil && c.Server.Workspaces != nil && c.Server.Workspaces.Homes != nil &&
		c.Server.Workspaces.Homes.EFS != nil {
		s := c.Server.Workspaces.Homes.EFS
		if s.FileSystemID != h.FileSystemID || s.Region != h.Region {
			errs = append(errs, fmt.Errorf("node.efs_homes names %s in %s, and server.workspaces.homes.efs "+
				"names %s in %s: a node carries homes to its deployment's file system", h.FileSystemID, h.Region,
				s.FileSystemID, s.Region))
		}
	}

	return errs
}

// EFSHomesWhere is where a node's EFS homes are, as its attacher and its record of each
// compute's home say it: the region and file system, fixed by the node's config.
func (h NodeEFSHomesConfig) EFSHomesWhere() string {
	return "efs " + h.Region + " " + h.FileSystemID
}
