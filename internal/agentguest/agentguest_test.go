package agentguest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
)

// THE HOME IS MOUNTED SECURE, ITS OWN, BOUNDED AND RECOVERING: the kernel client is given
// exactly these options beside its monitors and key, recover_session=clean among them, so
// a client the MDS blocklisted after a long drop reconnects by itself (2026-12-02).
func TestTheHomeIsMountedWithTheseOptions(t *testing.T) {
	t.Parallel()

	want := []string{"ms_mode=secure", "noshare", "mount_timeout=15", "recover_session=clean"}
	if got := mountOptions(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("the home's mount options are %q, want %q", got, want)
	}
}

// AN NFS HOME IS MOUNTED NFS 4.1 OVER TCP AT ITS SERVER'S PORT, HARD, WITH AWS'S TIMEOUTS
// FOR EFS, FROM A RESERVED PORT: exactly these options, and never noresvport, since the
// node's tunnel carries only a connection from a port only root in the guest can bind.
func TestAnNFSHomeIsMountedWithTheseOptions(t *testing.T) {
	t.Parallel()

	want := []string{"vers=4.1", "proto=tcp", "port=2049", "addr=172.16.0.1", "hard", "timeo=600", "retrans=2",
		"rsize=1048576", "wsize=1048576"}
	if got := nfsMountOptions("172.16.0.1", 2049); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("an nfs home's mount options are %q, want %q", got, want)
	}
}

// A HOME OF A KIND THE GUEST DOES NOT MOUNT, OR AN NFS HOME NAMING NO SERVER, IS REFUSED
// BEFORE ANYTHING IS MOUNTED.
func TestAnNFSHomeNamingNoServerIsRefused(t *testing.T) {
	t.Parallel()

	home := agentauth.GuestHome{Kind: agentauth.HomeKindNFS, NFS: &agentauth.NFSHome{Port: agentauth.NFSPort,
		FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001}}

	err := MountHome(home, filepath.Join(t.TempDir(), "home"), HomeOwner{UID: 1001, GID: 1001})
	if err == nil || !strings.Contains(err.Error(), "names no server") {
		t.Errorf("an nfs home naming no server answered %v, want it refused", err)
	}
}
