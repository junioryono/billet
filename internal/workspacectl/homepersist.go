package workspacectl

import (
	"context"
	"slices"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A HOME'S PERSISTED DIRECTORIES (#1339): server.workspaces.homes.persist, carried with a
// launch's or a fork's home to a node at the wire that names them to its guest, whose start
// links each from the workspace account's ~ into the home. Never a reason to end a start: a
// workspace whose node or golden predates them runs with each on its own disk, and its row
// says why. An empty row says only that its start named them to a guest that reads them (or
// none are configured): whether each was linked is the guest's word, in its own log.

// homePersistOf is the directories the deployment's homes persist, none without homes.
func homePersistOf(cfg *config.WorkspacesConfig) []string {
	if h := homesOf(cfg); h != nil {
		return slices.Clone(h.Persist)
	}

	return nil
}

// withHomePersist is home carrying the directories the deployment's homes persist, for a
// start of kind sent to a process at wire, and whether it carries them: a launch's or a
// fork's alone, since a resume restores its own suspension, whose guest linked them when it
// first started; and only at the wire that carries them, below which the start goes as it
// did. Home itself is never changed: a start's home is a cached value sent again.
func (c *Controller) withHomePersist(home *nodeapi.WorkspaceDelivery, kind nodeapi.CommandKind,
	wire int,
) (*nodeapi.WorkspaceDelivery, bool) {
	persist := homePersistOf(c.cfg)

	if home == nil || home.Home == nil || len(persist) == 0 || kind == nodeapi.CommandWorkspaceResume ||
		wire < nodeapi.VersionHomePersist {
		return home, false
	}

	h := *home.Home
	h.Persist = persist

	return &nodeapi.WorkspaceDelivery{Kind: home.Kind, Home: &h}, true
}

// homePersistReason is why a start's home persists none of its directories, and whether
// that is to be recorded: a start of kind, with a home or not, its list carried or not, to
// a process at wire, which no host was handed before (first) or which is asked again,
// answered OK with res, on a deployment configured to persist some.
//
// A RESUME SAYS NOTHING NEW. NOR DOES A START ASKED AGAIN, either way: the VMM its answer
// names may be one an earlier send restored, at another wire, whose guest was named another
// list or none, so what is recorded is what a first send proves, and a row a lost answer
// left is no refusal recorded, never a proof the directories were linked.
func homePersistReason(kind nodeapi.CommandKind, home, carried bool, wire int, first, configured bool,
	res *nodeapi.WorkspaceResult,
) (workspace.HomePersistRefusal, bool) {
	if kind == nodeapi.CommandWorkspaceResume {
		return "", false
	}

	var why workspace.HomePersistRefusal

	switch {
	case !home || !configured:
	case !carried || wire < nodeapi.VersionHomePersist:
		why = workspace.HomePersistNodePredates
	case res != nil && res.HomePersistUnsupported:
		why = workspace.HomePersistGoldenPredates
	}

	return why, first
}

// homePersistStarted records why ws's home persists none of its directories, or that it
// names them, once a start was answered OK with res (homePersistReason). RECORDED THOUGH THE
// PASS ENDS, as the clone's and the conversation's observations are: the start is proved,
// and no later pass asks it again. A record that could not be written is said, and decides
// nothing.
func (c *Controller) homePersistStarted(ctx context.Context, ws workspace.Workspace, kind nodeapi.CommandKind,
	home, carried bool, wire int, first bool, res *nodeapi.WorkspaceResult,
) {
	why, record := homePersistReason(kind, home, carried, wire, first, len(homePersistOf(c.cfg)) > 0, res)
	if !record || ws.HomePersistRefusal == why {
		return
	}

	if why != "" {
		c.log.Warn("a workspace's home persists none of its directories, so a tool's sign-in in it stays there",
			"workspace", ws.ID, "golden", ws.GoldenID, "reason", string(why))
	}

	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
	err := c.alloc.SetWorkspaceHomePersistRefusal(recordCtx, ws.ID, why)

	cancel()

	if err != nil {
		c.log.Warn("could not record why a workspace's home persists none of its directories; it shows no refusal",
			"workspace", ws.ID, "reason", string(why), "error", err)
	}
}
