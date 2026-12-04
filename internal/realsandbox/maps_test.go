package realsandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// THE SANDBOX'S RBD PASSES A MAP THROUGH AND RECORDS IT, executed against a stand-in rbd: the
// device it printed reaches the caller as it was, with its exit status; the log has the map's
// intent and, once it mapped, the device beside the command; a failed map records its intent
// alone; and any other command is the rbd, untouched and unrecorded.
func TestTheSandboxsRBDPassesAMapThroughAndRecordsIt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	standIn := filepath.Join(dir, "rbd")
	log := filepath.Join(dir, "maps.log")
	wrapper := filepath.Join(dir, "wrapper")

	stand := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"*fails*) echo 'rbd: map failed' >&2; exit 22 ;;\n" +
		"*\"device map\"*) echo /dev/rbd7 ;;\n" +
		"*) echo \"listed $*\" ;;\n" +
		"esac\n"

	syscall.ForkLock.Lock()
	errStand := os.WriteFile(standIn, []byte(stand), 0o700)                        //nolint:gosec // G306: an executable this test runs
	errWrap := os.WriteFile(wrapper, []byte(rbdWrapper(nil, standIn, log)), 0o700) //nolint:gosec // G306: the same
	syscall.ForkLock.Unlock()

	if err := errors.Join(errStand, errWrap); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, int) {
		out, err := exec.CommandContext(t.Context(), wrapper, args...).Output()
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return string(out), exit.ExitCode()
		}

		if err != nil {
			t.Fatalf("run the wrapper %v: %v", args, err)
		}

		return string(out), 0
	}

	if out, status := run("--id", "x", "device", "map", "-o", "osd_request_timeout=300", "cache/billet-1"); out != "/dev/rbd7\n" ||
		status != 0 {
		t.Fatalf("a map through the wrapper = %q, %d, want the device as rbd printed it and 0", out, status)
	}

	if _, status := run("device", "map", "cache/fails"); status != 22 {
		t.Fatalf("a failed map through the wrapper exited %d, want rbd's 22", status)
	}

	if out, status := run("device", "list", "--format", "json"); out != "listed device list --format json\n" ||
		status != 0 {
		t.Fatalf("a listing through the wrapper = %q, %d, want rbd's own answer", out, status)
	}

	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}

	want := "intent\t--id x device map -o osd_request_timeout=300 cache/billet-1\n" +
		"mapped\t/dev/rbd7\t--id x device map -o osd_request_timeout=300 cache/billet-1\n" +
		"intent\tdevice map cache/fails\n"
	if string(raw) != want {
		t.Fatalf("the map log is\n%q, want\n%q", raw, want)
	}
}

// A DEVICE IS UNDONE ONLY WHERE THIS RUN RECORDED IT AND IT STILL MAPS THAT VERY IMAGE: never
// by a name alone, never a device this run did not record, never one that maps another image
// now, and a map that never said its device is left and said.
func TestOnlyARecordedDeviceStillMappingItsImageIsUndone(t *testing.T) {
	t.Parallel()

	log := strings.Join([]string{
		"intent\tdevice map -o x cache/billet-a",
		"mapped\t/dev/rbd3\tdevice map -o x cache/billet-a",
		"intent\tdevice map cache/billet-b",
		"mapped\t/dev/rbd4\tdevice map cache/billet-b",
		"intent\tdevice map cache/billet-c",
		"mapped\t/dev/rbd5\tdevice map cache/billet-c",
		"intent\tdevice map images/golden@g1",
		"mapped\t/dev/rbd6\tdevice map images/golden@g1",
		"intent\tdevice map cache/billet-killed",
		"mapped\t/dev/rbd9",
	}, "\n") + "\n"

	listing := []mappedDevice{
		// STILL billet-a's: undone.
		{Pool: "cache", Name: "billet-a", Snap: "-", Device: "/dev/rbd3"},
		// ANOTHER IMAGE ON billet-b's DEVICE NUMBER: a production map since; left and said.
		{Pool: "cache", Name: "billet-prod", Snap: "-", Device: "/dev/rbd4"},
		// billet-c IS UNMAPPED (its run's own cleanup did it): nothing to do.
		// A SNAPSHOT'S MAP, still that snapshot's: undone.
		{Pool: "images", Name: "golden", Snap: "g1", Device: "/dev/rbd6"},
		// A DEVICE THIS RUN NEVER RECORDED, though named like one: never touched.
		{Pool: "cache", Name: "billet-a", Snap: "-", Device: "/dev/rbd8"},
	}

	undo, left := mapsToUndo(log, listing)

	if !slices.Equal(undo, []string{"/dev/rbd3", "/dev/rbd6"}) {
		t.Errorf("mapsToUndo undoes %v, want only /dev/rbd3 and /dev/rbd6", undo)
	}

	said := strings.Join(left, "\n")
	for _, want := range []string{"/dev/rbd4 maps cache/billet-prod now", "cache/billet-killed` never said",
		"could not be read"} {
		if !strings.Contains(said, want) {
			t.Errorf("mapsToUndo leaves %q, want it to say %q", said, want)
		}
	}

	// A NAMESPACED IMAGE is matched by its whole spec.
	if undo, _ := mapsToUndo("mapped\t/dev/rbd1\tdevice map cache/ns/img\n",
		[]mappedDevice{{Pool: "cache", Namespace: "ns", Name: "img", Snap: "-", Device: "/dev/rbd1"}}); !slices.Equal(undo,
		[]string{"/dev/rbd1"}) {
		t.Errorf("a namespaced image's map is undone as %v, want /dev/rbd1", undo)
	}
}
