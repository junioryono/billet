package app

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/awssig"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/efstunnel"
	"github.com/junioryono/billet/internal/node"
	"github.com/junioryono/billet/internal/nodeapi"
)

// efsHomes attaches a workspace owner's EFS home on a node (#1178): a tunnel per compute
// from a listener on the guest's gateway to the file system's mount targets, under the
// credential the control plane minted for the owner's one access point (#1177), held in
// memory only. The guest mounts the home with its kernel's NFS client and holds nothing
// that reaches EFS.
//
// THE NODE'S OWN FILE SYSTEM ONLY: a home on any other than node.efs_homes names is
// refused, so a control plane can point this node's tunnels nowhere else. A COMPUTE'S
// TUNNEL REACHES THE ACCESS POINT IT WAS MADE FOR, at the uid it was made with: a renewal
// or a start asked again naming another is refused, never carried. Closing the tunnel is
// the home's revocation on this node, and its credential lapses within the hour whatever
// happens to the node.
type efsHomes struct {
	cfg config.NodeEFSHomesConfig
	now func() time.Time
	// probeOpts are a probe's tunnel's options, for tests: a probe dials the mount targets
	// it names, verified under Amazon's roots.
	probeOpts []efstunnel.Option

	mu      sync.Mutex
	tunnels map[string]*efsTunnel
}

// efsTunnel is one compute's tunnel and what it reaches.
type efsTunnel struct {
	tunnel      *efstunnel.Tunnel
	accessPoint string
	uid         int64
}

// newEFSHomes is node.efs_homes' attacher.
func newEFSHomes(cfg config.NodeEFSHomesConfig) *efsHomes {
	return &efsHomes{cfg: cfg, now: time.Now, tunnels: map[string]*efsTunnel{}}
}

var (
	_ node.HomeAttacher = (*efsHomes)(nil)
	_ node.HomeRenewer  = (*efsHomes)(nil)
	_ node.HomeProber   = (*efsHomes)(nil)
)

// Probe proves this node reaches home's mount targets through a tunnel of its own, made for
// the probe and closed after it, under home's credential: billet's check access point's,
// which mounts and writes nothing. Only the file system node.efs_homes names is probed.
func (e *efsHomes) Probe(ctx context.Context, home agentauth.EFSHome) ([]nodeapi.HomeProbeTarget, error) {
	switch {
	case home.FileSystem != e.cfg.FileSystemID || home.Region != e.cfg.Region:
		return nil, fmt.Errorf("the probe is of %s in %s, and this node carries homes to %s in %s alone "+
			"(node.efs_homes)", home.FileSystem, home.Region, e.cfg.FileSystemID, e.cfg.Region)
	case !e.now().Before(home.ExpiresAt):
		return nil, errors.New("the probe's credential has expired")
	}

	if err := home.Validate(); err != nil {
		return nil, err
	}

	id := efstunnel.Identity{FileSystem: home.FileSystem, AccessPoint: home.AccessPoint, Region: home.Region,
		Credentials: awssig.Credentials{AccessKeyID: home.AccessKeyID, SecretAccessKey: home.SecretAccessKey.Reveal(),
			SessionToken: home.SessionToken.Reveal()}}

	tunnel, err := efstunnel.New(id, home.MountTargets, e.probeOpts...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tunnel.Close() }()

	got, err := tunnel.Probe(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]nodeapi.HomeProbeTarget, 0, len(got))

	for _, g := range got {
		out = append(out, nodeapi.HomeProbeTarget{Target: g.Target.String(), Outcome: probeOutcome(g.Reason)})
	}

	return out, nil
}

// probeOutcome is a tunnel's probe reason in the wire's words.
func probeOutcome(reason string) string {
	switch reason {
	case "":
		return nodeapi.ProbeReached
	case efstunnel.ProbeUnreachable:
		return nodeapi.ProbeUnreachable
	case efstunnel.ProbeTLS:
		return nodeapi.ProbeTLS
	case efstunnel.ProbeTimeout:
		return nodeapi.ProbeTimeout
	default:
		return nodeapi.ProbeRefused
	}
}

// Where is the region and file system this node's config names: fixed, and the same in
// every process, so a record written by one is let go of by the next.
func (e *efsHomes) Where(context.Context) (string, error) { return e.cfg.EFSHomesWhere(), nil }

// Attach makes compute's tunnel to the owner's access point, or renews the credential of
// the one it has, and answers the home its guest mounts: kind nfs, on the gateway the
// provider fills in, with no credential.
func (e *efsHomes) Attach(_ context.Context, compute string, req agentauth.HomeRequest) (node.HomeAttachment, error) {
	return e.attach(compute, req, false)
}

// Renew stages the credential and mount targets compute's tunnel makes its next connection
// under, for the node to commit once its backend served the home; or makes the tunnel
// again when this process holds none: one restarted under a running guest.
func (e *efsHomes) Renew(_ context.Context, compute string, req agentauth.HomeRequest) (node.HomeAttachment, error) {
	return e.attach(compute, req, true)
}

