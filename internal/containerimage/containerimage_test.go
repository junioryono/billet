package containerimage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const dep = "0123456789abcdef0123456789abcdef"

func image(name, generation string) Image {
	return Image{
		Name:          name,
		Generation:    generation,
		ID:            "sha256:" + strings.Repeat("a", 64),
		Tag:           "billet.invalid/" + dep + "/" + name + ":" + generation,
		Machine:       "x86_64",
		BuiltAt:       time.Date(2026, 11, 30, 4, 17, 0, 0, time.UTC),
		RunnerVersion: "2.330.0",
		GuestContract: "10",
		LeftOut:       []string{"firefox", "codeql"},
		Installed:     map[string]string{"codeql": "2.20.1"},
		VerifiedAt:    time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC),
	}
}

// AN IMAGE READS BACK AS RECORDED, its lists in the record's order, and the file is
// 0644 so a node running as its operator reads what a root pull wrote.
func TestAnImageReadsBackAsRecorded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := Add(dir, dep, image("ubuntu-2404-x64", "g20261130060000")); err != nil {
		t.Fatal(err)
	}

	rec, ok, err := Read(dir)
	if err != nil || !ok || rec.Deployment != dep || len(rec.Images) != 1 {
		t.Fatalf("Read answered %+v, %v, %v", rec, ok, err)
	}

	got := rec.Images[0]
	if !slices.Equal(got.LeftOut, []string{"codeql", "firefox"}) || got.Installed["codeql"] != "2.20.1" ||
		got.ID != image("", "").ID || !got.BuiltAt.Equal(image("", "").BuiltAt) {
		t.Fatalf("read back %+v", got)
	}

	info, err := os.Stat(Path(dir))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("the record's mode is %v (%v), want 0644", info.Mode().Perm(), err)
	}
}

// NEWEST IS BY GENERATION, per name, and another deployment's record holds none of
// this one's images, so a node never boots what another deployment made.
func TestNewestIsTheLatestGenerationOfThisDeploymentsName(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, img := range []Image{
		image("ubuntu-2404-x64", "g20261123060000"),
		image("ubuntu-2404-x64", "g20261130060000"),
		image("ubuntu-2404-x64", "g20261116060000"),
		image("other", "g20261201060000"),
	} {
		if err := Add(dir, dep, img); err != nil {
			t.Fatal(err)
		}
	}

	got, ok, err := Newest(dir, dep, "ubuntu-2404-x64")
	if err != nil || !ok || got.Generation != "g20261130060000" {
		t.Fatalf("Newest answered %s, %v, %v; want g20261130060000", got.Generation, ok, err)
	}

	if _, ok, err := Newest(dir, dep, "absent"); ok || err != nil {
		t.Fatalf("an unrecorded name answered %v, %v", ok, err)
	}

	if _, ok, err := Newest(dir, "fedcba9876543210", "ubuntu-2404-x64"); ok || err != nil {
		t.Fatalf("another deployment's record answered %v, %v; want none", ok, err)
	}

	rec := mustRead(t, dir)

	var order []string
	for _, img := range rec.Of("ubuntu-2404-x64") {
		order = append(order, img.Generation)
	}

	if !slices.Equal(order, []string{"g20261130060000", "g20261123060000", "g20261116060000"}) {
		t.Fatalf("Of ordered %v, want newest first", order)
	}
}

// A WRITE INTO ANOTHER DEPLOYMENT'S RECORD IS REFUSED, never a replacement: its
// images are that deployment's to boot and to remove.
func TestAnotherDeploymentsRecordIsNeitherReplacedNorExtended(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := Add(dir, dep, image("ubuntu-2404-x64", "g20261130060000")); err != nil {
		t.Fatal(err)
	}

	for name, err := range map[string]error{
		"add":    Add(dir, "fedcba9876543210", image("ubuntu-2404-x64", "g20261201060000")),
		"remove": Remove(dir, "fedcba9876543210", "ubuntu-2404-x64", "g20261130060000"),
	} {
		if !errors.Is(err, ErrAnotherDeployment) {
			t.Errorf("%s into another deployment's record answered %v", name, err)
		}
	}

	if rec := mustRead(t, dir); rec.Deployment != dep || len(rec.Images) != 1 {
		t.Fatalf("the record changed: %+v", rec)
	}
}

