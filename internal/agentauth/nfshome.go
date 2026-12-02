package agentauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"regexp"
	"time"
)

// HomeKindNFS is a home the guest mounts with its kernel's NFS 4.1 client at its own
// gateway, where its node carries it to an EFS mount target through a tunnel of its own
// (#1178). The guest holds no credential for it.
const HomeKindNFS = "nfs"

// NFSPort is where a guest mounts its NFS home, on its gateway.
const NFSPort = 2049

var (
	efsFileSystemRe  = regexp.MustCompile(`^fs-[0-9a-f]{8,40}$`)
	efsAccessPointRe = regexp.MustCompile(`^fsap-[0-9a-f]{8,40}$`)
)

// NFSHome is what a guest mounts an NFS home by: its gateway and port, and, so a launch
// asked again can tell it is the same home, the file system, access point and uid it
// reaches. No credential: the node's tunnel holds that.
type NFSHome struct {
	// Server is the guest's gateway, filled by the provider when the home is pushed, since
	// the attacher runs before the guest's network exists; Document refuses one unset.
	Server      netip.Addr
	Port        uint16
	FileSystem  string
	AccessPoint string
	UID         int64
}

// Validate refuses an NFS home that is not one a guest could mount: the port is NFS's,
// the access point and file system are EFS's, and a server, when set, is IPv4.
func (h NFSHome) Validate() error {
	switch {
	case h.Port != NFSPort:
		return fmt.Errorf("agentauth: an nfs home is mounted on port %d, not %d", h.Port, NFSPort)
	case !efsFileSystemRe.MatchString(h.FileSystem):
		return errors.New("agentauth: an nfs home names no EFS file system")
	case !efsAccessPointRe.MatchString(h.AccessPoint):
		return errors.New("agentauth: an nfs home names no EFS access point")
	case h.UID <= 0:
		return errors.New("agentauth: an nfs home names no uid")
	case h.Server.IsValid() && !h.Server.Is4():
		return errors.New("agentauth: an nfs home's server is not an IPv4 address")
	}

	return nil
}

// nfsHomeDocument is an NFS home as the guest's receiver reads it.
type nfsHomeDocument struct {
	Server      string `json:"server"`
	Port        uint16 `json:"port"`
	FileSystem  string `json:"file_system"`
	AccessPoint string `json:"access_point"`
	UID         int64  `json:"uid"`
}

func (h NFSHome) document() (*nfsHomeDocument, error) {
	if !h.Server.Is4() {
		return nil, errors.New("agentauth: an nfs home names no server its guest could mount")
	}

	return &nfsHomeDocument{Server: h.Server.String(), Port: h.Port, FileSystem: h.FileSystem,
		AccessPoint: h.AccessPoint, UID: h.UID}, nil
}

func (d nfsHomeDocument) home() (NFSHome, error) {
	server, err := netip.ParseAddr(d.Server)
	if err != nil || !server.Is4() {
		return NFSHome{}, errors.New("agentauth: an nfs home's server is not an IPv4 address")
	}

	return NFSHome{Server: server, Port: d.Port, FileSystem: d.FileSystem, AccessPoint: d.AccessPoint, UID: d.UID},
		nil
}

// EFSHome is an EFS home's credential as a node holds it for one compute (#1177): one
// owner's access point, its mount targets, and an hour's credential the control plane
// minted under a session policy naming that access point alone. Held in memory only, and
// never in the node's record of the home.
type EFSHome struct {
	FileSystem      string
	Region          string
	AccessPoint     string
	AccessPointARN  string
	MountTargets    []netip.Addr
	UID             int64
	AccessKeyID     string
	SecretAccessKey Secret
	SessionToken    Secret
	ExpiresAt       time.Time
}

// Validate refuses a credential a tunnel could not be made with.
func (e EFSHome) Validate() error {
	switch {
	case !efsFileSystemRe.MatchString(e.FileSystem):
		return errors.New("agentauth: an EFS home names no file system")
	case !efsAccessPointRe.MatchString(e.AccessPoint):
		return errors.New("agentauth: an EFS home names no access point")
	case e.Region == "":
		return errors.New("agentauth: an EFS home names no region")
	case len(e.MountTargets) == 0:
		return errors.New("agentauth: an EFS home names no mount target")
	case e.UID <= 0:
		return errors.New("agentauth: an EFS home names no uid")
	case e.AccessKeyID == "" || e.SecretAccessKey == "" || e.SessionToken == "":
		return errors.New("agentauth: an EFS home carries no whole credential")
	case e.ExpiresAt.IsZero():
		return errors.New("agentauth: an EFS home's credential names no expiry")
	}

	for _, t := range e.MountTargets {
		if !t.Is4() {
			return errors.New("agentauth: an EFS home's mount target is not an IPv4 address")
		}
	}

	return nil
}

func (e EFSHome) redacted() string {
	return "agentauth.EFSHome{" + e.FileSystem + " " + e.AccessPoint + " [credential redacted]}"
}

// String covers %v and %s.
func (e EFSHome) String() string { return e.redacted() }

// GoString covers %#v.
func (e EFSHome) GoString() string { return e.redacted() }

// Format catches every other verb.
func (e EFSHome) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, e.redacted()); err != nil {
		return
	}
}

// MarshalJSON keeps a structural serializer from writing the credential.
func (e EFSHome) MarshalJSON() ([]byte, error) { return json.Marshal(e.redacted()) }

// LogValue is the slog-safe rendering.
func (e EFSHome) LogValue() slog.Value { return slog.StringValue(e.redacted()) }
