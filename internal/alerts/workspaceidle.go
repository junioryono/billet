package alerts

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// WorkspaceIdle is the condition of a workspace nothing has been seen to use for
// server.workspaces.idle_warning (ADR-017). It warns and recommends a suspension; a
// timer never stops a workspace, so nothing is done to it.
const WorkspaceIdle Condition = "workspace-idle"

// WorkspaceIdleNotice is what a destination is told about an idle workspace.
//
// ITS OWN TYPE, BESIDE Notice, because a workspace is not a job: Notice's JSON is a
// contract about jobs, and a workspace's fields there would be a second meaning for
// one shape. The same rule holds here: a field is added, never renamed.
type WorkspaceIdleNotice struct {
	Version        int       `json:"billet_alert"`
	Condition      Condition `json:"condition"`
	Workspace      string    `json:"workspace"`
	Name           string    `json:"name"`
	Owner          string    `json:"owner"`
	Organisation   string    `json:"organisation"`
	Repository     string    `json:"repository"`
	IdleSeconds    int64     `json:"idle_seconds"`
	Recommendation string    `json:"recommendation"`
	FiredAt        time.Time `json:"fired_at"`
}

// NewWorkspaceIdleNotice is what is said about a workspace idle since since.
func NewWorkspaceIdleNotice(id, name, owner, organisation, repository string, since, now time.Time) WorkspaceIdleNotice {
	idle := max(now.Sub(since), 0)

	return WorkspaceIdleNotice{
		Version: NoticeVersion, Condition: WorkspaceIdle, Workspace: id, Name: name, Owner: owner,
		Organisation: organisation, Repository: repository, IdleSeconds: int64(idle.Seconds()),
		Recommendation: "suspend it if it is no longer in use; billet stops nothing on its own",
		FiredAt:        now.UTC(),
	}
}

// Render is the body of the request a destination of this kind is sent.
func (n *WorkspaceIdleNotice) Render(kind config.AlertDestinationKind) ([]byte, error) {
	body := any(n)
	if kind == config.AlertSlack {
		var b strings.Builder

		idle := (time.Duration(n.IdleSeconds) * time.Second).String()
		fmt.Fprintf(&b, "billet: workspace %s of %s in %s has been idle for %s; %s",
			slackEscape(n.Name), slackEscape(n.Owner), slackEscape(n.Repository), idle,
			slackEscape(n.Recommendation))

		body = map[string]string{"text": b.String()}
	}

	out, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("alerts: render a workspace notice: %w", err)
	}

	return out, nil
}
