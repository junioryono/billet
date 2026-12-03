package workspaces

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/workspace"
)

// AN OPERATOR IS SHOWN WHOM A WORKSPACE IS SHARED WITH, BY GITHUB'S ID, AND WHO GRANTED AND
// REVOKED WHAT, NEWEST FIRST (#1322); a workspace shared with nobody shows neither.
func TestAnOperatorIsShownAWorkspacesShares(t *testing.T) {
	t.Parallel()

	shares := []workspace.Share{
		{Kind: workspace.GranteePerson, GranteeID: 2002, GranteeLogin: "hubot", Role: workspace.RoleViewer,
			GrantedBy: "octocat", GrantedAt: "2026-12-03T09:00:00Z"},
		{Kind: workspace.GranteeWriters, Role: workspace.RoleCollaborator, GrantedBy: "octocat",
			GrantedAt: "2026-12-03T09:01:00Z"},
	}
	events := []alloc.ShareEvent{
		{At: "2026-12-03T09:02:00Z", Kind: alloc.ShareRevoked, GranteeKind: workspace.GranteePerson,
			GranteeLogin: "monalisa", Role: workspace.RoleViewer, Actor: "operator:alice"},
	}

	var out bytes.Buffer
	printShares(&out, shares, events)

	for _, want := range []string{"hubot", "2002", "viewer", "(the repository's writers)", "collaborator",
		"revoke", "monalisa", "operator:alice"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show printed %q, want it to say %q", out.String(), want)
		}
	}

	out.Reset()
	printShares(&out, nil, nil)

	if out.Len() != 0 {
		t.Errorf("a workspace shared with nobody printed %q", out.String())
	}
}

// AN OPERATOR'S UNSHARE NAMES ONE GRANTEE, refused before the ledger is opened otherwise.
func TestAnOperatorsUnshareNamesOneGrantee(t *testing.T) {
	t.Parallel()

	id := strings.Repeat("a", 32)

	for _, args := range [][]string{
		{"unshare", id, "--config", "/nonexistent/billet.yaml"},
		{"unshare", id, "--with", "hubot", "--writers", "--config", "/nonexistent/billet.yaml"},
		{"unshare", id, "--with", "hubot", "--github-id", "2002", "--config", "/nonexistent/billet.yaml"},
		{"unshare", id, "--github-id", "010", "--config", "/nonexistent/billet.yaml"},
	} {
		var out bytes.Buffer

		err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}, args)
		if err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%v: %v, want its usage", args, err)
		}
	}
}
