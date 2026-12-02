package agentguest

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/junioryono/billet/internal/agentauth"
)

// mountTimeoutSeconds bounds the kernel client's mount: its mount_timeout, in seconds.
const mountTimeoutSeconds = 15

// mountOptions are the kernel client's options beside its monitors and its key:
//   - ms_mode=secure, so what the home carries (the agent's login) is encrypted between
//     the guest and the cluster, which only msgr2 speaks;
//   - noshare, so this mount's client is its own;
//   - mount_timeout inside the node's push (20 s), so a cluster that does not answer ends
//     the mount, and the receiver's next exchange is not queued behind the kernel's own
//     default of 60 s;
//   - recover_session=clean, so a client the MDS blocklisted after a long drop reconnects
//     by itself once the link is back (20 s after a 330 s cut, Ceph 20.2.3, 2026-12-02),
//     where without it the home stayed dead until it was mounted again. Clean recovery
//     drops dirty state not yet flushed: the measurement lost the 11 appends in flight
//     during the cut and no fsynced one, with or without it.
func mountOptions() []string {
	return []string{"ms_mode=secure", "noshare", "mount_timeout=" + strconv.Itoa(mountTimeoutSeconds),
		"recover_session=clean"}
}

// nfsMountOptions are the kernel NFS client's options for a home served at server:port:
// NFS 4.1 over TCP, hard with AWS's timeouts for EFS (60 s, twice), and the whole of a
// read or write in one request.
func nfsMountOptions(server string, port uint16) []string {
	return []string{"vers=4.1", "proto=tcp", "port=" + strconv.Itoa(int(port)), "addr=" + server, "hard",
		"timeo=600", "retrans=2", "rsize=1048576", "wsize=1048576"}
}

// HomeOwner is who an agent's directories in a home are given to: the guest's agent
// account, by its ids.
type HomeOwner struct {
	UID, GID int
}

// MountHome mounts the owner's home at target and makes the agents' directories in it,
// for the guest's receiver (#513): dispatched on the home's kind, so a backend adds its
// own mount and nothing else changes.
//
// A HOME ALREADY MOUNTED THERE IS ONE THE RECEIVER MOUNTED BEFORE: a launch asked again
// pushes its home again, and the guest is one workspace's, of one owner. Its
// directories are made again either way, which is idempotent.
func MountHome(home agentauth.GuestHome, target string, owner HomeOwner) error {
	if err := home.Validate(); err != nil {
		return err
	}

	if owner.UID <= 0 || owner.GID <= 0 {
		return fmt.Errorf("agentguest: a home's directories are given to an account that is not root's, not %d:%d",
			owner.UID, owner.GID)
	}

	switch home.Kind {
	case agentauth.HomeKindCephFS:
		// THE HOME'S ROOT IS THE AGENT ACCOUNT'S, as its subvolume was made 0700, so the
		// account reaches its directories in it.
		if err := Mount(*home.Ceph, target, owner.UID, owner.GID); err != nil && !errors.Is(err, ErrMounted) {
			return err
		}

		// A CEPHFS HOME KEEPS THE OWNERSHIP ITS CLIENT GIVES, so each directory is the
		// agent account's.
		return makeAgentDirs(target, cephType, nil, owner, true)
	case agentauth.HomeKindNFS:
		// ITS SERVER IS ITS GATEWAY, which the node fills when it pushes the home: one
		// without is a home no guest could reach.
		if !home.NFS.Server.Is4() {
			return errors.New("agentguest: an nfs home names no server")
		}

		if err := MountNFS(*home.NFS, target); err != nil && !errors.Is(err, ErrMounted) {
			return err
		}

		// AN NFS HOME'S STORE FORCES ITS ACCESS POINT'S UID on everything, so nothing is
		// given away: each directory is held to 0700 alone.
		return makeAgentDirs(target, nfsType, home.NFS, owner, false)
	default:
		return errors.New("agentguest: a home of a kind this guest does not mount")
	}
}
