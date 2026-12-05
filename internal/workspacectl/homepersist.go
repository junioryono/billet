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
// links each from the workspace account's ~ into the home. Never a reason to hold or end a
// start: a workspace whose node or golden predates them runs with each on its own disk, and
// its row says why.

// homePersistOf is the directories the deployment's homes persist, none without homes.
func homePersistOf(cfg *config.WorkspacesConfig) []string {
	if h := homesOf(cfg); h != nil {
		return slices.Clone(h.Persist)
	}

	return nil
}

// withHomePersist is home carrying the directories the deployment's homes persist, for a
// start of kind sent to a process at wire: a launch's or a fork's alone, since a resume
// restores its own suspension, whose guest linked them when it first started; and only at
// the wire that carries them, below which the start goes as it did. Home itself is never
// changed: a start's home is a cached value sent again.
func (c *Controller) withHomePersist(home *nodeapi.WorkspaceDelivery, kind nodeapi.CommandKind,
	wire int,
) *nodeapi.WorkspaceDelivery {
	persist := homePersistOf(c.cfg)

	if home == nil || home.Home == nil || len(persist) == 0 || kind == nodeapi.CommandWorkspaceResume ||
		wire < nodeapi.VersionHomePersist {
		return home
	}

	h := *home.Home
	h.Persist = persist

	return &nodeapi.WorkspaceDelivery{Kind: home.Kind, Home: &h}
}

// homePersistStarted records why ws's home persists none of its directories, or that it
// does, once a start of kind sent to a process at wire, carrying home or not, was answered
// OK with res. A resume says nothing new. A record that could not be written is said, and
// decides nothing.
func (c *Controller) homePersistStarted(ctx context.Context, ws workspace.Workspace, kind nodeapi.CommandKind,
	wire int, home bool, res *nodeapi.WorkspaceResult,
) {
	if kind == nodeapi.CommandWorkspaceResume {
		return
	}

	why := workspace.HomePersistRefusal("")

	if home && len(homePersistOf(c.cfg)) > 0 {
		switch {
		case wire < nodeapi.VersionHomePersist:
			why = workspace.HomePersistNodePredates
		case res != nil && res.HomePersistUnsupported:
			why = workspace.HomePersistGoldenPredates
		}
	}

	if ws.HomePersistRefusal == why {
		return
	}

	if why != "" {
		c.log.Warn("a workspace's home persists none of its directories, so a tool's sign-in in it stays there",
			"workspace", ws.ID, "golden", ws.GoldenID, "reason", string(why))
	}

	if err := c.alloc.SetWorkspaceHomePersistRefusal(ctx, ws.ID, why); err != nil {
		c.log.Warn("could not record why a workspace's home persists none of its directories; it is written again "+
			"at its next start", "workspace", ws.ID, "error", err)
	}
}
