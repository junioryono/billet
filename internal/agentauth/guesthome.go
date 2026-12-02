package agentauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
)

// HomeKindCephFS is a home on a CephFS subvolume, mounted by the guest's own kernel
// client with the key Home carries.
const HomeKindCephFS = "cephfs"

// HomeMount is where a workspace's guest mounts its owner's home: one path in every
// image, so a guest never guesses it.
const HomeMount = "/var/lib/billet/home"

// The agents' own directories in a home, each its CLAUDE_CONFIG_DIR or CODEX_HOME:
// made by the guest's receiver once the home is mounted, the runner account's, 0700.
// billet makes them and never reads what an agent writes into them.
const (
	HomeClaudeDir = "claude"
	HomeCodexDir  = "codex"
)

// HomeRequest is what a node is asked to attach for a workspace: its owner's home on a
// backend, named by the owner's GitHub ids.
type HomeRequest struct {
	Backend string
	Owner   Owner
	// EFS is an EFS home's access point and credential, at a start or a renewal. A
	// release names the owner alone, so Validate never asks for it, and the EFS attacher
	// refuses a start without it.
	EFS *EFSHome
	// Ceph is a cephfs home's subvolume and the key the control plane authorized for the
	// compute (#1157), at a start. A release names the owner alone, and the cephfs
	// attacher refuses a start without it.
	Ceph *Home
}

// Validate refuses a request that names no backend or no owner.
func (r HomeRequest) Validate() error {
	if r.Backend == "" {
		return errors.New("agentauth: a home request names no backend")
	}

	return r.Owner.Validate()
}

// GuestHome is what a guest is handed to mount its owner's home: its kind, and the
// kind's own document. It carries a credential, so it reaches the guest only over its
// root receiver (#1008's channel), never its metadata.
type GuestHome struct {
	Kind string
	// Ceph is a cephfs home's subvolume and key.
	Ceph *Home
	// NFS is an nfs home's server and what it reaches, with no credential.
	NFS *NFSHome
}

// Validate refuses a home whose kind is unknown or whose document is not that kind's.
func (g GuestHome) Validate() error {
	switch g.Kind {
	case HomeKindCephFS:
		if g.Ceph == nil {
			return errors.New("agentauth: a cephfs home carries no subvolume")
		}

		if g.NFS != nil {
			return errors.New("agentauth: a cephfs home carries an nfs home's document")
		}

		return g.Ceph.Validate()
	case HomeKindNFS:
		if g.NFS == nil || g.Ceph != nil {
			return errors.New("agentauth: an nfs home carries no nfs document, or another kind's")
		}

		return g.NFS.Validate()
	default:
		return errors.New("agentauth: a home of a kind billet does not mount")
	}
}

// guestHomeDocument is a guest's home as its receiver reads it, the one shape with the
// key in it.
type guestHomeDocument struct {
	Kind string           `json:"kind"`
	Ceph *homeDocument    `json:"cephfs,omitempty"`
	NFS  *nfsHomeDocument `json:"nfs,omitempty"`
}

// Document is the home as the guest's receiver reads it, key included: the only
// rendering that writes the key, refusing a home that is not valid.
func (g GuestHome) Document() ([]byte, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}

	doc := guestHomeDocument{Kind: g.Kind}

	if g.Ceph != nil {
		h := g.Ceph
		doc.Ceph = &homeDocument{FS: h.FS, FSID: h.FSID, Path: h.Path, Entity: h.Entity, Key: h.Key.Reveal()}

		for _, m := range h.Monitors {
			doc.Ceph.Monitors = append(doc.Ceph.Monitors, m.String())
		}
	}

	// AN NFS HOME IS RENDERED ONLY WITH THE SERVER ITS GUEST MOUNTS, which the provider
	// fills with the guest's gateway when it pushes the home.
	if g.NFS != nil {
		nfs, err := g.NFS.document()
		if err != nil {
			return nil, err
		}

		doc.NFS = nfs
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("agentauth: encode a home: %w", err)
	}

	return out, nil
}

// ParseGuestHome reads a home's document back, refusing anything Document would not
// have written. Its errors never quote the document.
func ParseGuestHome(raw []byte) (GuestHome, error) {
	var doc guestHomeDocument
	if err := decodeStrict(string(raw), &doc); err != nil {
		return GuestHome{}, fmt.Errorf("agentauth: a home's document: %w", err)
	}

	g := GuestHome{Kind: doc.Kind}

	if doc.Ceph != nil {
		h := Home{FSID: doc.Ceph.FSID, FS: doc.Ceph.FS, Path: doc.Ceph.Path, Entity: doc.Ceph.Entity,
			Key: Secret(doc.Ceph.Key)}

		for _, m := range doc.Ceph.Monitors {
			addr, err := netip.ParseAddrPort(m)
			if err != nil {
				return GuestHome{}, errors.New("agentauth: a home's monitor is not an address and port")
			}

			h.Monitors = append(h.Monitors, addr)
		}

		g.Ceph = &h
	}

	if doc.NFS != nil {
		h, err := doc.NFS.home()
		if err != nil {
			return GuestHome{}, err
		}

		g.NFS = &h
	}

	// A DOCUMENT OF ONE KIND CARRIES THAT KIND'S FIELDS ALONE.
	if (g.Kind != HomeKindCephFS && g.Ceph != nil) || (g.Kind != HomeKindNFS && g.NFS != nil) {
		return GuestHome{}, errors.New("agentauth: a home carries another kind's document")
	}

	if err := g.Validate(); err != nil {
		return GuestHome{}, err
	}

	return g, nil
}

func (g GuestHome) redacted() string {
	switch {
	case g.Ceph != nil:
		return "agentauth.GuestHome{" + g.Kind + " " + g.Ceph.redacted() + "}"
	case g.NFS != nil:
		return "agentauth.GuestHome{" + g.Kind + " " + g.NFS.FileSystem + " " + g.NFS.AccessPoint + "}"
	case g.Kind != "":
		return "agentauth.GuestHome{" + g.Kind + "}"
	default:
		return "agentauth.GuestHome{none}"
	}
}

// String covers %v and %s.
func (g GuestHome) String() string { return g.redacted() }

// GoString covers %#v.
func (g GuestHome) GoString() string { return g.redacted() }

// Format catches every other verb.
func (g GuestHome) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, g.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing the key.
func (g GuestHome) MarshalJSON() ([]byte, error) { return json.Marshal(g.redacted()) }

// LogValue is the slog-safe rendering.
func (g GuestHome) LogValue() slog.Value { return slog.StringValue(g.redacted()) }
