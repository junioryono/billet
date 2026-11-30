package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/regularfile"
)

// billetServiceUnits are the units needrestart could restart.
var billetServiceUnits = []string{"billet-server.service", "billet-node.service"}

// billetUnitsInstalled asks systemd whether a billet service unit is installed
// anywhere it loads units from, rather than a list of directories billet would
// have to keep equal to systemd's own search path. It is false only when systemd
// answers not-found for every unit (measured on systemd 255, Ubuntu 24.04,
// 2026-11-30: `systemctl show -p LoadState --value` prints not-found for a unit
// no directory holds and exits 0); no systemctl, a failed run or any other
// answer is an error or true.
var billetUnitsInstalled = func(ctx context.Context) (bool, error) {
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return false, err
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	args := append([]string{"show", "-p", "LoadState", "--value"}, billetServiceUnits...)

	out, err := exec.CommandContext(ctx, systemctl, args...).Output()
	if err != nil {
		return false, fmt.Errorf("systemctl show: %w", err)
	}

	return unitsInstalledFrom(string(out))
}

// unitsInstalledFrom reads `systemctl show -p LoadState --value` for
// billetServiceUnits: one value per unit, blank lines between them.
func unitsInstalledFrom(out string) (bool, error) {
	var states []string

	for line := range strings.SplitSeq(out, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			states = append(states, s)
		}
	}

	if len(states) != len(billetServiceUnits) {
		return false, fmt.Errorf("systemctl answered %d load states for %d units", len(states), len(billetServiceUnits))
	}

	for _, s := range states {
		if s != "not-found" {
			return true, nil
		}
	}

	return false, nil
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
func reportNeedrestart(ctx context.Context, w io.Writer, root string) {
	reportNeedrestartWith(w, root, func() (bool, error) { return billetUnitsInstalled(ctx) })
}

// reportNeedrestartWith is reportNeedrestart with systemd's answer about billet's
// units supplied, so a test asks no systemd.
func reportNeedrestartWith(w io.Writer, root string, unitsInstalled func() (bool, error)) {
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
	// is no service needrestart can restart. Only systemd's answer that no billet
	// unit is installed skips the warning; could-not-tell keeps it.
	if installed, err := unitsInstalled(); err == nil && !installed {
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
