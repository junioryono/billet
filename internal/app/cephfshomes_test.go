package app

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

const (
	cephTestFSID = "3ca15a40-d93c-4e23-8289-ff75d0d39b85"
	cephTestKey  = "AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg=="
	cephCompute  = "0123456789abcdef0123456789abcdef"
)

// fakeCephClient is the cluster as CephFSHomes asks it: it answers each Where in turn
// from wheres (the last answer repeating), and records each revocation.
type fakeCephClient struct {
	mu        sync.Mutex
	wheres    []string
	asked     int
	revokeErr error
	revoked   []string
	// ensured and revokedFor are the owners Ensure and Revoke were asked for, in order.
	ensured, revokedFor []agentauth.Owner
	// conf and confRaw, when set, are the ceph.conf every command must find as it runs, and
	// what it must hold: a command run before the copy was put back fails, as the ceph
	// client would on a conf that is not there.
	conf, confRaw string
}

// confHeld is nil when the conf f's commands name holds what was pinned, as a command
// running now would read it.
func (f *fakeCephClient) confHeld() error {
	if f.conf == "" {
		return nil
	}

	got, err := os.ReadFile(f.conf)
	if err != nil || string(got) != f.confRaw {
		return fmt.Errorf("the command's conf reads %q: %w", got, err)
	}

	return nil
}

func (*fakeCephClient) Name(owner agentauth.Owner) string {
	return "h" + strconv.FormatInt(owner.Org, 10) + "x" + strconv.FormatInt(owner.User, 10)
}

func (*fakeCephClient) Entity(name, compute string) string {
	return "billet-home-homes-billet-" + name + "-" + compute
}

func (f *fakeCephClient) Ensure(_ context.Context, owner agentauth.Owner, compute string) (agentauth.Home, error) {
	f.mu.Lock()
	f.ensured = append(f.ensured, owner)
	f.mu.Unlock()

	if err := f.confHeld(); err != nil {
		return agentauth.Home{}, err
	}

	// AS THE STORE ANSWERS A KEY ASKED FOR WHAT IS NOT A COMPUTE'S ID.
	if len(compute) != 32 {
		return agentauth.Home{}, ceph.ErrNotACompute
	}

	return agentauth.Home{FSID: cephTestFSID, Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
		FS: "homes", Path: "/volumes/billet/h1/x", Entity: f.Entity(f.Name(owner), compute),
		Key: agentauth.Secret(cephTestKey)}, owner.Validate()
}

func (f *fakeCephClient) Revoke(_ context.Context, owner agentauth.Owner, compute string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.confHeld(); err != nil {
		return err
	}

	f.revokedFor = append(f.revokedFor, owner)

	if f.revokeErr != nil {
		return f.revokeErr
	}

	f.revoked = append(f.revoked, compute)

	return nil
}

func (f *fakeCephClient) Where(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.confHeld(); err != nil {
		return "", err
	}

	at := min(f.asked, len(f.wheres)-1)
	f.asked++

	// AN EMPTY ANSWER IS A CLUSTER THAT DID NOT SAY.
	if f.wheres[at] == "" {
		return "", errors.New("the monitors did not answer")
	}

	return f.wheres[at], nil
}

func (*fakeCephClient) WhereOf(fsid string) string { return "cephfs " + fsid + " homes/billet" }

