package agentauth

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

// efsSecret and efsToken are an EFS home's credential, which no rendering but the
// tunnel's own may show.
const (
	efsSecret = "efsSecretEXAMPLEEXAMPLEEXAMPLEEXAMPLE1234"
	efsToken  = "efsTokenEXAMPLEEXAMPLEEXAMPLEEXAMPLEEXAMPLEEXAMPLE"
)

func anEFSHome() EFSHome {
	return EFSHome{FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: "fsap-0123456789abcdef0",
		AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
		MountTargets:   []netip.Addr{netip.MustParseAddr("10.2.0.10")}, UID: 1_000_000_001,
		AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: Secret(efsSecret), SessionToken: Secret(efsToken),
		ExpiresAt: time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)}
}

func anNFSHome() NFSHome {
	return NFSHome{Server: netip.MustParseAddr("172.16.0.1"), Port: NFSPort, FileSystem: "fs-0123456789abcdef0",
		AccessPoint: "fsap-0123456789abcdef0", UID: 1_000_000_001}
}

// AN EFS HOME'S CREDENTIAL IS HIDDEN BY EVERY RENDERING, alone and in the request that
// carries it to the attacher.
func TestAnEFSHomesCredentialNeverRenders(t *testing.T) {
	t.Parallel()

	home := anEFSHome()

	for name, v := range map[string]any{
		"EFSHome":     home,
		"HomeRequest": HomeRequest{Backend: "efs", Owner: Owner{Org: 1, User: 2}, EFS: &home},
	} {
		for _, got := range renderingsOf(t, v) {
			for _, secret := range []string{efsSecret, efsToken} {
				if strings.Contains(got, secret) {
					t.Errorf("%s leaked its credential: %s", name, got)
				}
			}
		}
	}
}

// AN NFS HOME'S DOCUMENT NAMES ITS SERVER AND WHAT IT REACHES, AND READS BACK WHOLE; one
// whose server was never filled is no document, since its guest could mount nothing.
func TestAnNFSHomesDocumentReadsBack(t *testing.T) {
	t.Parallel()

	nfs := anNFSHome()

	raw, err := GuestHome{Kind: HomeKindNFS, NFS: &nfs}.Document()
	if err != nil {
		t.Fatalf("Document: %v", err)
	}

	back, err := ParseGuestHome(raw)
	if err != nil {
		t.Fatalf("ParseGuestHome: %v", err)
	}

	if back.Kind != HomeKindNFS || back.NFS == nil || *back.NFS != nfs || back.Ceph != nil {
		t.Fatalf("read back %#v, want the nfs home %v", back, nfs)
	}

	unserved := nfs
	unserved.Server = netip.Addr{}

	if _, err := (GuestHome{Kind: HomeKindNFS, NFS: &unserved}).Document(); err == nil {
		t.Error("an nfs home with no server became a document")
	}

	// VALID WITHOUT ONE, since the attacher answers it before the guest's network exists.
	if err := (GuestHome{Kind: HomeKindNFS, NFS: &unserved}).Validate(); err != nil {
		t.Errorf("an nfs home with its server yet to be filled is refused: %v", err)
	}

	good := string(raw)

	for name, doc := range map[string]string{
		"another port":      strings.Replace(good, `"port":2049`, `"port":2050`, 1),
		"an ipv6 server":    strings.Replace(good, `"server":"172.16.0.1"`, `"server":"fd00::1"`, 1),
		"no server":         strings.Replace(good, `"server":"172.16.0.1"`, `"server":""`, 1),
		"no access point":   strings.Replace(good, `"access_point":"fsap-0123456789abcdef0"`, `"access_point":""`, 1),
		"another fs shape":  strings.Replace(good, `"file_system":"fs-0123456789abcdef0"`, `"file_system":"fs-x"`, 1),
		"no uid":            strings.Replace(good, `"uid":1000000001`, `"uid":0`, 1),
		"named cephfs":      strings.Replace(good, `"kind":"nfs"`, `"kind":"cephfs"`, 1),
		"an unknown field":  strings.Replace(good, `"port":`, `"extra":1,"port":`, 1),
		"a second document": good + good,
	} {
		if doc == good {
			t.Fatalf("%s: the case changed nothing", name)
		}

		if _, err := ParseGuestHome([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	for name, g := range map[string]GuestHome{
		"an nfs home with none":           {Kind: HomeKindNFS},
		"an nfs home with a cephfs one":   func() GuestHome { h := aHome(); return GuestHome{Kind: HomeKindNFS, NFS: &nfs, Ceph: &h} }(),
		"a cephfs home with an nfs one":   func() GuestHome { h := aHome(); return GuestHome{Kind: HomeKindCephFS, NFS: &nfs, Ceph: &h} }(),
		"an nfs home on another port":     {Kind: HomeKindNFS, NFS: &NFSHome{Server: nfs.Server, Port: 111, FileSystem: nfs.FileSystem, AccessPoint: nfs.AccessPoint, UID: nfs.UID}},
		"an nfs home with an ipv6 server": {Kind: HomeKindNFS, NFS: &NFSHome{Server: netip.MustParseAddr("fd00::1"), Port: NFSPort, FileSystem: nfs.FileSystem, AccessPoint: nfs.AccessPoint, UID: nfs.UID}},
	} {
		if err := g.Validate(); err == nil {
			t.Errorf("%s is valid", name)
		}
	}
}

// AN EFS HOME A TUNNEL COULD NOT BE MADE WITH IS REFUSED, field by field.
func TestAnEFSHomeIsWholeOrRefused(t *testing.T) {
	t.Parallel()

	if err := anEFSHome().Validate(); err != nil {
		t.Fatalf("a whole EFS home is refused: %v", err)
	}

	for name, change := range map[string]func(*EFSHome){
		"no file system":   func(h *EFSHome) { h.FileSystem = "" },
		"no access point":  func(h *EFSHome) { h.AccessPoint = "fs-0123456789abcdef0" },
		"no region":        func(h *EFSHome) { h.Region = "" },
		"no mount target":  func(h *EFSHome) { h.MountTargets = nil },
		"an ipv6 target":   func(h *EFSHome) { h.MountTargets = []netip.Addr{netip.MustParseAddr("fd00::1")} },
		"no uid":           func(h *EFSHome) { h.UID = 0 },
		"no access key":    func(h *EFSHome) { h.AccessKeyID = "" },
		"no secret":        func(h *EFSHome) { h.SecretAccessKey = "" },
		"no session token": func(h *EFSHome) { h.SessionToken = "" },
		"no expiry":        func(h *EFSHome) { h.ExpiresAt = time.Time{} },
	} {
		h := anEFSHome()
		change(&h)

		if err := h.Validate(); err == nil {
			t.Errorf("an EFS home with %s is valid", name)
		}
	}
}
