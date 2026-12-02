package config

import "fmt"

// HomesConfig is where every workspace's owner keeps the agent's configuration
// directory (ADR-017, #513): a home of their own on a filesystem whose isolation is
// enforced by the storage service, mounted into each of their workspaces.
//
// SET, EVERY WORKSPACE HAS ITS HOME OR DOES NOT START: a start carries its owner's home,
// a node that does not provision this backend runs no workspace, and an owner GitHub's
// ids were never recorded for, whom no home can be named after, is refused. Absent,
// workspaces start without one.
type HomesConfig struct {
	// Backend is the filesystem homes live on: cephfs, each node provisioning its owner's
	// subvolume from its node.ceph.homes block.
	Backend string `yaml:"backend"`
}

// HomesBackendCephFS is a home on a CephFS subvolume a node provisions (node.ceph.homes).
const HomesBackendCephFS = "cephfs"

// HomesBackends are the backends a home may live on.
func HomesBackends() []string { return []string{HomesBackendCephFS} }

// HomesBackend is the backend every workspace's home lives on, or "" for none.
func (w *WorkspacesConfig) HomesBackend() string {
	if w == nil || w.Homes == nil {
		return ""
	}

	return w.Homes.Backend
}

// validateHomes checks `server.workspaces.homes`.
func validateHomes(h *HomesConfig) []error {
	if h == nil {
		return nil
	}

	for _, b := range HomesBackends() {
		if h.Backend == b {
			return nil
		}
	}

	return []error{fmt.Errorf("server.workspaces.homes.backend %q is not one billet keeps homes on (%v)", h.Backend,
		HomesBackends())}
}