// A CEPHFS HOME CARRIES ITS OWNER AND THE KEY THE CONTROL PLANE AUTHORIZED FOR ITS COMPUTE
// (#1157), which the wire takes whole and renders redacted; nothing of it lapses, and a
// destroy names it without its key.
func TestACephFSHomeCarriesTheKeyItsComputeMountsWith(t *testing.T) {
	t.Parallel()

	place := "cephfs " + cephTestFSID + " homes/billet"
	client := &fakeCephClient{wheres: []string{place}}
	h := &CephFSHomes{homes: client}

	home, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{ID: cephCompute})
	if err != nil || home.Backend != config.HomesCephFS || home.Owner != (nodeapi.HomeOwner{Org: 42, User: 7}) ||
		home.EFS != nil || home.Ceph == nil || home.Ceph.Key.Reveal() != cephTestKey ||
		home.Ceph.Monitors[0] != "10.20.0.5:3300" || h.RenewAfter() != 0 {
		t.Fatalf("a cephfs home = %+v, %v", home, err)
	}

	// THE KEY IS THE COMPUTE'S, MADE FOR THE WORKSPACE'S OWNER: one made for another compute, or
	// another owner, would be another guest's.
	if !strings.HasSuffix(home.Ceph.Entity, "-"+cephCompute) || len(client.ensured) != 1 ||
		client.ensured[0] != (agentauth.Owner{Org: 42, User: 7}) {
		t.Errorf("the key is %s, made for %+v, want compute %s's for 42/7", home.Ceph.Entity, client.ensured, cephCompute)
	}

	if err := (nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &home}).Check(); err != nil {
		t.Errorf("the wire refuses a cephfs home: %v", err)
	}

	if got, err := h.Given(home); err != nil || got != place {
		t.Errorf("the home was given at %q, %v, want %s", got, err, place)
	}

	named, ok, err := h.Named(t.Context(), ownedWorkspace(42, 7))
	if err != nil || !ok || named.Ceph != nil || named.CheckNamed() != nil {
		t.Errorf("a destroy names %+v, %t, %v, want the owner and no key", named, ok, err)
	}

	if _, err := h.Home(t.Context(), ownedWorkspace(0, 7), workspace.Compute{ID: cephCompute}); !errors.Is(err,
		workspacectl.ErrHomeRefused) {
		t.Errorf("an owner without ids = %v, want refused", err)
	}

	// A KEY FOR WHAT IS NOT A COMPUTE CAN NEVER BE MADE, so its start ends rather than waits.
	if _, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{ID: "not-a-compute"}); !errors.Is(err,
		workspacectl.ErrHomeRefused) {
		t.Errorf("a key for what is not a compute = %v, want refused", err)
	}
}

