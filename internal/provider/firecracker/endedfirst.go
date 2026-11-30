package firecracker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// stoppingFile marks a jail whose VMM billet has ended or begun to end: written just
// before billet's own SIGKILL and at the start of a launch's unwind, and by the
// observation below once it has counted a guest.
const stoppingFile = "billet-stopping"

// markStopping writes the jail's marker and reports whether it is there. A marker
// that cannot be written costs only the observation's accuracy, so it is said at
// debug and never stops a teardown.
func (p *Provider) markStopping(j jail) bool {
	if err := os.WriteFile(filepath.Join(j.dir(), stoppingFile), nil, 0o600); err != nil {
		p.log.Debug("could not mark this microVM as ended by billet", "runner", j.id, "error", err)

		return false
	}

	return true
}

// noteEndedFirst says, once per guest, that a destroy found its VMM already exited
// (#956). stopVMM calls it on each path where it proves the VMM gone without having
// signalled it.
//
// AN ORDINARY GUEST IS STILL RUNNING WHEN BILLET STOPS IT: its runner's unit has
// Restart=no and no exit action, so the guest stays up after its job until a destroy
// kills it. A VMM that exited first was ended by something else: the guest powered
// itself off, panicked (it boots with panic=1) or was killed. The observation decides
// nothing yet: it is a log line, so how often it coincides with GitHub's record of a
// lost runner can be counted before a re-run rule reads it.
//
// A GUEST IS COUNTED AT MOST ONCE AND NEVER FOR BILLET'S OWN STOP. A marker means
// billet ended it (its kill, or a launch's unwind) or it was counted already; a jail
// with no pid file never ran a VMM; and the guest is counted only once its marker is
// written, so a marker that cannot be written loses the count rather than repeat it.
// It reads only the jail's own files, and so adds nothing to a teardown's time.
func (p *Provider) noteEndedFirst(j jail) {
	for _, path := range []string{filepath.Join(j.dir(), stoppingFile), j.pidFile()} {
		_, err := os.Lstat(path)

		switch {
		case path == j.pidFile() && errors.Is(err, fs.ErrNotExist):
			return
		case path != j.pidFile() && err == nil:
			return
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			p.log.Debug("could not tell whether this microVM ended before billet stopped it", "runner", j.id,
				"error", err)

			return
		}
	}

	if !p.markStopping(j) {
		return
	}

	p.log.Warn("a microVM had already ended before billet stopped it: the guest powered off, panicked or "+
		"was killed; GitHub's record of its job says whether the runner was lost (#956)", "runner", j.id)
}
