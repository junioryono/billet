package nodeapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

const (
	homeSecret = "HOME-SECRET-DO-NOT-LEAK"
	homeToken  = "HOME-SESSION-TOKEN-DO-NOT-LEAK"
)

func anEFSHome() WorkspaceDelivery {
	return WorkspaceDelivery{Kind: DeliveryHome, Home: &HomeDelivery{
		Backend: config.HomesEFS, Owner: HomeOwner{Org: 42, User: 7},
		EFS: &EFSHomeDelivery{
			FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: "fsap-0123456789abcdef0",
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
			MountTargets:   []string{"10.2.1.10", "10.2.2.10"}, UID: 1000000001,
			AccessKeyID: "ASIAEXAMPLEEXAMPLE12", SecretAccessKey: NewCredential(homeSecret),
			SessionToken: NewCredential(homeToken), ExpiresAt: time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC),
		},
	}}
}

// cephKey is a cephx secret's shape, 28 bytes once decoded, and is what must never be
// rendered.
const cephKey = "AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg=="

func aCephHome() WorkspaceDelivery {
	return WorkspaceDelivery{Kind: DeliveryHome, Home: &HomeDelivery{
		Backend: config.HomesCephFS, Owner: HomeOwner{Org: 42, User: 7},
		Ceph: &CephHomeDelivery{
			FSID: "3ca15a40-d93c-4e23-8289-ff75d0d39b85", Monitors: []string{"10.20.0.5:3300", "10.20.0.6:3300"},
			FS: "homes", Path: "/volumes/billet/h0123/abcd",
			Entity: "billet-home-homes-billet-h0123-0123456789abcdef0123456789abcdef", Key: NewCredential(cephKey),
		},
	}}
}

