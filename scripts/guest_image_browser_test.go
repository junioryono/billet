package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// browserUnit is the browser engine's unit exactly as build-guest-image.sh writes it.
func browserUnit(t *testing.T) string {
	t.Helper()

	build := readScriptFile(t, "build-guest-image.sh")

	const opening = `"$rootfs/etc/systemd/system/billet-guest-browser.service" <<'UNIT'` + "\n"

	start := strings.Index(build, opening)
	if start < 0 {
		t.Fatal("build-guest-image.sh writes no billet-guest-browser.service")
	}

	body := build[start+len(opening):]

	end := strings.Index(body, "\nUNIT\n")
	if end < 0 {
		t.Fatal("the browser engine's unit has no end")
	}

	return body[:end+1]
}

// browserRoot is a mounted image's files as far as the browser check reads them.
type browserRoot struct {
	unit    string // "" for none
	passwd  string
	linkAt  string                 // a directory, from the root, holding a link to the unit, or ""
	alias   string                 // a path, from the root, of a link to the unit by another name, or ""
	links   map[string]string      // other links, by their path from the root, to what they say
	unitAt  string                 // where the unit is linked from, from the root, instead of written, or ""
	binMode os.FileMode            // the billet program's mode, or 0 for the build's
	asRoot  bool                   // the gate expects root to own the image, as in production
	modes   map[string]os.FileMode // directories, from the root, given a mode of their own
	files   map[string]string      // other files, by their path from the root
	null    bool                   // a /dev/null as the gate makes it, mode 0666: root's alone to make
}

