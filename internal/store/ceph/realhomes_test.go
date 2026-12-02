package ceph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
)

// GUEST ROOT IN ONE OWNER'S HOME CANNOT READ ANOTHER'S, THROUGH THE FILESYSTEM OR
// THROUGH OBJECTS (#513's done-when).
//
// Against a real cluster with a CephFS volume, through Homes as a node runs it: two
// owners' homes are provisioned, and then everything is asked as owner A, holding
// only A's key, which is all a guest holds. The filesystem half mounts with
// ceph-fuse, the same MDS enforcement a guest's kernel client meets, and needs root
// and /dev/fuse; without them it is skipped and says so.
//
// Opt-in: BILLET_TEST_CEPHFS_CONF names a ceph.conf, BILLET_TEST_CEPHFS_KEYRING the
// provisioning identity's keyring (its user is BILLET_TEST_CEPHFS_USER, default
// billet-homes, with the caps ProvisioningCaps names), and BILLET_TEST_CEPHFS_FS,
// BILLET_TEST_CEPHFS_GROUP and BILLET_TEST_CEPHFS_NETWORK the volume, an existing
// group and the public network. It creates two subvolumes and two keys and revokes
// both keys at the end; the subvolumes are left for the cluster's owner to remove,
// because the provisioning identity cannot.
func TestAnOwnersHomeIsClosedToAnotherOwner(t *testing.T) {
	conf := os.Getenv("BILLET_TEST_CEPHFS_CONF")
	if conf == "" {
		t.Skip("BILLET_TEST_CEPHFS_CONF is unset; this test provisions homes on a real CephFS volume and is opt-in")
	}

	user := os.Getenv("BILLET_TEST_CEPHFS_USER")
	if user == "" {
		user = config.DefaultHomesUser(os.Getenv("BILLET_TEST_CEPHFS_FS"), os.Getenv("BILLET_TEST_CEPHFS_GROUP"))
	}

	cfg := config.CephConfig{ConfPath: conf, User: "billet", ImagePool: "unused-images", CachePool: "unused-cache",
		Homes: &config.CephHomesConfig{
			FS: os.Getenv("BILLET_TEST_CEPHFS_FS"), Group: os.Getenv("BILLET_TEST_CEPHFS_GROUP"), User: user,
			KeyringPath: os.Getenv("BILLET_TEST_CEPHFS_KEYRING"), Size: 100 * config.MiB,
			PublicNetwork: strings.Fields(os.Getenv("BILLET_TEST_CEPHFS_NETWORK")),
		}}

	// A deployment of this run's own, so its homes are named apart from any other's.
	deployment := strings.Repeat("0", 16) + strings.Repeat("a", 6) + time.Now().UTC().Format("0601021504")

	h, err := NewHomes(cfg, deployment)
	if err != nil {
		t.Fatalf("NewHomes: %v", err)
	}

	ctx := t.Context()

	if report, err := h.Check(ctx); err != nil {
		t.Fatalf("Check: %v (report %+v)", err, report)
	}

	ownerA, ownerB := agentauth.Owner{Org: 1, User: 101}, agentauth.Owner{Org: 1, User: 102}

	homeA, err := h.Ensure(ctx, ownerA, realComputeA)
	if err != nil {
		t.Fatalf("Ensure A: %v", err)
	}

	homeB, err := h.Ensure(ctx, ownerB, realComputeB)
	if err != nil {
		t.Fatalf("Ensure B: %v", err)
	}

	t.Cleanup(func() {
		for o, compute := range map[agentauth.Owner]string{ownerA: realComputeA, ownerB: realComputeB} {
			if err := h.Revoke(context.WithoutCancel(ctx), o, compute); err != nil {
				t.Errorf("Revoke: %v", err)
			}
		}
	})

	// AGAIN, AND THE SAME KEY: Ensure is what every launch runs.
	again, err := h.Ensure(ctx, ownerA, realComputeA)
	if err != nil || again.Key.Reveal() != homeA.Key.Reveal() || again.Path != homeA.Path {
		t.Fatalf("a second Ensure is not the same home: %v", err)
	}

	checkOneKeyPerCompute(t, h, ownerA, homeA)

	keyring := filepath.Join(t.TempDir(), "a.keyring")
	if err := os.WriteFile(keyring, []byte("[client."+homeA.Entity+"]\n\tkey = "+homeA.Key.Reveal()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	asA := func(bin string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, bin, append([]string{"--conf", conf, "--id", homeA.Entity, "--keyring", keyring},
			args...)...)

		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()

		return out.String(), err
	}

	nsA, nsB, pool := namespaceOf(t, h, ownerA), namespaceOf(t, h, ownerB), dataPoolOf(t, h)

	small := filepath.Join(t.TempDir(), "small")
	if err := os.WriteFile(small, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	// ITS OWN NAMESPACE WORKS, so the refusals below are refusals and not a key that
	// does nothing.
	if out, err := asA("rados", "-p", pool, "-N", nsA, "put", "own", small); err != nil {
		t.Fatalf("A cannot write its own namespace: %v: %s", err, out)
	}

	for _, refused := range []struct {
		what string
		bin  string
		args []string
		want string
	}{
		{"list B's objects", "rados", []string{"-p", pool, "-N", nsB, "ls"}, "Operation not permitted"},
		{"write into B's namespace", "rados", []string{"-p", pool, "-N", nsB, "put", "x", small}, "Operation not permitted"},
		{"list the default namespace", "rados", []string{"-p", pool, "ls"}, "Operation not permitted"},
		{"list every namespace", "rados", []string{"-p", pool, "--all", "ls"}, "Operation not permitted"},
		{"read the metadata pool", "rados", []string{"-p", metadataPoolOf(t, h), "ls"}, "Operation not permitted"},
		{"list every entity", "ceph", []string{"auth", "ls"}, "access denied"},
		{"read the admin key", "ceph", []string{"auth", "get", "client.admin"}, "access denied"},
		{"read B's key", "ceph", []string{"auth", "get", "client." + homeB.Entity}, "access denied"},
		{"list the homes", "ceph", []string{"fs", "subvolume", "ls", cfg.Homes.FS, "--group_name", cfg.Homes.Group},
			"access denied"},
	} {
		out, err := asA(refused.bin, refused.args...)
		if err == nil {
			// NOTHING OF WHAT IT PRINTED: a read that succeeded may have printed a key.
			t.Errorf("as A, %s succeeded", refused.what)
		} else if !strings.Contains(out, refused.want) {
			t.Errorf("as A, %s failed for another reason than a refusal: %v: %s", refused.what, err, out)
		}
	}

	checkFilesystem(t, asA, homeA, homeB)
}

// checkFilesystem mounts as A with ceph-fuse: A's home works, B's and the volume's
// root are refused, and A cannot raise its own quota or snapshot its home.
func checkFilesystem(t *testing.T, asA func(string, ...string) (string, error), homeA, homeB agentauth.Home) {
	t.Helper()

	if os.Geteuid() != 0 {
		t.Log("not root: the filesystem half (ceph-fuse) is skipped")

		return
	}

	if _, err := exec.LookPath("ceph-fuse"); err != nil {
		t.Log("no ceph-fuse: the filesystem half is skipped")

		return
	}

	mount := func(root string) (string, error) {
		dir := t.TempDir()
		out, err := asA("ceph-fuse", "--client_fs", homeA.FS, "-r", root, dir)
		if err == nil {
			t.Cleanup(func() {
				if out, err := exec.CommandContext(context.WithoutCancel(t.Context()), "fusermount", "-u", dir).CombinedOutput(); err != nil {
					t.Logf("unmount %s: %v: %s", dir, err, out)
				}
			})
		}

		return dir, errors.Join(err, errorsFrom(out, err))
	}

	dirA, err := mount(homeA.Path)
	if err != nil {
		t.Fatalf("A cannot mount its own home: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dirA, "login"), []byte("token"), 0o600); err != nil {
		t.Errorf("A cannot write its own home: %v", err)
	}

	// EACH REFUSED BY THE MDS, as measured ("rejected us (non-allowable root"), never
	// by a timeout or a missing volume standing in for it.
	for what, root := range map[string]string{"B's home": homeB.Path, "the volume's root": "/",
		"the group": filepath.Dir(filepath.Dir(homeA.Path))} {
		_, err := mount(root)
		if err == nil {
			t.Errorf("as A, mounting %s succeeded", what)
		} else if !strings.Contains(err.Error(), "rejected us") {
			t.Errorf("as A, mounting %s failed for another reason than the MDS's refusal: %v", what, err)
		}
	}

	if _, err := exec.LookPath("setfattr"); err != nil {
		t.Fatalf("setfattr is needed to ask the quota: %v", err)
	}

	if out, err := exec.CommandContext(t.Context(), "setfattr", "-n", "ceph.quota.max_bytes", "-v", "0", dirA).CombinedOutput(); err == nil {
		t.Errorf("A raised its own quota: %s", out)
	} else if !strings.Contains(string(out), "Permission denied") {
		t.Errorf("setting the quota failed for another reason than a refusal: %s", out)
	}

	if err := os.Mkdir(filepath.Join(dirA, ".snap", "x"), 0o700); err == nil {
		t.Error("A snapshotted its own home")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Errorf("a snapshot failed for another reason than a refusal: %v", err)
	}

	t.Log("filesystem half ran: A's home mounted and took a write; B's home, the group and the root did not mount")
}

// The computes the keys of this test's homes are named for.
const (
	realComputeA  = "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"
	realComputeA2 = "a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2"
	realComputeB  = "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
)

// checkOneKeyPerCompute proves what one key per compute rests on (#513): a second
// compute of the same owner is given a key of its own to the same home, with the same
// confined caps, and revoking it leaves the first's key as it was.
func checkOneKeyPerCompute(t *testing.T, h *Homes, owner agentauth.Owner, first agentauth.Home) {
	t.Helper()

	ctx := t.Context()

	// REVOKED HOWEVER THE TEST ENDS, registered before the key exists.
	t.Cleanup(func() {
		if err := h.Revoke(context.WithoutCancel(ctx), owner, realComputeA2); err != nil {
			t.Errorf("revoke the second compute's key at the end: %v", err)
		}
	})

	second, err := h.Ensure(ctx, owner, realComputeA2)
	if err != nil {
		t.Fatalf("a second compute's key to the same home: %v", err)
	}

	if second.Path != first.Path || second.Entity == first.Entity || second.Key.Reveal() == first.Key.Reveal() {
		t.Fatalf("a second compute's key is not its own to the same home: %s %s", second.Entity, first.Entity)
	}

	t.Logf("a compute's key is client.%s, %d characters", second.Entity, len("client."+second.Entity))

	if err := h.Revoke(ctx, owner, realComputeA2); err != nil {
		t.Fatalf("revoke the second compute's key: %v", err)
	}

	// THE FIRST KEY IS STILL THERE, WITH ITS CAPS: read back as Ensure proves it.
	info, err := h.info(ctx, h.Name(owner), "104857600")
	if err != nil {
		t.Fatal(err)
	}

	still, err := h.provedKey(ctx, first.Entity, info)
	if err != nil || still.Reveal() != first.Key.Reveal() {
		t.Fatalf("revoking one compute's key changed another's: %v", err)
	}
}

func errorsFrom(out string, err error) error {
	if err == nil {
		return nil
	}

	return errors.New(strings.TrimSpace(out))
}

func namespaceOf(t *testing.T, h *Homes, o agentauth.Owner) string {
	t.Helper()

	info, err := h.info(t.Context(), h.Name(o), "104857600")
	if err != nil {
		t.Fatal(err)
	}

	return info.Namespace
}

func dataPoolOf(t *testing.T, h *Homes) string {
	t.Helper()

	pools, err := h.dataPools(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	return pools[0]
}

func metadataPoolOf(t *testing.T, h *Homes) string {
	t.Helper()

	out, err := h.cmd(t.Context(), "fs", "ls")
	if err != nil {
		t.Fatal(err)
	}

	var volumes []struct {
		Name         string `json:"name"`
		MetadataPool string `json:"metadata_pool"`
	}
	if err := json.Unmarshal(out, &volumes); err != nil {
		t.Fatal(err)
	}

	for _, v := range volumes {
		if v.Name == h.cfg.FS {
			return v.MetadataPool
		}
	}

	t.Fatalf("no volume %s", h.cfg.FS)

	return ""
}