// Detach closes compute's tunnel, which ends every connection it carries: nil once it is
// closed, or when this process holds none, since a credential no process holds lapses by
// itself within the hour.
func (e *efsHomes) Detach(_ context.Context, compute string, _ agentauth.HomeRequest) error {
	e.mu.Lock()
	t := e.tunnels[compute]
	delete(e.tunnels, compute)
	e.mu.Unlock()

	if t == nil {
		return nil
	}

	return t.tunnel.Close()
}

func (e *efsHomes) attach(compute string, req agentauth.HomeRequest, staged bool) (node.HomeAttachment, error) {
	if req.Backend != config.HomesEFS {
		return node.HomeAttachment{}, fmt.Errorf("an EFS attacher was asked a home on %s", req.Backend)
	}

	h := req.EFS

	switch {
	case h == nil:
		return node.HomeAttachment{}, errors.New("the EFS home names no access point or credential")
	case h.FileSystem != e.cfg.FileSystemID || h.Region != e.cfg.Region:
		return node.HomeAttachment{}, fmt.Errorf("the home is on %s in %s, and this node carries homes to %s in %s "+
			"alone (node.efs_homes)", h.FileSystem, h.Region, e.cfg.FileSystemID, e.cfg.Region)
	}

	if err := h.Validate(); err != nil {
		return node.HomeAttachment{}, err
	}

	// A CREDENTIAL STS NO LONGER ACCEPTS IS NONE: a delivery that arrived late replaces
	// nothing that works.
	if !e.now().Before(h.ExpiresAt) {
		return node.HomeAttachment{}, errors.New("the home's credential has expired")
	}

	id := efstunnel.Identity{FileSystem: h.FileSystem, AccessPoint: h.AccessPoint, Region: h.Region,
		Credentials: awssig.Credentials{AccessKeyID: h.AccessKeyID, SecretAccessKey: h.SecretAccessKey.Reveal(),
			SessionToken: h.SessionToken.Reveal()}}

	e.mu.Lock()
	defer e.mu.Unlock()

	if err := id.Check(); err != nil {
		return node.HomeAttachment{}, err
	}

	t := e.tunnels[compute]

	// A TUNNEL THAT REACHES NO GUEST IS NO HOME TO KEEP: one made for a home its backend then
	// refused, never served, is let go rather than refuse the home that is the guest's.
	if t != nil && (t.accessPoint != h.AccessPoint || t.uid != h.UID) && t.tunnel.Idle() {
		_ = t.tunnel.Close()
		delete(e.tunnels, compute)
		t = nil
	}

	made := t == nil

	var commit func() error

	switch {
	case t != nil && (t.accessPoint != h.AccessPoint || t.uid != h.UID):
		return node.HomeAttachment{}, fmt.Errorf("compute %s's tunnel reaches %s as uid %d, and the home names %s as "+
			"uid %d: a tunnel is never pointed elsewhere", compute, t.accessPoint, t.uid, h.AccessPoint, h.UID)
	case t != nil:
		// THE CREDENTIAL FIRST, which refuses a renewal the tunnel could not carry before
		// anything of it is taken; then the mount targets as the control plane names them
		// now, which EFSHome.Validate held to IPv4 already. A renewal's, staged for the node
		// to commit once its backend served the home.
		tunnel, targets, expires := t.tunnel, slices.Clone(h.MountTargets), h.ExpiresAt
		commit = func() error {
			// STILL ACCEPTED WHEN IT IS GIVEN, after however long the backend took.
			if !e.now().Before(expires) {
				return errors.New("the home's credential expired before it was given")
			}

			if err := tunnel.Renew(id); err != nil {
				return err
			}

			return tunnel.Retarget(targets)
		}

		if !staged {
			if err := commit(); err != nil {
				return node.HomeAttachment{}, err
			}

			commit = nil
		}
	default:
		tunnel, err := efstunnel.New(id, append([]netip.Addr(nil), h.MountTargets...))
		if err != nil {
			return node.HomeAttachment{}, err
		}

		t = &efsTunnel{tunnel: tunnel, accessPoint: h.AccessPoint, uid: h.UID}
		e.tunnels[compute] = t

		// A RENEWAL'S NEW TUNNEL IS STILL ACCEPTED WHEN THE BACKEND HAS SERVED IT: the node
		// lets go of one this commit refuses.
		if staged {
			expires := h.ExpiresAt
			commit = func() error {
				if !e.now().Before(expires) {
					return errors.New("the home's credential expired before it was given")
				}

				return nil
			}
		}
	}

	// LETTING GO OF THIS TUNNEL AND NO OTHER: the compute's may be another by the time a
	// failure is answered.
	mine := t
	release := func() error {
		e.mu.Lock()
		if e.tunnels[compute] == mine {
			delete(e.tunnels, compute)
		}
		e.mu.Unlock()

		return mine.tunnel.Close()
	}

	return node.HomeAttachment{
		Release: release,
		Guest: agentauth.GuestHome{Kind: agentauth.HomeKindNFS, NFS: &agentauth.NFSHome{Port: agentauth.NFSPort,
			FileSystem: h.FileSystem, AccessPoint: h.AccessPoint, UID: h.UID}},
		Tunnel: t.tunnel,
		Made:   made,
		Commit: commit,
		Where:  e.cfg.EFSHomesWhere(),
	}, nil
}