// A REMOVAL TAKES ONE ENTRY, and one already gone is not an error, so a removal
// that crashed after `docker rmi` finishes.
func TestRemoveTakesOneEntryAndIsIdempotent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, g := range []string{"g20261123060000", "g20261130060000"} {
		if err := Add(dir, dep, image("ubuntu-2404-x64", g)); err != nil {
			t.Fatal(err)
		}
	}

	for range 2 {
		if err := Remove(dir, dep, "ubuntu-2404-x64", "g20261123060000"); err != nil {
			t.Fatal(err)
		}
	}

	rec := mustRead(t, dir)
	if len(rec.Images) != 1 || rec.Images[0].Generation != "g20261130060000" {
		t.Fatalf("after the removal the record holds %+v", rec.Images)
	}

	if err := Add(dir, dep, image("ubuntu-2404-x64", "g20261130060000")); err == nil ||
		!strings.Contains(err.Error(), "recorded already") {
		t.Fatalf("a second entry of one generation was recorded: %v", err)
	}
}

// NO RECORD IS ABSENCE; ANYTHING ELSE THAT IS NOT A RECORD IS AN ERROR, so a launch
// never reads a broken record as "nothing pulled" and a reap never forgets an image.
func TestOnlyAMissingRecordIsAbsence(t *testing.T) {
	t.Parallel()

	if _, ok, err := Read(t.TempDir()); ok || err != nil {
		t.Fatalf("an empty directory answered %v, %v; want absent", ok, err)
	}

	good := func(mutate func(*Image)) string {
		img := normalized(image("ubuntu-2404-x64", "g20261130060000"))
		mutate(&img)

		body, err := jsonRecord(Record{Schema: schema, Deployment: dep, Images: []Image{img}})
		if err != nil {
			t.Fatal(err)
		}

		return body
	}

	for name, tc := range map[string]struct{ body, says string }{
		"not JSON":        {"{", "not a record billet wrote"},
		"an unknown key":  {`{"schema":1,"deployment":"` + dep + `","images":[],"extra":1}`, "not a record billet wrote"},
		"another schema":  {`{"schema":2,"deployment":"` + dep + `","images":[]}`, "schema 2"},
		"no deployment":   {`{"schema":1,"deployment":"","images":[]}`, "names no deployment"},
		"no image list":   {`{"schema":1,"deployment":"` + dep + `"}`, "names no image list"},
		"trailing values": {`{"schema":1,"deployment":"` + dep + `","images":[]} {}`, "more after"},
		"a tag as the id": {good(func(i *Image) { i.ID = "ubuntu:latest" }), "not a docker image id"},
		"a bad generation": {good(func(i *Image) { i.Generation = "latest" }),
			"not one billet names"},
		"an installed component not left out": {good(func(i *Image) { i.Installed["firefox2"] = "1" }),
			"did not leave out"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := os.WriteFile(Path(dir), []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}

			if _, ok, err := Read(dir); ok || err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("Read answered %v, %v; want an error saying %q", ok, err, tc.says)
			}

			// AND A LAUNCH'S QUESTION IS THE SAME ERROR, never "none".
			if _, ok, err := Newest(dir, dep, "ubuntu-2404-x64"); ok || err == nil {
				t.Fatalf("Newest over a broken record answered %v, %v", ok, err)
			}
		})
	}

	// A LINK IS NOT THE RECORD, whatever it points at.
	dir := t.TempDir()
	if err := Add(dir, dep, image("ubuntu-2404-x64", "g20261130060000")); err != nil {
		t.Fatal(err)
	}

	link := t.TempDir()
	if err := os.Symlink(Path(dir), Path(link)); err != nil {
		t.Fatal(err)
	}

	if _, ok, err := Read(link); ok || err == nil {
		t.Fatalf("a record reached through a link answered %v, %v", ok, err)
	}
}

// A WRITE THAT FAILS LEAVES THE RECORD IT REPLACED, and says so.
func TestAFailedWriteLeavesTheRecordAsItWas(t *testing.T) {
	dir := t.TempDir()
	if err := Add(dir, dep, image("ubuntu-2404-x64", "g20261123060000")); err != nil {
		t.Fatal(err)
	}

	orig := install
	t.Cleanup(func() { install = orig })

	install = func(string, string, func(io.Writer) error) (string, error) {
		return "", errors.New("disk full")
	}

	if err := Add(dir, dep, image("ubuntu-2404-x64", "g20261130060000")); err == nil ||
		!strings.Contains(err.Error(), "disk full") {
		t.Fatalf("a failed write answered %v", err)
	}

	install = orig

	if rec, _, err := Read(dir); err != nil || len(rec.Images) != 1 || rec.Images[0].Generation != "g20261123060000" {
		t.Fatalf("after a failed write the record holds %+v (%v)", rec.Images, err)
	}
}

