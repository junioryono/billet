package ws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/workspace"
)

// share is `billet ws share <workspace> (--with <login> | --writers) --role viewer|collaborator`:
// one of the person's own workspaces shared with a teammate, or with everyone GitHub says
// may write its repository (#1322). It prints what a collaborator may do on their behalf.
func share(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws share", env.Stdout)
	c := addCommon(fs)
	with := fs.String("with", "", "the GitHub login of the person to share it with")
	writers := fs.Bool("writers", false, "share it with everyone GitHub says may write its repository")
	role := fs.String("role", "", "viewer (the workspace and its previews) or collaborator (a terminal too, "+
		"which drives your agent on your sign-in, reads and writes your home and reads its secrets)")
	yes := fs.Bool("yes", false, "acknowledge what a collaborator reaches; a collaborator share requires it")

	usage := "billet ws share <workspace> (--with <login> | --writers) --role viewer|collaborator [--yes]"

	id, err := oneID(fs, args, usage)
	if err != nil {
		return err
	}

	if (*with == "") == !*writers || *role == "" {
		return errors.New("usage: " + usage)
	}

	// A COLLABORATOR IS CHOSEN DELIBERATELY: the owner is told what they reach before any
	// collaborator share is sent, --yes or not (on standard error beside --json, so the
	// answer stays one document), and shares as one only with --yes.
	if *role == string(workspace.RoleCollaborator) {
		told := env.Stdout
		if *c.asJSON {
			told = env.Stderr
		}

		fmt.Fprintln(told, workspace.ShareNotice)

		if !*yes {
			return errors.New("a collaborator share needs --yes, once you have read what a collaborator reaches")
		}
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var out apiwire.ShareResponse
	if err := cl.do(ctx, http.MethodPut, "/api/v1/workspaces/"+id+"/shares",
		apiwire.ShareRequest{Login: *with, Writers: *writers, Role: *role,
			AcknowledgeOwnerAccess: *role == string(workspace.RoleCollaborator) && *yes}, &out); err != nil {
		return err
	}

	// AN ANSWER FOR ANOTHER WORKSPACE, GRANTEE OR ROLE, OR NONE, is not this request's.
	if out.Workspace != id || out.Revoked || !answersFor(out.Share, *with, 0, *writers) || out.Share.Role != *role {
		return fmt.Errorf("the control plane's answer to the share names another; whether it was recorded is " +
			"not known")
	}

	if *c.asJSON {
		return printJSON(env.Stdout, out)
	}

	fmt.Fprintf(env.Stdout, "Shared %s with %s as %s.\n", id, granteeWords(out.Share), out.Share.Role)

	if out.Notice != "" {
		fmt.Fprintln(env.Stdout, out.Notice)
	}

	return nil
}

// unshare is `billet ws unshare <workspace> (--with <login> | --github-id <id> | --writers)`:
// a share of one of the person's own workspaces revoked, and what it opened ended at once.
func unshare(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws unshare", env.Stdout)
	c := addCommon(fs)
	with := fs.String("with", "", "the GitHub login the share names")
	githubIDFlag := fs.String("github-id", "", "GitHub's id for the person the share names, as `billet ws show` lists it")
	writers := fs.Bool("writers", false, "revoke the share with everyone who may write its repository")

	usage := "billet ws unshare <workspace> (--with <login> | --github-id <id> | --writers)"

	id, err := oneID(fs, args, usage)
	if err != nil {
		return err
	}

	named := 0
	for _, given := range []bool{*with != "", *githubIDFlag != "", *writers} {
		if given {
			named++
		}
	}

	if named != 1 {
		return errors.New("usage: " + usage)
	}

	// ONE CANONICAL SPELLING, as the API reads it: 010 is never id 8.
	var githubID int64
	if *githubIDFlag != "" {
		id, err := workspace.ParseGitHubID(*githubIDFlag)
		if err != nil {
			return fmt.Errorf("usage: %s: %w", usage, err)
		}

		githubID = id
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	q := url.Values{}

	switch {
	case *writers:
		q.Set("writers", "true")
	case githubID > 0:
		q.Set("github_id", fmt.Sprint(githubID))
	default:
		q.Set("login", *with)
	}

	var out apiwire.ShareResponse
	if err := cl.do(ctx, http.MethodDelete, "/api/v1/workspaces/"+id+"/shares?"+q.Encode(), nil, &out); err != nil {
		return err
	}

	if out.Workspace != id || !out.Revoked || !answersFor(out.Share, *with, githubID, *writers) {
		return fmt.Errorf("the control plane's answer to the revocation names another; whether it was recorded " +
			"is not known")
	}

	if *c.asJSON {
		return printJSON(env.Stdout, out)
	}

	fmt.Fprintf(env.Stdout, "Revoked %s's share with %s; what it opened has ended.\n", id, granteeWords(out.Share))

	return nil
}

// answersFor says s is the share a command named: the writers share, naming nobody, or a
// person's, by GitHub's id when the command named one, else by the login, compared as
// GitHub compares logins, with an id of its own.
func answersFor(s apiwire.WorkspaceShare, login string, githubID int64, writers bool) bool {
	switch {
	case writers:
		return s.Grantee == apiwire.GranteeWriters && s.Login == "" && s.GitHubID == 0
	case s.Grantee != apiwire.GranteePerson || s.GitHubID <= 0:
		return false
	case githubID > 0:
		return s.GitHubID == githubID
	default:
		return equalFoldASCII(s.Login, login)
	}
}

// equalFoldASCII compares two logins as GitHub does: in ASCII, case aside.
func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range len(a) {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}

		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}

		if x != y {
			return false
		}
	}

	return true
}

// granteeWords is whom a share names, in words.
func granteeWords(s apiwire.WorkspaceShare) string {
	if s.Grantee == apiwire.GranteeWriters {
		return "everyone GitHub says may write its repository"
	}

	return s.Login
}

// printSharing is what `billet ws show` says of a workspace's sharing: the role the
// person reaches it as when it is not theirs, who its owner shares it with, and where its
// agent's own session may be shared.
func printSharing(out io.Writer, ws apiwire.WorkspaceResponse) {
	if ws.Role != "" && ws.Role != workspace.BasisOwner {
		fmt.Fprintf(out, "  shared with you as %s, by %s\n", ws.Role, ws.Owner)
	}

	for _, s := range ws.Shares {
		if s.Grantee == apiwire.GranteePerson {
			fmt.Fprintf(out, "  shared with: %s (GitHub id %d) as %s, since %s\n", s.Login, s.GitHubID, s.Role,
				dash(s.GrantedAt))

			continue
		}

		fmt.Fprintf(out, "  shared with: %s as %s, since %s\n", granteeWords(s), s.Role, dash(s.GrantedAt))
	}

	if ws.Role == workspace.BasisOwner && len(ws.Shares) > 0 {
		fmt.Fprintln(out, "  "+workspace.ShareNotice)
	}

	fmt.Fprintf(out, "  session:     its agent's Remote Control session is titled %q; sharing that session is "+
		"claude.ai's (%s), and billet's share is what reaches this workspace\n", ws.Name, workspace.AgentSessionDoc)
}
