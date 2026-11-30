package images

import (
	"errors"
	"testing"
)

// measuredMountinfo is a pull's mount as Linux 6.8 listed it (2026-11-30), between two
// lines of other mounts.
const measuredMountinfo = `28 1 259:1 / / rw,relatime shared:1 - ext4 /dev/root rw
101 28 7:5 / /srv/billet/dti979-probe/pull-1/rootfs ro,relatime shared:66 - ext4 /dev/loop5 ro,norecovery
102 28 0:50 / /srv/with\040space\134/pull-2/rootfs ro master:3 - ext4 /dev/loop6 ro
`

// A PULL'S MOUNT IS JUDGED BY WHAT THE KERNEL LISTS FOR ITS ID: at the very path, ext4,
// read-only, on a loop device whose file is in its staging. Every other answer refuses.
func TestARecordedMountIsJudgedByTheKernelsLine(t *testing.T) {
	const mnt = "/srv/billet/dti979-probe/pull-1/rootfs"

	const backing = "/srv/billet/dti979-probe/pull-1/rootfs.img\n"

	entry, found, err := findMount([]byte(measuredMountinfo), 101)
	if err != nil || !found {
		t.Fatalf("mount 101: %v, %v", found, err)
	}

	if err := judgeRecordedMount(entry, mnt, backing); err != nil {
		t.Fatalf("a pull's mount was refused: %v", err)
	}

	if err := judgeRecordedMount(entry, mnt, "/srv/billet/dti979-probe/pull-1/rootfs.img (deleted)\n"); err != nil {
		t.Fatalf("a pull's mount over a removed file was refused: %v", err)
	}

	escaped, found, err := findMount([]byte(measuredMountinfo), 102)
	if err != nil || !found || escaped.point != "/srv/with space\\/pull-2/rootfs" {
		t.Fatalf("mount 102 read as %+v, %v, %v", escaped, found, err)
	}

	// THE KERNEL ESCAPES NO OTHER WHITE SPACE, so a no-break space and a carriage return
	// are a path's own.
	withLiteral := measuredMountinfo + "103 28 0:51 / /srv/no\u00a0break\r/pull-3/rootfs ro master:4 - ext4 /dev/loop7 ro\n"

	literal, found, err := findMount([]byte(withLiteral), 103)
	if err != nil || !found || literal.point != "/srv/no\u00a0break\r/pull-3/rootfs" || literal.source != "/dev/loop7" {
		t.Fatalf("mount 103, whose path holds white space the kernel does not escape, read as %+v, %v, %v",
			literal, found, err)
	}

	if _, found, err := findMount([]byte(measuredMountinfo), 7); found || err != nil {
		t.Fatalf("an id nothing has answered %v, %v", found, err)
	}

	for name, tc := range map[string]struct {
		edit    func(*mountEntry)
		mnt     string
		backing string
	}{
		"another path": {mnt: "/srv/billet/dti979-probe/pull-9/rootfs",
			backing: "/srv/billet/dti979-probe/pull-9/rootfs.img\n"},
		"not ext4":                {edit: func(e *mountEntry) { e.fstype = "squashfs" }},
		"not a loop device":       {edit: func(e *mountEntry) { e.source = "/dev/nvme0n1p1" }},
		"a loop device and more":  {edit: func(e *mountEntry) { e.source = "/dev/loop5x" }},
		"writable":                {edit: func(e *mountEntry) { e.options = "rw,errors=remount-ro" }},
		"a file in another place": {backing: "/boot/rootfs.img\n"},
		"a relative file":         {backing: "pull-1/rootfs.img\n"},
		"no file at all":          {backing: "\n"},
	} {
		e := entry
		if tc.edit != nil {
			tc.edit(&e)
		}

		m, b := mnt, backing
		if tc.mnt != "" {
			m = tc.mnt
		}

		if tc.backing != "" {
			b = tc.backing
		}

		if err := judgeRecordedMount(e, m, b); !errors.Is(err, errNotAPullsMount) {
			t.Errorf("%s: answered %v", name, err)
		}
	}
}

// A MOUNTINFO IT CANNOT READ IS AN ERROR, never a line skipped.
func TestAMountinfoItCannotReadIsAnError(t *testing.T) {
	for _, bad := range []string{
		"101 28 7:5 / /x ro shared:66 ext4 /dev/loop5 ro\n",
		"x 28 7:5 / /x ro shared:66 - ext4 /dev/loop5 ro\n",
		"101 28 7:5 / /x\\04 ro shared:66 - ext4 /dev/loop5 ro\n",
		"101 28 7:5 /\n",
	} {
		if _, _, err := findMount([]byte(bad), 101); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

// THE PULL'S IMAGE MOUNTED ELSEWHERE is found by its loop device's file being in the
// recorded staging, so a recorded path with nothing at it is not read as gone; a loop
// device whose file cannot be read could not tell.
func TestAPullsImageMountedElsewhereIsFound(t *testing.T) {
	entries, err := mountsOf([]byte(measuredMountinfo))
	if err != nil || len(entries) != 3 {
		t.Fatalf("read %d mounts, %v", len(entries), err)
	}

	files := map[string]string{
		"/dev/loop5": "/srv/billet/dti979-probe/pull-1/rootfs.img\n",
		"/dev/loop6": "/srv/other/rootfs.img\n",
	}
	backingOf := func(source string) (string, error) {
		if file, ok := files[source]; ok {
			return file, nil
		}

		return "", errors.New("no such loop device")
	}

	point, err := standingElsewhere(entries, "/srv/billet/dti979-probe/pull-1", backingOf)
	if err != nil || point != "/srv/billet/dti979-probe/pull-1/rootfs" {
		t.Fatalf("the pull's image read as mounted at %q, %v", point, err)
	}

	if point, err := standingElsewhere(entries, "/srv/billet/dti979-probe/pull-9", backingOf); point != "" || err != nil {
		t.Fatalf("another staging's image read as %q, %v", point, err)
	}

	delete(files, "/dev/loop6")

	if _, err := standingElsewhere(entries, "/srv/billet/dti979-probe/pull-9", backingOf); err == nil {
		t.Fatal("a loop device whose file could not be read was skipped")
	}

	if _, err := mountsOf([]byte("101 28 7:5 /\n")); err == nil {
		t.Fatal("a mountinfo line it cannot read was skipped")
	}
}