// THE LOCK EXCLUDES ANOTHER HOLDER until it is released, and a waiter gives up when
// its context ends, saying it was waiting for the lock.
func TestTheLockExcludesUntilReleased(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	release, err := Lock(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	// ANOTHER DESCRIPTOR of the same file, as another process would hold.
	f, err := os.OpenFile(filepath.Join(dir, LockName), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("a second holder took the lock while it was held: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if _, err := Lock(ctx, dir); err == nil || !strings.Contains(err.Error(), "another billet holds") {
		t.Fatalf("a waiter on a held lock answered %v", err)
	}

	if err := release(); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("the lock was not released: %v", err)
	}
}

func jsonRecord(rec Record) (string, error) {
	body, err := json.Marshal(rec)

	return string(body), err
}

// mustRead is the record under dir, which must be there and read.
func mustRead(t *testing.T, dir string) Record {
	t.Helper()

	rec, ok, err := Read(dir)
	if err != nil || !ok {
		t.Fatalf("Read answered %v, %v", ok, err)
	}

	return rec
}

// RELEASING THE LOCK RELEASES IT WHILE A DUPLICATE OF ITS DESCRIPTOR IS OPEN, as a
// child the pull started would hold one: a flock belongs to the open file, so a
// release that only closed would leave it held until the child exited.
func TestReleasingTheLockReleasesItWhileADuplicateIsOpen(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	f, release, err := lock(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	child, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatalf("duplicate the lock's descriptor: %v", err)
	}

	t.Cleanup(func() { _ = syscall.Close(child) })

	if err := release(); err != nil {
		t.Fatalf("release: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	after, err := Lock(ctx, dir)
	if err != nil {
		t.Fatalf("the lock stayed held by a descriptor that shares it: %v", err)
	}

	if err := after(); err != nil {
		t.Error(err)
	}
}

// A WITHDRAWN IMAGE IS NEVER WHAT @verified RUNS, and stays recorded, so it is never
// read as unrecorded, until it is removed; its generation still counts as one the
// record holds.
func TestAWithdrawnImageIsSkippedAndStillRecorded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, g := range []string{"g20261123060000", "g20261130060000"} {
		if err := Add(dir, dep, image("ubuntu-2404-x64", g)); err != nil {
			t.Fatal(err)
		}
	}

	if err := Withdraw(dir, dep, "ubuntu-2404-x64", "g20261130060000"); err != nil {
		t.Fatal(err)
	}

	rec := mustRead(t, dir)

	if newest, ok := rec.Newest("ubuntu-2404-x64"); !ok || newest.Generation != "g20261123060000" {
		t.Fatalf("@verified resolves to %s (%v), want the image before the withdrawn one", newest.Generation, ok)
	}

	if of := rec.Of("ubuntu-2404-x64"); len(of) != 1 || of[0].Withdrawn {
		t.Fatalf("Of answered %+v, want the one not withdrawn", of)
	}

	if w := rec.Withdrawn(); len(w) != 1 || w[0].Generation != "g20261130060000" || len(rec.Images) != 2 {
		t.Fatalf("Withdrawn answered %+v of %d images", w, len(rec.Images))
	}

	if g, ok := rec.NewestGeneration("ubuntu-2404-x64"); !ok || g != "g20261130060000" {
		t.Fatalf("NewestGeneration answered %s, %v; a withdrawn generation is still one the record holds", g, ok)
	}

	if err := Withdraw(dir, dep, "ubuntu-2404-x64", "g20200101000000"); err == nil {
		t.Fatal("withdrawing what is not recorded was not refused")
	}
}

const (
	testBoot      = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"
	testNamespace = "mnt:[4026531841]"
)

// mountAt is a mount at point, taken in the test's boot and namespace.
func mountAt(point string) Mount {
	return Mount{Point: point, Boot: testBoot, Namespace: testNamespace}
}

// THE MOUNT'S RECORD names only a pull's mount point, and reads back what was written;
// anything else in it is could-not-tell, never nothing.
func TestTheMountRecordNamesOnlyAPullsMountPoint(t *testing.T) {
	dir := t.TempDir()

	if _, found, err := PendingMount(dir); found || err != nil {
		t.Fatalf("no record answered %v, %v", found, err)
	}

	for _, bad := range []string{"relative/pull-1/rootfs", "/srv/pull-1/rootfs/", "/srv/other/rootfs",
		"/srv/pull-1/etc", "/srv/pull-1/../rootfs", "/etc"} {
		if err := RecordMount(dir, mountAt(bad)); err == nil {
			t.Errorf("%q was recorded as a mount point", bad)
		}
	}

	for _, good := range []string{"/srv/staging/pull-9/rootfs", "/srv/staging/sideload-9/rootfs"} {
		if err := RecordMount(dir, mountAt(good)); err != nil {
			t.Fatal(err)
		}

		if got, found, err := PendingMount(dir); got != mountAt(good) || !found || err != nil {
			t.Fatalf("recorded %q, read %q, %v, %v", good, got, found, err)
		}
	}

	own, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

	for name, bad := range map[string]string{
		"not a mount point":       own + "\n" + testBoot + "\n" + testNamespace + "\n/etc\n",
		"two mount points":        own + "\n" + testBoot + "\n" + testNamespace + "\n/srv/staging/pull-9/rootfs\n/srv/staging/pull-8/rootfs\n",
		"no newline":              own + "\n" + testBoot + "\n" + testNamespace + "\n/srv/staging/pull-9/rootfs",
		"no state directory":      testBoot + "\n" + testNamespace + "\n/srv/staging/pull-9/rootfs\n",
		"no boot":                 own + "\n" + testNamespace + "\n/srv/staging/pull-9/rootfs\n",
		"not a boot id":           own + "\nboot\n" + testNamespace + "\n/srv/staging/pull-9/rootfs\n",
		"not a namespace":         own + "\n" + testBoot + "\nnet:[1]\n/srv/staging/pull-9/rootfs\n",
		"another state directory": filepath.Join(own, "other") + "\n" + testBoot + "\n" + testNamespace + "\n/srv/staging/pull-9/rootfs\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, MountName), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, err := PendingMount(dir); err == nil {
			t.Errorf("%s: a record holding %q was read as a mount point", name, bad)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, MountName), []byte(own+"\n"+testBoot+"\n"+testNamespace+"\n/srv/staging/pull-9/rootfs\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, found, err := PendingMount(dir); got.Point != "/srv/staging/pull-9/rootfs" || !found || err != nil {
		t.Fatalf("a record this user wrote read as %q, %v, %v", got, found, err)
	}

	// ANOTHER ACCOUNT'S RECORD, or one another may write, is no proof.
	if err := os.Chmod(filepath.Join(dir, MountName), 0o620); err != nil {
		t.Fatal(err)
	}

	if _, _, err := PendingMount(dir); err == nil {
		t.Error("a record its group may write was read")
	}

	if err := os.Chmod(filepath.Join(dir, MountName), 0o600); err != nil {
		t.Fatal(err)
	}

	mountOwner = func() int { return os.Geteuid() + 1 }

	t.Cleanup(func() { mountOwner = os.Geteuid })

	if _, _, err := PendingMount(dir); err == nil {
		t.Error("a record another user owns was read")
	}

	mountOwner = os.Geteuid

	if err := ClearMount(dir); err != nil {
		t.Fatal(err)
	}

	if _, found, err := PendingMount(dir); found || err != nil {
		t.Fatalf("a cleared record answered %v, %v", found, err)
	}
}

// A RECORD THAT COULD NOT BE READ BACK IS NEVER WRITTEN: a state directory with a
// newline in its name, or a record past the read's bound, refuses before the mount.
func TestAMountRecordIsWrittenOnlyWhenItReadsBack(t *testing.T) {
	odd := t.TempDir() + "/state\ndir"
	if err := os.Mkdir(odd, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := RecordMount(odd, mountAt("/srv/staging/pull-9/rootfs")); err == nil {
		t.Error("a state directory with a newline in its name was recorded")
	}

	dir := t.TempDir()
	long := "/" + strings.Repeat("s", mountLimit) + "/pull-9/rootfs"

	if err := RecordMount(dir, mountAt(long)); err == nil {
		t.Error("a record past the read's bound was written")
	}

	if _, found, err := PendingMount(dir); found || err != nil {
		t.Fatalf("a refused record left %v, %v", found, err)
	}

	edge := "/" + strings.Repeat("s", mountLimit-len(dir)-len(testBoot)-len(testNamespace)-len("/pull-9/rootfs")-5) + "/pull-9/rootfs"

	if err := RecordMount(dir, mountAt(edge)); err != nil {
		t.Fatalf("a record at the bound was refused: %v", err)
	}

	if got, found, err := PendingMount(dir); got != mountAt(edge) || !found || err != nil {
		t.Fatalf("a record at the bound read back as %v, %v", found, err)
	}
}