func TestAHomeIsCheckedWhole(t *testing.T) {
	t.Parallel()

	if err := anEFSHome().Check(); err != nil {
		t.Fatalf("a whole EFS home was refused: %v", err)
	}

	if err := aCephHome().Check(); err != nil {
		t.Fatalf("a whole cephfs home was refused: %v", err)
	}

	// A CEPHFS HOME WITH NO KEY IS ONE ONLY A NODE THAT PROVISIONS COULD ATTACH (#1157), and
	// each part of the key's home is held to what the guest's document holds it to.
	for name, change := range map[string]func(*WorkspaceDelivery){
		"no subvolume or key": func(d *WorkspaceDelivery) { d.Home.Ceph = nil },
		"EFS's beside it":     func(d *WorkspaceDelivery) { d.Home.EFS = anEFSHome().Home.EFS },
		"an EFS home with it": func(d *WorkspaceDelivery) {
			d.Home.Backend, d.Home.EFS = config.HomesEFS, anEFSHome().Home.EFS
		},
		"no fsid":                 func(d *WorkspaceDelivery) { d.Home.Ceph.FSID = "cluster" },
		"no monitor":              func(d *WorkspaceDelivery) { d.Home.Ceph.Monitors = nil },
		"a monitor with no port":  func(d *WorkspaceDelivery) { d.Home.Ceph.Monitors = []string{"10.20.0.5"} },
		"an IPv6 monitor":         func(d *WorkspaceDelivery) { d.Home.Ceph.Monitors = []string{"[fd00::1]:3300"} },
		"a volume of two tokens":  func(d *WorkspaceDelivery) { d.Home.Ceph.FS = "homes=x" },
		"an entity with a comma":  func(d *WorkspaceDelivery) { d.Home.Ceph.Entity = "a,b" },
		"a path outside volumes":  func(d *WorkspaceDelivery) { d.Home.Ceph.Path = "/" },
		"a path that climbs":      func(d *WorkspaceDelivery) { d.Home.Ceph.Path = "/volumes/billet/../x" },
		"no key":                  func(d *WorkspaceDelivery) { d.Home.Ceph.Key = nil },
		"a key that is not cephx": func(d *WorkspaceDelivery) { d.Home.Ceph.Key = NewCredential("not-a-key") },
	} {
		d := aCephHome()
		change(&d)

		err := d.Check()
		if err == nil {
			t.Errorf("a cephfs home with %s was accepted", name)

			continue
		}

		if strings.Contains(err.Error(), cephKey) {
			t.Errorf("%s: the refusal quotes the key: %v", name, err)
		}
	}

	for name, change := range map[string]func(*WorkspaceDelivery){
		"no home":                   func(d *WorkspaceDelivery) { d.Home = nil },
		"another kind's fields":     func(d *WorkspaceDelivery) { d.Repository = "acme/web" },
		"a backend nothing defines": func(d *WorkspaceDelivery) { d.Home.Backend = "nfs" },
		"no owner":                  func(d *WorkspaceDelivery) { d.Home.Owner = HomeOwner{} },
		"an EFS home with nothing":  func(d *WorkspaceDelivery) { d.Home.EFS = nil },
		"a cephfs home with EFS's":  func(d *WorkspaceDelivery) { d.Home.Backend = config.HomesCephFS },
		"no file system":            func(d *WorkspaceDelivery) { d.Home.EFS.FileSystem = "fs-X" },
		"no region":                 func(d *WorkspaceDelivery) { d.Home.EFS.Region = "west" },
		"no access point":           func(d *WorkspaceDelivery) { d.Home.EFS.AccessPoint = "" },
		"an ARN naming another": func(d *WorkspaceDelivery) {
			d.Home.EFS.AccessPointARN = strings.Replace(d.Home.EFS.AccessPointARN, "abcdef0", "abcdef1", 1)
		},
		"an ARN in another region": func(d *WorkspaceDelivery) {
			d.Home.EFS.AccessPointARN = strings.Replace(d.Home.EFS.AccessPointARN, "us-west-2", "us-east-1", 1)
		},
		"an ARN of another service": func(d *WorkspaceDelivery) {
			d.Home.EFS.AccessPointARN = strings.Replace(d.Home.EFS.AccessPointARN, "elasticfilesystem", "s3", 1)
		},
		"no mount target":       func(d *WorkspaceDelivery) { d.Home.EFS.MountTargets = nil },
		"an IPv6 mount target":  func(d *WorkspaceDelivery) { d.Home.EFS.MountTargets = []string{"fd00::1"} },
		"a mount target's name": func(d *WorkspaceDelivery) { d.Home.EFS.MountTargets = []string{"efs.example"} },
		"root's uid":            func(d *WorkspaceDelivery) { d.Home.EFS.UID = 0 },
		"no key id":             func(d *WorkspaceDelivery) { d.Home.EFS.AccessKeyID = "" },
		"no secret":             func(d *WorkspaceDelivery) { d.Home.EFS.SecretAccessKey = nil },
		"no session token":      func(d *WorkspaceDelivery) { d.Home.EFS.SessionToken = NewCredential("") },
		"no expiry":             func(d *WorkspaceDelivery) { d.Home.EFS.ExpiresAt = time.Time{} },
	} {
		d := anEFSHome()
		change(&d)

		err := d.Check()
		if err == nil {
			t.Errorf("%s was accepted", name)

			continue
		}

		if strings.Contains(err.Error(), homeSecret) || strings.Contains(err.Error(), homeToken) {
			t.Errorf("%s: the refusal quotes the credential: %v", name, err)
		}
	}

	for name, d := range map[string]WorkspaceDelivery{
		"a token carrying a home": {Kind: DeliveryRepositoryToken, Repository: "a/b", Token: NewCredential("t"),
			ExpiresAt: time.Now(), Home: anEFSHome().Home},
		"secrets carrying a home": {Kind: DeliveryWorkspaceSecrets, Secrets: &SecretSet{Epoch: 1, Sequence: 1},
			Home: anEFSHome().Home},
	} {
		if err := d.Check(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// AN EFS HOME'S CREDENTIAL RENDERS REDACTED THROUGH FMT AND SLOG, AND WHOLE ON THE WIRE.
func TestAHomesCredentialIsRedactedEverywhereButTheWire(t *testing.T) {
	t.Parallel()

	d := anEFSHome()
	ws := WorkspaceCommand{Compute: "c1", Workspace: "w1", Deliveries: WorkspaceDeliveries{d}}
	ceph := aCephHome()
	cephWS := WorkspaceCommand{Compute: "c1", Workspace: "w1", Deliveries: WorkspaceDeliveries{ceph}}

	probe := HomeProbe{EFS: d.Home.EFS}

	for name, value := range map[string]any{"delivery": d, "home": *d.Home, "efs": *d.Home.EFS, "command": ws,
		"deliveries": ws.Deliveries, "cephfs delivery": ceph, "cephfs home": *ceph.Home, "ceph": *ceph.Home.Ceph,
		"cephfs command": cephWS, "probe": probe, "a probe's pointer": &probe,
		"a probe's command": WorkspaceCommand{HomeProbe: &probe}} {
		var text, js bytes.Buffer

		slog.New(slog.NewTextHandler(&text, nil)).Info("x", "value", value)
		slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "value", value)

		outs := []string{text.String(), js.String()}
		for _, verb := range []string{"%v", "%+v", "%#v", "%p", "%w", "%t", "%x"} {
			outs = append(outs, fmt.Sprintf(verb, value))
		}

		for _, out := range outs {
			for _, secret := range []string{homeSecret, homeToken, cephKey} {
				if strings.Contains(out, secret) || strings.Contains(out, fmt.Sprintf("%x", secret)) {
					t.Errorf("the %s rendered its credential: %s", name, out)
				}
			}
		}
	}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	var back WorkspaceDelivery
	if err := json.Unmarshal(raw, &back); err != nil || back.Home == nil || back.Home.EFS == nil ||
		back.Home.EFS.SecretAccessKey.Reveal() != homeSecret || back.Home.EFS.SessionToken.Reveal() != homeToken {
		t.Fatalf("the wire did not carry the credential the node needs: %s, %v", raw, err)
	}

	if err := back.Check(); err != nil {
		t.Errorf("a home read back from the wire was refused: %v", err)
	}

	raw, err = json.Marshal(ceph)
	if err != nil {
		t.Fatal(err)
	}

	var cephBack WorkspaceDelivery
	if err := json.Unmarshal(raw, &cephBack); err != nil || cephBack.Home == nil || cephBack.Home.Ceph == nil ||
		cephBack.Home.Ceph.Key.Reveal() != cephKey || cephBack.Check() != nil {
		t.Fatalf("the wire did not carry the cephfs key the guest needs: %v", err)
	}
}

// A DESTROY'S HOME NAMES NO KEY (#1157): the key is the control plane's to revoke, so a
// destroy or a removal naming one is refused, and one naming the owner alone is not.
func TestADestroyNamesACephHomeWithoutItsKey(t *testing.T) {
	t.Parallel()

	named := HomeDelivery{Backend: config.HomesCephFS, Owner: HomeOwner{Org: 42, User: 7}}
	if err := named.CheckNamed(); err != nil {
		t.Fatalf("a cephfs home named by its owner alone was refused: %v", err)
	}

	if err := aCephHome().Home.CheckNamed(); err == nil {
		t.Error("a destroy naming a cephfs home's key was accepted")
	}

	efs := HomeDelivery{Backend: config.HomesEFS, Owner: HomeOwner{Org: 42, User: 7}, Ceph: aCephHome().Home.Ceph}
	if err := efs.CheckNamed(); err == nil {
		t.Error("a destroy naming an EFS home with a cephfs key was accepted")
	}
}

func TestACapabilityServesTheHomesItLists(t *testing.T) {
	t.Parallel()

	c := WorkspaceCapability{Homes: []HomeBackend{{Kind: config.HomesEFS}}}
	if !c.ServesHome(config.HomesEFS) || c.ServesHome(config.HomesCephFS) {
		t.Errorf("ServesHome does not answer by the list: %+v", c)
	}

	if (WorkspaceCapability{}).ServesHome(config.HomesEFS) {
		t.Error("a capability listing nothing serves a home")
	}
}

// A START'S PERSISTED DIRECTORIES (#1339) are held to config's one rule wherever a home is
// checked, and carried by the wire as written.
func TestAHomesPersistedDirectoriesAreHeldToTheOneRule(t *testing.T) {
	t.Parallel()

	for _, d := range []WorkspaceDelivery{anEFSHome(), aCephHome()} {
		d.Home.Persist = []string{".aws/sso", ".config/gcloud"}
		if err := d.Check(); err != nil {
			t.Fatalf("a %s home persisting two directories was refused: %v", d.Home.Backend, err)
		}

		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}

		var back WorkspaceDelivery
		if err := json.Unmarshal(raw, &back); err != nil || back.Home == nil ||
			strings.Join(back.Home.Persist, ",") != ".aws/sso,.config/gcloud" {
			t.Fatalf("the wire did not carry the persisted directories: %v, %s", err, raw)
		}

		for _, bad := range [][]string{{"/etc"}, {".ssh"}, {".aws", ".aws/sso"}, {"a/../b"}} {
			d.Home.Persist = bad
			if err := d.Check(); err == nil || !strings.Contains(err.Error(), "a home's persisted directories") {
				t.Errorf("a %s home persisting %q was not refused by the rule: %v", d.Home.Backend, bad, err)
			}
		}
	}
}

// A DESTROY LINKS NOTHING: a home it names carrying persisted directories is refused.
func TestADestroyNamesNoPersistedDirectories(t *testing.T) {
	t.Parallel()

	for _, backend := range []string{config.HomesCephFS, config.HomesEFS} {
		named := HomeDelivery{Backend: backend, Owner: HomeOwner{Org: 42, User: 7}}
		if err := named.CheckNamed(); err != nil {
			t.Fatalf("a %s home named by its owner alone was refused: %v", backend, err)
		}

		named.Persist = []string{".aws/sso"}
		if err := named.CheckNamed(); err == nil || !strings.Contains(err.Error(), "persisted directories") {
			t.Errorf("a destroy naming a %s home with persisted directories was not refused: %v", backend, err)
		}
	}
}