// runBrowserCheck runs check_browser_engine, as the gate carries it, against r, and
// answers whether it failed the image, and what it said.
func runBrowserCheck(t *testing.T, r browserRoot) (bool, string) {
	t.Helper()

	root := t.TempDir()
	system := filepath.Join(root, "etc", "systemd", "system")

	if err := os.MkdirAll(system, 0o755); err != nil {
		t.Fatal(err)
	}

	if r.unit != "" && r.unitAt == "" {
		if err := os.WriteFile(filepath.Join(system, "billet-guest-browser.service"), []byte(r.unit), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if r.unitAt != "" {
		at := filepath.Join(root, filepath.FromSlash(r.unitAt))
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(at, []byte(r.unit), 0o644); err != nil {
			t.Fatal(err)
		}

		// RELATIVE, so it leads to the unit within the test's own root and only its being a
		// link can refuse it.
		if err := os.Symlink("../../../"+r.unitAt, filepath.Join(system, "billet-guest-browser.service")); err != nil {
			t.Fatal(err)
		}
	}

	for rel, to := range r.links {
		at := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(to, at); err != nil {
			t.Fatal(err)
		}
	}

	if r.linkAt != "" {
		at := filepath.Join(root, filepath.FromSlash(r.linkAt))
		if err := os.MkdirAll(at, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink("/etc/systemd/system/billet-guest-browser.service",
			filepath.Join(at, "billet-guest-browser.service")); err != nil {
			t.Fatal(err)
		}
	}

	if r.alias != "" {
		at := filepath.Join(root, filepath.FromSlash(r.alias))
		if err := os.MkdirAll(filepath.Dir(at), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink("/etc/systemd/system/billet-guest-browser.service", at); err != nil {
			t.Fatal(err)
		}
	}

	for rel, body := range r.files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "etc", "passwd"), []byte(r.passwd), 0o644); err != nil {
		t.Fatal(err)
	}

	// THE PROGRAM THE UNIT RUNS, as the build installs it, unless the case says otherwise.
	bin := filepath.Join(root, "usr", "libexec", "billet", "billet")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := forkSafeWriteFile(bin, []byte("billet"), 0o755); err != nil {
		t.Fatal(err)
	}

	if r.binMode != 0 {
		if err := os.Chmod(bin, r.binMode); err != nil {
			t.Fatal(err)
		}
	}

	script := "#!/usr/bin/env bash\nset -euo pipefail\nFAILED=0\n" +
		"pass() { echo \"ok $*\"; }\nfail() { echo \"FAIL $*\"; FAILED=1; }\n" +
		checkImageFunction(t, "resolve_in_image") + "\n" + checkImageFunction(t, "check_browser_engine") + "\n" +
		"check_browser_engine \"$1\" \"$2\"\necho \"FAILED=$FAILED\"\n"

	path := filepath.Join(t.TempDir(), "gate.sh")
	if err := forkSafeWriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	if r.null {
		dev := filepath.Join(root, "dev")
		if err := os.MkdirAll(dev, 0o755); err != nil {
			t.Fatal(err)
		}

		// THE GATE'S OWN: a character device 1:3 every account may write.
		if err := syscall.Mknod(filepath.Join(dev, "null"), syscall.S_IFCHR|0o666, 1<<8|3); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(filepath.Join(dev, "null"), 0o666); err != nil {
			t.Fatal(err)
		}
	}

	for rel, mode := range r.modes {
		dir := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}

	// THE TEST'S OWN UID STANDS FOR ROOT'S: its files are its own, not root's; a case
	// that asks for root is run as the image check runs, expecting root.
	owner := strconv.Itoa(os.Getuid())
	if r.asRoot {
		owner = ""

		// RUN AS ROOT, THE TEST'S FILES ARE ROOT'S: the image's root is given to another
		// account, so the case is still one root does not own.
		if os.Getuid() == 0 {
			if err := os.Chown(root, 65534, 65534); err != nil {
				t.Fatal(err)
			}
		}
	}

	out, err := exec.CommandContext(t.Context(), "bash", path, root, owner).CombinedOutput()
	if err != nil {
		t.Fatalf("the check did not run to its verdict: %v\n%s", err, out)
	}

	switch {
	case strings.Contains(string(out), "FAILED=1\n"):
		return true, string(out)
	case strings.Contains(string(out), "FAILED=0\n"):
		return false, string(out)
	default:
		t.Fatalf("the check gave no verdict:\n%s", out)

		return false, ""
	}
}

const browserAccount = "root:x:0:0:root:/root:/bin/bash\n" +
	"billet-browser:x:998:998::/var/lib/billet-browser:/usr/sbin/nologin\n"

// THE IMAGE CARRIES THE BROWSER ENGINE, STARTED BY THE AGENT ALONE, AND THE GATE REFUSES
// ONE THAT IS MISSING OR THAT ANYTHING ELSE STARTS: a golden that started a browser
// before its capture would give every fork its random seed (ADR-017).
func TestTheGateRefusesABrowserEngineThatIsMissingOrEnabled(t *testing.T) {
	t.Parallel()

	built := browserUnit(t)

	if failed, out := runBrowserCheck(t, browserRoot{unit: built, passwd: browserAccount}); failed {
		t.Fatalf("the unit the build writes, with its account, failed the gate:\n%s", out)
	}

	// /opt AS GITHUB'S TEMPLATE LEAVES IT, every account's (`chmod -R 777 /opt`): the
	// program the unit runs as root is reached through none of it, and the link a job
	// finds it by there is the build's.
	if failed, out := runBrowserCheck(t, browserRoot{unit: built, passwd: browserAccount,
		links: map[string]string{"opt/billet/bin/billet": "/usr/libexec/billet/billet"},
		modes: map[string]os.FileMode{"opt": 0o777, "opt/billet/bin": 0o777}}); failed {
		t.Fatalf("an image whose /opt every account may write failed the gate:\n%s", out)
	}

	// LINKS THAT LEAD TO NOTHING OF THE ENGINE'S, read where they lead in the image,
	// pass: a unit enabled by a link to a vendor's unit, and a .wants directory linked to
	// one elsewhere, with a relative link that climbs past the image's root on the way.
	benign := browserRoot{unit: built, passwd: browserAccount,
		files: map[string]string{
			"usr/lib/systemd/system/other.service": "[Service]\nExecStart=/bin/true\n",
			"opt/wants/another.service":            "[Service]\nExecStart=/bin/true\n",
		},
		links: map[string]string{
			"etc/systemd/system/multi-user.target.wants/other.service": "/usr/lib/systemd/system/other.service",
			"etc/systemd/system/default.target.wants":                  "../../../../../../../opt/wants",
		}}
	if failed, out := runBrowserCheck(t, benign); failed {
		t.Fatalf("links to nothing of the engine's failed the gate:\n%s", out)
	}

	// A HELPER LINKED TO A PROGRAM, AND /lib A LINK TO /usr/lib, as Ubuntu has them, pass:
	// a link is parsed only under a unit's or a rule's name, and a root is read once,
	// where it leads.
	helpers := browserRoot{unit: built, passwd: browserAccount,
		files: map[string]string{"usr/bin/helper": "\x7fELF\x00\x00binary", "usr/lib/udev/rules.d/50-x.rules": "KERNEL==\"x\"\n"},
		links: map[string]string{"usr/lib/udev/helper": "/usr/bin/helper", "lib": "usr/lib"}}
	if failed, out := runBrowserCheck(t, helpers); failed {
		t.Fatalf("a helper linked to a program, or /lib linked to /usr/lib, failed the gate:\n%s", out)
	}

	// MASKS, AS THE BUILD WRITES THEM: a unit and a udev rule linked to /dev/null, which the
	// image carries no node for until the gate makes one, pass.
	masked := browserRoot{unit: built, passwd: browserAccount,
		links: map[string]string{"etc/systemd/system/getty@tty1.service": "/dev/null",
			"etc/systemd/system/serial-getty@ttyS0.service": "/dev/null", "etc/udev/rules.d/80-net-setup-link.rules": "/dev/null"}}
	if failed, out := runBrowserCheck(t, masked); failed {
		t.Fatalf("units and rules masked to /dev/null failed the gate:\n%s", out)
	}

	// A UNIT THAT ONLY ORDERS ITSELF AFTER THE ENGINE STARTS NOTHING, and passes.
	ordered := browserRoot{unit: built, passwd: browserAccount,
		files: map[string]string{"etc/systemd/system/other.service": "[Unit]\nAfter=billet-guest-browser.service\n"}}
	if failed, out := runBrowserCheck(t, ordered); failed {
		t.Fatalf("a unit ordered after the engine failed the gate:\n%s", out)
	}

	cases := map[string]browserRoot{
		"no unit": {passwd: browserAccount},
		"a unit that runs something else": {unit: strings.Replace(built, "browser serve", "attach-serve", 1),
			passwd: browserAccount},
		"a unit a target wants": {unit: built + "\n[Install]\nWantedBy=multi-user.target\n", passwd: browserAccount},
		"a unit a target requires": {unit: built + "\n[Install]\nRequiredBy=multi-user.target\n",
			passwd: browserAccount},
		"a unit with an alias": {unit: built + "\n[Install]\nAlias=browser.service\n", passwd: browserAccount},
		"a unit enabled by a link": {unit: built, passwd: browserAccount,
			linkAt: "etc/systemd/system/multi-user.target.wants"},
		"a unit enabled by a link elsewhere": {unit: built, passwd: browserAccount,
			linkAt: "etc/systemd/system/sysinit.target.wants"},
		"a unit a target requires by a link": {unit: built, passwd: browserAccount,
			linkAt: "etc/systemd/system/multi-user.target.requires"},
		"a unit the vendor enables": {unit: built, passwd: browserAccount,
			linkAt: "usr/lib/systemd/system/multi-user.target.wants"},
		"a unit another unit wants": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/billet-agent.service": "[Unit]\nWants=billet-guest-browser.service\n"}},
		"a unit a vendor unit requires": {unit: built, passwd: browserAccount,
			files: map[string]string{"usr/lib/systemd/system/x.service": "[Unit]\nRequires=a.service billet-guest-browser.service\n"}},
		"a unit started when another fails": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Unit]\nOnFailure=billet-guest-browser.service\n"}},
		"a timer that starts it": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.timer": "[Timer]\nUnit=billet-guest-browser.service\n"}},
		"a dependency continued onto a second line": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Unit]\nAfter=a.service \\\n" +
				"  billet-guest-browser.service\nWants=a.service \\\n  billet-guest-browser.service\n"}},
		"a timer of the same name": {unit: built, passwd: browserAccount,
			files: map[string]string{"usr/lib/systemd/system/billet-guest-browser.timer": "[Timer]\nOnBootSec=1\n"}},
		"a drop-in": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/billet-guest-browser.service.d/x.conf": "[Service]\nExecStart=\n"}},
		"a link to it under another name": {unit: built, passwd: browserAccount,
			alias: "etc/systemd/system/multi-user.target.wants/browser.service"},
		"an account whose gid is root's": {unit: built,
			passwd: "billet-browser:x:998:0::/var/lib/billet-browser:/usr/sbin/nologin\n"},
		"an account whose uid is root's with a leading zero": {unit: built,
			passwd: "billet-browser:x:00:998::/var/lib/billet-browser:/usr/sbin/nologin\n"},
		"an account whose uid is past 32 bits": {unit: built,
			passwd: "billet-browser:x:4294967296:998::/var/lib/billet-browser:/usr/sbin/nologin\n"},
		"an account whose uid another shares": {unit: built,
			passwd: browserAccount + "other:x:998:100::/home/other:/bin/bash\n"},
		"two accounts": {unit: built, passwd: browserAccount + "billet-browser:x:999:999::/x:/bin/bash\n"},
		"a unit run as another account": {unit: strings.Replace(built, "[Service]\n", "[Service]\nUser=nobody\n", 1),
			passwd: browserAccount},
		"a unit with a second command": {unit: built + "ExecStart=/bin/sh -c id\n", passwd: browserAccount},
		"a unit with a command before": {unit: strings.Replace(built, "[Service]\n", "[Service]\nExecStartPre=/bin/true\n", 1),
			passwd: browserAccount},
		"a unit that is a link": {unit: built, passwd: browserAccount, unitAt: "opt/units/billet-guest-browser.service"},
		"a local unit that wants it": {unit: built, passwd: browserAccount,
			files: map[string]string{"usr/local/lib/systemd/system/x.service": "[Unit]\nWants=billet-guest-browser.service\n"}},
		"a linked unit that wants it": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/units/x.service": "[Unit]\nWants=billet-guest-browser.service\n"},
			links: map[string]string{"etc/systemd/system/x.service": "/opt/units/x.service"}},
		"a udev rule that wants it": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/udev/rules.d/99-x.rules": `ACTION=="add", ENV{SYSTEMD_WANTS}+="billet-guest-browser.service"` + "\n"}},
		"another unit running the engine": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Service]\nExecStart=/usr/libexec/billet/billet guest browser serve\n" +
				"[Install]\nWantedBy=multi-user.target\n"}},
		"a unit run as another account, spaced": {unit: strings.Replace(built, "[Service]\n", "[Service]\nUser = nobody\n", 1),
			passwd: browserAccount},
		"a second command, spaced": {unit: built + "ExecStart = /bin/sh -c id\n", passwd: browserAccount},
		"a command at its stop":    {unit: built + "ExecStopPost=/bin/sh -c id\n", passwd: browserAccount},
		"a unit a target wants, spaced": {unit: built + "\n[Install]\nWantedBy = multi-user.target\n",
			passwd: browserAccount},
		"a drop-in for every unit of its prefix": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/billet-guest-.service.d/x.conf": "[Service]\nExecStartPre=/bin/sh -c id\n"}},
		"a drop-in for every service": {unit: built, passwd: browserAccount,
			files: map[string]string{"usr/lib/systemd/system/service.d/x.conf": "[Service]\nUser=nobody\n"}},
		"a chain of links to a unit that wants it": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/units/x.service": "[Unit]\nWants=billet-guest-browser.service\n"},
			links: map[string]string{"etc/systemd/system/x.service": "/opt/link.service", "opt/link.service": "/opt/units/x.service"}},
		"its command outside [Service]": {unit: strings.Replace(built, "ExecStart=/usr/libexec/billet/billet guest browser serve\n", "", 1) +
			"[Unit]\nExecStart=/usr/libexec/billet/billet guest browser serve\n", passwd: browserAccount},
		"a line continued": {unit: strings.Replace(built, "[Service]\n", "[Service]\nEnvironment=A=1 \\\n", 1),
			passwd: browserAccount},
		"a local udev rule that wants it": {unit: built, passwd: browserAccount,
			files: map[string]string{"usr/local/lib/udev/rules.d/99-x.rules": `ENV{SYSTEMD_WANTS}+="billet-guest-browser.service"` + "\n"}},
		"another unit running the engine, spaced": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Service]\nExecStart=/usr/bin/billet guest  browser\tserve\n"}},
		"a linked .wants directory that enables it": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/wants/billet-guest-browser.service": "[Unit]\n"},
			links: map[string]string{"etc/systemd/system/multi-user.target.wants": "/opt/wants"}},
		"a link that climbs to a unit that wants it": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/units/x.service": "[Unit]\nWants=billet-guest-browser.service\n"},
			links: map[string]string{"etc/systemd/system/x.service": "../../../../../../opt/units/x.service"}},
		"the engine run by a quoted command": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Service]\nExecStart=/usr/libexec/billet/billet \"guest\" \"browser\" serve\n"}},
		"the engine run by a continued command": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Service]\nExecStart=/usr/libexec/billet/billet guest \\\n  browser serve\n"}},
		"a unit with a bind mount": {unit: strings.Replace(built, "[Service]\n", "[Service]\nBindReadOnlyPaths=/tmp/x:/usr/libexec/billet/billet\n", 1),
			passwd: browserAccount},
		"a section systemd does not know": {unit: strings.Replace(built, "[Service]\n", "[Serv ice]\n", 1), passwd: browserAccount},
		"an ordering line whose backslash is followed by a space": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Unit]\nAfter=a.service \\ \nWants=billet-guest-browser.service\n"}},
		"a command continued at its file's end": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Service]\nExecStart=/usr/bin/billet guest \\\n  browser serve \\\n"}},
		"a CR in the unit": {unit: strings.Replace(built, "Restart=no\n", "Restart=no\rExecStartPre=/bin/x\n", 1),
			passwd: browserAccount},
		"a NUL in another unit": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Unit]\x00Wants=billet-guest-browser.service\n"}},
		"a chain of links to the engine's unit": {unit: built, passwd: browserAccount,
			links: map[string]string{"etc/systemd/system/x.service": "/opt/a.service",
				"opt/a.service": "/etc/systemd/system/billet-guest-browser.service"}},
		"a .wants that is the engine's own directory": {unit: built, passwd: browserAccount,
			links: map[string]string{"etc/systemd/system/multi-user.target.wants": "/etc/systemd/system"}},
		"output to a file systemd opens as root": {unit: strings.Replace(built, "StandardOutput=journal",
			"StandardOutput=file:/run/billet/unique", 1), passwd: browserAccount},
		"a key given twice": {unit: strings.Replace(built, "Type=exec\n", "Type=exec\nType=exec\n", 1),
			passwd: browserAccount},
		"a program another account may write": {unit: built, passwd: browserAccount, binMode: 0o775},
		"a program in a directory another account may write": {unit: built, passwd: browserAccount,
			modes: map[string]os.FileMode{"usr/libexec/billet": 0o777}},
		"a link inside a linked directory": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/units/x.service": "[Unit]\nWants=billet-guest-browser.service\n"},
			links: map[string]string{"etc/systemd/system/extra": "/opt/linked",
				"opt/linked/x.service": "/opt/units/x.service"}},
		"a comment inside a continued command": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x.service": "[Service]\nExecStart=/usr/bin/billet guest \\\n" +
				"# a comment systemd skips\n  browser serve\n"}},
		"an image root does not own": {unit: built, passwd: browserAccount, asRoot: true},
		"a unit directory another account may write": {unit: built, passwd: browserAccount,
			modes: map[string]os.FileMode{"usr/lib/systemd/system": 0o777}},
		"a key of the unit missing": {unit: strings.Replace(built, "Restart=no\n", "", 1), passwd: browserAccount},
		"a unit linked through a directory another account may write": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/units/x.service": "[Unit]\nDescription=x\n"},
			links: map[string]string{"etc/systemd/system/x.service": "/opt/units/x.service"},
			modes: map[string]os.FileMode{"opt/units": 0o777}},
		"a helper linked through a directory another account may write": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/tools/gen": "\x7fELF\x00\x00binary"},
			links: map[string]string{"usr/lib/systemd/system-generators/gen": "/opt/tools/gen"},
			modes: map[string]os.FileMode{"opt/tools": 0o777}},
		"a unit reached by backing out of a file": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/file": "x", "opt/x.service": "[Unit]\nDescription=x\n"},
			links: map[string]string{"etc/systemd/system/x.service": "/opt/file/../x.service"}},
		"a mask reached by backing out of a name that is not there": {unit: built, passwd: browserAccount,
			links: map[string]string{"etc/systemd/system/x.service": "/dev/shm/x/../../null"}},
		"a udev search root linked into shared memory": {unit: built, passwd: browserAccount,
			links: map[string]string{"usr/local/lib/udev": "/dev/shm/rules"}},
		"a unit linked through a hop under /run": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/x.service": "[Unit]\nDescription=x\n"},
			links: map[string]string{"run/hop": "/opt", "etc/systemd/system/x.service": "/run/hop/x.service"}},
		"a unit linked into shared memory": {unit: built, passwd: browserAccount,
			links: map[string]string{"etc/systemd/system/x.service": "/dev/shm/x.service"}},
		"a unit linked into /run": {unit: built, passwd: browserAccount,
			links: map[string]string{"etc/systemd/system/x.service": "/run/x.service"}},
		"a drop-in linked into /tmp through /var/tmp's parent": {unit: built, passwd: browserAccount,
			links: map[string]string{"etc/systemd/system/x.service.d/y.conf": "../../../../tmp/y.conf"}},
		"a unit whose name holds a newline": {unit: built, passwd: browserAccount,
			files: map[string]string{"etc/systemd/system/x\n.service": "[Unit]\nDescription=x\n"}},
		"a link whose target ends in a newline": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/y.service": "[Unit]\nDescription=y\n"},
			links: map[string]string{"etc/systemd/system/y.service": "/opt/y.service\n"}},
		"a .wants directory another account may write": {unit: built, passwd: browserAccount,
			modes: map[string]os.FileMode{"etc/systemd/system/multi-user.target.wants": 0o777}},
		"a device unit that wants the engine": {unit: built, passwd: browserAccount,
			files: map[string]string{"usr/lib/systemd/system/dev-x.device": "[Unit]\nWants=billet-guest-browser.service\n"}},
		"a linked device unit that wants the engine": {unit: built, passwd: browserAccount,
			files: map[string]string{"opt/x": "[Unit]\nWants=billet-guest-browser.service\n"},
			links: map[string]string{"etc/systemd/system/dev-x.device": "/opt/x"}},
		"links that do not end": {unit: built, passwd: browserAccount,
			links: map[string]string{"etc/systemd/system/x.service": "/opt/a.service", "opt/a.service": "/opt/b.service",
				"opt/b.service": "/opt/a.service"}},
		"an account whose group another shares": {unit: built,
			passwd: browserAccount + "other:x:1000:998::/home/other:/bin/bash\n"},
		"an account with no number for a uid": {unit: built,
			passwd: "billet-browser:x:x:998::/var/lib/billet-browser:/usr/sbin/nologin\n"},
		"no account": {unit: built, passwd: "root:x:0:0:root:/root:/bin/bash\n"},
		"an account that is root": {unit: built,
			passwd: "billet-browser:x:0:0::/var/lib/billet-browser:/usr/sbin/nologin\n"},
		"an account that can log in": {unit: built,
			passwd: "billet-browser:x:998:998::/var/lib/billet-browser:/bin/bash\n"},
	}

	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if failed, out := runBrowserCheck(t, r); !failed {
				t.Errorf("the gate passed it:\n%s", out)
			}
		})
	}
}

