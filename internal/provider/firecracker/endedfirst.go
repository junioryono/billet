package firecracker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// stoppingFile marks a jail whose VMM billet has begun to stop, so a destroy
// retried after billet's own kill does not count the VMM as having ended first.
const stoppingFile = "billet-stopping"

// endedFirstTimeout bounds the observation: it may never slow or block a teardown.
var endedFirstTimeout = 2 * time.Second

// noteEndedFirst says, once per guest, whether its VMM had already exited before
// billet stopped it (#956).
//
// AN ORDINARY GUEST IS STILL RUNNING WHEN BILLET STOPS IT: its runner's unit has
// Restart=no and no exit action, so the guest stays up after its job until this
// destroy kills it. A VMM that exited first was ended by something else: the guest
// powered itself off, panicked (it boots with panic=1) or was killed. The
// observation decides nothing yet: it is a log line, so how often it coincides with
// GitHub's record of a lost runner can be counted before a re-run rule reads it.
//
// ONLY THE FIRST DESTROY ASKS. The marker is written before the kill, so a destroy
// retried after billet's own kill finds it and says nothing. A marker that cannot be
// written, or a VMM whose state cannot be read, is logged at debug and skipped.
func (p *Provider) noteEndedFirst(ctx context.Context, j jail) {
	marker := filepath.Join(j.dir(), stoppingFile)

	switch _, err := os.Lstat(marker); {
	case err == nil:
		return
	case !errors.Is(err, fs.ErrNotExist):
		p.log.Debug("could not tell whether billet has begun to stop this microVM", "runner", j.id, "error", err)

		return
	}

	askCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endedFirstTimeout)
	defer cancel()

	_, ended, err := p.runState(askCtx, j)

	if werr := os.WriteFile(marker, nil, 0o600); werr != nil {
		p.log.Debug("could not mark this microVM as being stopped by billet", "runner", j.id, "error", werr)
	}

	switch {
	case err != nil:
		p.log.Debug("could not tell whether this microVM ended before billet stopped it", "runner", j.id,
			"error", err)
	case ended:
		p.log.Warn("a microVM had already ended before billet stopped it: the guest powered off, panicked or "+
			"was killed; GitHub's record of its job says whether the runner was lost (#956)", "runner", j.id)
	}
}
