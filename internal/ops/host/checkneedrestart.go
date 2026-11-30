package host

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/regularfile"
)

// billetUnitsMayBeInstalled is false only when neither billet-server.service nor
// billet-node.service exists in any directory systemd loads system units from:
// the package's (/usr/lib, and /lib where it is not a link to it), the role's and
// an administrator's (/etc), and the runtime one (/run). Any answer but "no such
// file" is a unit that may be there.
func billetUnitsMayBeInstalled(root string) bool {
	for _, dir := range []string{"usr/lib/systemd/system", "lib/systemd/system", "etc/systemd/system",
		"run/systemd/system"} {
		for _, unit := range []string{"billet-server.service", "billet-node.service"} {
			if _, err := os.Lstat(filepath.Join(root, dir, unit)); !errors.Is(err, fs.ErrNotExist) {
				return true
			}
		}
	}

	return false
}

// needrestartConfigLimit bounds one needrestart configuration file's read.
const needrestartConfigLimit = 1 << 20

// reportNeedrestart warns when needrestart is installed under root and no
// configuration file it loads (needrestart.conf, then conf.d/*.conf) carries
// the exclusion the package and the host role install. Unattended upgrades
// run needrestart, which restarts every service mapping an upgraded library,
// and a billet-node restart is a drain with no time limit. ADVISORY: it reports
// and decides nothing, and it recognises only the shipped line, so a host kept
// safe some other way (needrestart told never to restart) still reads as a
// warning that names the file to install.
func reportNeedrestart(w io.Writer, root string) {
	confDir := filepath.Join(root, "etc", "needrestart")

	installed := false
	for _, path := range []string{filepath.Join(root, "usr", "sbin", "needrestart"), confDir} {
		switch _, err := os.Lstat(path); {
		case err == nil:
			installed = true
		case !errors.Is(err, fs.ErrNotExist):
			_, _ = fmt.Fprintf(w, "restarts could not tell whether needrestart is installed: %v\n", err)

			return
		}
	}

	if !installed {
		return
	}

	// NO UNIT, NOTHING TO RESTART: billet run by hand (the getting-started path)
	// is no service needrestart can restart. Only a positive answer that no
	// billet unit is installed skips the warning; a name that cannot be examined
	// keeps it.
	if !billetUnitsMayBeInstalled(root) {
		_, _ = fmt.Fprintf(w, "restarts no billet service unit is installed, so needrestart has nothing of "+
			"billet's to restart\n")

		return
	}

	entries, err := os.ReadDir(filepath.Join(confDir, "conf.d"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		_, _ = fmt.Fprintf(w, "restarts could not tell whether needrestart excludes billet's services: %v\n", err)

		return
	}

	var dropIns []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".conf") {
			continue
		}

		dropIns = append(dropIns, filepath.Join(confDir, "conf.d", entry.Name()))
	}
	sort.Strings(dropIns)

	files := make([]string, 0, 1+len(dropIns))
	files = append(files, filepath.Join(confDir, "needrestart.conf"))
	files = append(files, dropIns...)

	var unreadable []error
	for _, path := range files {
		body, err := regularfile.ReadFile(path, needrestartConfigLimit, regularfile.Options{})
		if errors.Is(err, fs.ErrNotExist) {
			// ABSENT ONLY WHEN THE NAME IS: a dangling symlink is a file
			// needrestart fails to load, not one it does without.
			if _, lerr := os.Lstat(path); errors.Is(lerr, fs.ErrNotExist) {
				continue
			}
		}

		if err != nil {
			unreadable = append(unreadable, err)

			continue
		}

		for line := range strings.SplitSeq(string(body), "\n") {
			if strings.TrimSpace(line) == deploy.NeedrestartExclusion {
				_, _ = fmt.Fprintf(w, "restarts needrestart leaves billet's services alone (%s)\n", path)

				return
			}
		}
	}

	if len(unreadable) > 0 {
		_, _ = fmt.Fprintf(w, "restarts could not tell whether needrestart excludes billet's services: %v\n",
			errors.Join(unreadable...))

		return
	}

	_, _ = fmt.Fprintf(w, "restarts WARNING: needrestart is installed and nothing excludes billet's services, so "+
		"an unattended library upgrade can restart billet-node, a drain with no time limit; put %q in %s "+
		"(the package and the host role install it)\n", deploy.NeedrestartExclusion, deploy.NeedrestartDropInPath)
}
