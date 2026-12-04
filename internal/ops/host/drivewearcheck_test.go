package host

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/drivewear"
)

// checkDrives runs the drive check over drives (or a listing error) with the root
// pool's data on poolDrive, answering what it printed and returned.
func checkDrives(t *testing.T, cfg *config.Config, root bool, drives []drivewear.Drive, listErr error,
	poolDrive string,
) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := checkDriveWear(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg, root, driveWearOps{
		read: func(context.Context) ([]drivewear.Drive, error) { return slices.Clone(drives), listErr },
		poolDrive: func(data string) (string, error) {
			if data != "/dev/disk/by-partlabel/billet-thin-data" {
				t.Errorf("the pool's drive was asked of %s", data)
			}

			if poolDrive == "" {
				return "", errors.New("on no NVMe controller's disk")
			}

			return poolDrive, nil
		},
	})

	return out.String(), err
}

var checkedDrives = []drivewear.Drive{
	{Controller: "nvme0", ID: "Samsung_SSD_990_PRO_4TB_A", PercentageUsed: 44, AvailableSpare: 100, WrittenBytes: 8.1e14},
	{Controller: "nvme4", ID: "Samsung_SSD_990_PRO_4TB_P", PercentageUsed: 81, AvailableSpare: 97, WrittenBytes: 2e15},
	{Controller: "nvme5", ID: "Samsung_SSD_990_PRO_4TB_U", Err: errors.New("smartctl could not use nvme5")},
}

// EACH DRIVE IS SAID BY ITS OWN HEALTH LOG, the root pool's marked, a drive past the
// replacement wear said so, and one that could not be read said unread, never unworn.
func TestTheDriveCheckSaysEachDrivesWear(t *testing.T) {
	t.Parallel()

	out, err := checkDrives(t, pooledConfig, true, checkedDrives, nil, "nvme4")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"drive    nvme0 Samsung_SSD_990_PRO_4TB_A: 44% of its rated endurance used, 100% spare, 810.0 TB written\n",
		"drive    nvme4 Samsung_SSD_990_PRO_4TB_P (the root pool's): 81% of its rated endurance used, 97% spare, " +
			"2000.0 TB written; past the 80% at which it is replaced\n",
		"drive    nvme5 Samsung_SSD_990_PRO_4TB_U: its wear cannot be told: smartctl could not use nvme5\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the check printed\n%s\nwithout\n%s", out, want)
		}
	}

	if strings.Count(out, "root pool's") != 1 {
		t.Errorf("the root pool's drive was not marked once:\n%s", out)
	}
}

// ONLY THE ROOT POOL'S DRIVE SAYING IT IS FAILING FAILS THE CHECK: the node's guests
// write to it. Another drive failing is said and fails nothing.
func TestOnlyAFailingRootPoolDriveFailsTheCheck(t *testing.T) {
	t.Parallel()

	failing := slices.Clone(checkedDrives)
	failing[0].Failing, failing[0].CriticalWarning = true, 4

	out, err := checkDrives(t, pooledConfig, true, failing, nil, "nvme4")
	if err != nil || !strings.Contains(out, "it says it is FAILING (critical warning 4)") {
		t.Fatalf("another drive failing answered %v and printed\n%s", err, out)
	}

	failing[1].Failing = true

	if _, err := checkDrives(t, pooledConfig, true, failing, nil, "nvme4"); err == nil ||
		!strings.Contains(err.Error(), "the root pool's drive nvme4") {
		t.Fatalf("the root pool's drive failing answered %v", err)
	}

	// AND A NODE WITHOUT A POOL HAS NO SUCH DRIVE, so nothing fails it.
	if _, err := checkDrives(t, &config.Config{Node: &config.NodeConfig{}}, true, failing, nil, "nvme4"); err != nil {
		t.Fatalf("a node without a root pool failed on its drives: %v", err)
	}
}

// COULD NOT TELL IS SAID AND FAILS NOTHING: no root, a listing that failed, and a
// pool whose drive cannot be placed; a host with no NVMe drive says so.
func TestADriveCheckThatCannotTellSaysSo(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		root      bool
		drives    []drivewear.Drive
		listErr   error
		poolDrive string
		want      string
	}{
		{"not root", false, checkedDrives, nil, "nvme4", "cannot be read without root"},
		{"a listing that failed", true, nil, errors.New("permission denied"), "nvme4",
			"the NVMe drives' wear cannot be told: permission denied"},
		{"no NVMe drive", true, nil, nil, "nvme4", "no NVMe drive on this host reports its wear"},
		{"a pool on no NVMe drive", true, checkedDrives, nil, "", "which drive holds the root pool cannot be told"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			out, err := checkDrives(t, pooledConfig, tc.root, tc.drives, tc.listErr, tc.poolDrive)
			if err != nil || !strings.Contains(out, tc.want) {
				t.Fatalf("answered %v and printed\n%s\nwant %q", err, out, tc.want)
			}

			if !tc.root && strings.Contains(out, "% of its rated endurance") {
				t.Errorf("a check without root reported a wear:\n%s", out)
			}
		})
	}
}
