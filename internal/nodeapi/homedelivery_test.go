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

func TestAHomeIsCheckedWhole(t *testing.T) {
	t.Parallel()

	if err := anEFSHome().Check(); err != nil {
		t.Fatalf("a whole EFS home was refused: %v", err)
	}

	ceph := WorkspaceDelivery{Kind: DeliveryHome, Home: &HomeDelivery{Backend: config.HomesCephFS,
		Owner: HomeOwner{Org: 1, User: 2}}}
	if err := ceph.Check(); err != nil {
		t.Fatalf("a cephfs home was refused: %v", err)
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

	probe := HomeProbe{EFS: d.Home.EFS}

	for name, value := range map[string]any{"delivery": d, "home": *d.Home, "efs": *d.Home.EFS, "command": ws,
		"deliveries": ws.Deliveries, "probe": probe, "a probe's pointer": &probe,
		"a probe's command": WorkspaceCommand{HomeProbe: &probe}} {
		var text, js bytes.Buffer

		slog.New(slog.NewTextHandler(&text, nil)).Info("x", "value", value)
		slog.New(slog.NewJSONHandler(&js, nil)).Info("x", "value", value)

		outs := []string{text.String(), js.String()}
		for _, verb := range []string{"%v", "%+v", "%#v", "%p", "%w", "%t", "%x"} {
			outs = append(outs, fmt.Sprintf(verb, value))
		}

		for _, out := range outs {
			for _, secret := range []string{homeSecret, homeToken} {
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