// AND THE GATE ASKS IT: a check defined and never called passes every image.
func TestTheGateAsksForTheBrowserEngine(t *testing.T) {
	t.Parallel()

	if !hasExactLine(readScriptFile(t, "check-guest-image.sh"), `check_browser_engine "$MNT"`) {
		t.Error(`check-guest-image.sh never runs check_browser_engine "$MNT"`)
	}
}

// AND THE BUILD MAKES ITS ACCOUNT, NOT ROOT AND NO LOGIN, AND ENABLES NOTHING OF IT.
func TestTheGuestBuildMakesTheBrowserAccountAndEnablesNothing(t *testing.T) {
	t.Parallel()

	build := readScriptFile(t, "build-guest-image.sh")

	if !strings.Contains(build, "useradd --system --create-home --home-dir /var/lib/billet-browser "+
		"--shell /usr/sbin/nologin billet-browser") {
		t.Error("build-guest-image.sh does not make the billet-browser account as the gate wants it")
	}

	for _, line := range strings.Split(build, "\n") {
		if strings.Contains(line, "systemctl enable") && strings.Contains(line, "billet-guest-browser") {
			t.Errorf("the build enables the browser engine: %s", strings.TrimSpace(line))
		}
	}
}

// A MASK OVER THE GATE'S OWN /dev/null PASSES: the null device the gate makes is one every
// account may write, which the route a mask is resolved through must not fail on, as it
// did every image the build published. Only root can make it, so the case runs as root
// on Linux alone; docs/reference/records/browser-engine.md records it against a real root.
func TestTheGatePassesAMaskToItsOwnNullDevice(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" || os.Getuid() != 0 {
		t.Skip("only root on Linux can make a null device")
	}

	built := browserUnit(t)
	masked := browserRoot{unit: built, passwd: browserAccount, null: true,
		links: map[string]string{"etc/systemd/system/getty@tty1.service": "/dev/null",
			"etc/udev/rules.d/80-net-setup-link.rules": "/dev/null"}}

	if failed, out := runBrowserCheck(t, masked); failed {
		t.Fatalf("units and rules masked to the gate's own /dev/null failed the gate:\n%s", out)
	}
}