// THE HOMES CLUSTER'S ceph.conf IS PINNED AT START: the store every command runs through
// is built naming a copy of the conf as it was then, under the conf's own file name (the
// ceph client takes its cluster's name from it), its own and no one else's, so a conf
// repointed on disk cannot move the cluster under keys this process gave or revokes; and a
// copy something removed or changed is put back before the next command.
func TestTheHomesClustersConfIsPinnedAtStart(t *testing.T) {
	t.Parallel()

	conf := filepath.Join(t.TempDir(), "homes.conf")
	if err := os.WriteFile(conf, []byte("[global]\nmon_host = 10.20.0.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeCephClient{wheres: []string{"cephfs " + cephTestFSID + " homes/billet"}}

	var built config.CephFSHomesConfig

	h, err := newCephFSHomes(config.CephFSHomesConfig{ConfPath: conf, FS: "homes", Group: "billet"}, "dep",
		func(cfg config.CephFSHomesConfig, _ string) (cephHomesClient, error) {
			built = cfg
			client.conf, client.confRaw = cfg.ConfPath, "[global]\nmon_host = 10.20.0.5\n"

			return client, nil
		})
	if err != nil {
		t.Fatalf("newCephFSHomes: %v", err)
	}

	pinned := built.ConfPath
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(pinned)) })

	if pinned == conf || filepath.Base(pinned) != "homes.conf" || built.FS != "homes" || h.conf.path != pinned {
		t.Fatalf("the store was built with %+v, the conf kept at %s, want the same block naming a copy called "+
			"homes.conf", built, h.conf.path)
	}

	if err := os.WriteFile(conf, []byte("[global]\nmon_host = 10.99.0.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	readPinned := func(what string) {
		t.Helper()

		got, err := os.ReadFile(pinned)
		if err != nil || string(got) != "[global]\nmon_host = 10.20.0.5\n" {
			t.Fatalf("%s, the pinned conf reads %q, %v, want the conf as it was at start", what, got, err)
		}

		for path, want := range map[string]os.FileMode{pinned: 0o600, filepath.Dir(pinned): 0o700} {
			st, err := os.Stat(path)
			if err != nil {
				t.Fatalf("%s, %s: %v", what, path, err)
			}

			if st.Mode().Perm() != want {
				t.Errorf("%s, %s is %v, want %v", what, path, st.Mode().Perm(), want)
			}
		}
	}

	readPinned("after the conf was repointed")

	// EVERY COMMAND PUTS THE COPY BACK FIRST: one removed with its directory, as a cleaner
	// of temporary files does, and one changed.
	owner := nodeapi.HomeOwner{Org: 42, User: 7}

	for name, command := range map[string]func() error{
		"Where": func() error { _, err := h.Where(t.Context()); return err },
		"Home": func() error {
			_, err := h.Home(t.Context(), ownedWorkspace(42, 7), workspace.Compute{ID: cephCompute})

			return err
		},
		"Revoke": func() error {
			return h.Revoke(t.Context(), owner, cephCompute, "cephfs "+cephTestFSID+" homes/billet",
				h.Entity(owner, cephCompute))
		},
	} {
		if err := os.RemoveAll(filepath.Dir(pinned)); err != nil {
			t.Fatal(err)
		}

		if err := command(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		readPinned(name + " after the copy was removed")

		if err := os.WriteFile(pinned, []byte("[global]\nmon_host = 10.66.0.5\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := command(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		readPinned(name + " after the copy was changed")
	}

	// A LINK AT THE COPY'S NAME IS NEVER READ THROUGH, even to the same bytes: the operator's
	// conf it names could change under the next command. It is replaced by a file.
	same := filepath.Join(t.TempDir(), "same.conf")
	if err := os.WriteFile(same, []byte("[global]\nmon_host = 10.20.0.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(pinned); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(same, pinned); err != nil {
		t.Fatal(err)
	}

	if _, err := h.Where(t.Context()); err != nil {
		t.Fatalf("Where over a link at the copy's name: %v", err)
	}

	if st, err := os.Lstat(pinned); err != nil {
		t.Fatalf("the copy's name after a command: %v", err)
	} else if !st.Mode().IsRegular() {
		t.Errorf("the copy's name holds %v after a command, want the copy as a file", st.Mode())
	}

	// A DIRECTORY ANOTHER COULD ENTER IS NEVER TRUSTED: the cluster is not asked.
	if err := os.Chmod(filepath.Dir(pinned), 0o755); err != nil {
		t.Fatal(err)
	}

	asked := client.asked

	if _, err := h.Where(t.Context()); err == nil || !strings.Contains(err.Error(), "not 0700") ||
		client.asked != asked {
		t.Errorf("a conf in a directory others may enter = %v, the cluster asked %d more times, want refused unasked",
			err, client.asked-asked)
	}

	// NOR IS A LINK IN THE DIRECTORY'S PLACE, though what it names is 0700 and this user's.
	if err := os.RemoveAll(filepath.Dir(pinned)); err != nil {
		t.Fatal(err)
	}

	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, filepath.Dir(pinned)); err != nil {
		t.Fatal(err)
	}

	asked = client.asked

	if _, err := h.Where(t.Context()); err == nil || !strings.Contains(err.Error(), "is not a directory") ||
		client.asked != asked {
		t.Errorf("a conf behind a link in its directory's place = %v, the cluster asked %d more times, want "+
			"refused unasked", err, client.asked-asked)
	}

	if _, err := pinCephConf(filepath.Join(t.TempDir(), "absent.conf")); err == nil ||
		!strings.Contains(err.Error(), "read the homes cluster's ceph.conf") {
		t.Errorf("a conf that is not there pinned: %v, want its read refused", err)
	}
}

// A CONTROL PLANE WHOSE HOMES CANNOT BE BUILT LEAVES NO COPY OF ITS CONF BEHIND.
func TestAFailedHomesConstructionRemovesItsConf(t *testing.T) {
	t.Parallel()

	conf := filepath.Join(t.TempDir(), "ceph.conf")
	if err := os.WriteFile(conf, []byte("[global]\nmon_host = 10.20.0.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var pinned string

	_, err := newCephFSHomes(config.CephFSHomesConfig{ConfPath: conf, FS: "homes", Group: "billet"}, "dep",
		func(cfg config.CephFSHomesConfig, _ string) (cephHomesClient, error) {
			pinned = cfg.ConfPath

			return nil, errors.New("no ceph client")
		})
	if err == nil || !strings.Contains(err.Error(), "no ceph client") {
		t.Fatalf("newCephFSHomes = %v, want the store's refusal", err)
	}

	if pinned == "" || pinned == conf {
		t.Fatalf("the store was asked with %q, want a copy", pinned)
	}

	if _, err := os.Stat(filepath.Dir(pinned)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed construction left its copy's directory: %v", err)
	}
}

// A KEY IS REVOKED ONLY WHERE IT WAS GIVEN, proved there before and after: a control plane
// whose homes are elsewhere now, or moved during the revocation, cannot tell, and the key
// stays owed.
func TestACephFSKeyIsRevokedOnlyWhereItWasGiven(t *testing.T) {
	t.Parallel()

	place := "cephfs " + cephTestFSID + " homes/billet"
	other := "cephfs 0b7e5a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"
	owner := nodeapi.HomeOwner{Org: 42, User: 7}

	for _, tc := range []struct {
		name    string
		wheres  []string
		want    string
		revoked int
	}{
		{"its own place", []string{place}, "", 1},
		{"another place now", []string{other}, "cannot be told here", 0},
		{"moved while revoked", []string{place, other}, "moved to", 1},
		{"no answer before", []string{""}, "could not be told", 0},
		{"no answer after", []string{place, ""}, "after the revocation", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeCephClient{wheres: tc.wheres}
			h := &CephFSHomes{homes: client}

			err := h.Revoke(t.Context(), owner, cephCompute, place, h.Entity(owner, cephCompute))

			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Revoke: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("Revoke = %v, want it to say %q", err, tc.want)
			}

			if len(client.revoked) != tc.revoked {
				t.Errorf("the cluster was asked %d revocations, want %d", len(client.revoked), tc.revoked)
			}

			for _, o := range client.revokedFor {
				if o != (agentauth.Owner{Org: owner.Org, User: owner.User}) {
					t.Errorf("a revocation named owner %+v, want %+v", o, owner)
				}
			}
		})
	}

	unanswered := errors.New("the volumes module did not answer")

	client := &fakeCephClient{wheres: []string{place}, revokeErr: unanswered}
	h := &CephFSHomes{homes: client}

	if err := h.Revoke(t.Context(), owner, cephCompute, place, h.Entity(owner, cephCompute)); !errors.Is(err,
		unanswered) {
		t.Error("a revocation the cluster did not prove was answered revoked")
	}

	// A KEY RECORDED UNDER A NAME THIS CONTROL PLANE WOULD NOT GIVE IT NOW is never asked of
	// the cluster: the absence it would prove is another name's.
	client = &fakeCephClient{wheres: []string{place}}
	h = &CephFSHomes{homes: client}

	if err := h.Revoke(t.Context(), owner, cephCompute, place, "billet-home-other-"+cephCompute); err == nil ||
		!strings.Contains(err.Error(), "cannot be told here") || len(client.revokedFor) != 0 || client.asked != 0 {
		t.Errorf("a revocation of another name = %v, with %d revocations asked and %d places, want refused unasked",
			err, len(client.revokedFor), client.asked)
	}
}

// A SNAPSHOT IS TAKEN AWAY ALONE: its removal takes the copy and its directory once nothing
// else is in it, and never what else its directory's name holds.
func TestAHomesConfSnapshotIsRemovedAlone(t *testing.T) {
	t.Parallel()

	conf := filepath.Join(t.TempDir(), "ceph.conf")
	if err := os.WriteFile(conf, []byte("[global]\nmon_host = 10.20.0.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pinned, remove, err := PinnedHomesConf(conf)
	if err != nil {
		t.Fatalf("PinnedHomesConf: %v", err)
	}

	dir := filepath.Dir(pinned)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	other := filepath.Join(dir, "not-billets")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	remove()

	if _, err := os.Stat(pinned); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the copy is still there after its removal: %v", err)
	}

	if _, err := os.Stat(other); err != nil {
		t.Errorf("a removal took what else its directory held: %v", err)
	}

	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}

	// ALONE IN ITS DIRECTORY, THE COPY TAKES THE DIRECTORY WITH IT.
	pinned, remove, err = PinnedHomesConf(conf)
	if err != nil {
		t.Fatalf("PinnedHomesConf: %v", err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(pinned)) })

	remove()

	if _, err := os.Stat(filepath.Dir(pinned)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a snapshot alone in its directory left the directory: %v", err)
	}
}
