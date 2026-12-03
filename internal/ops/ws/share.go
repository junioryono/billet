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
		"which drives your agent on your sign-in and can read your home)")

	usage := "billet ws share <workspace> (--with <login> | --writers) --role viewer|collaborator"

	id, err := oneID(fs, args, usage)
	if err != nil {
		return err
	}

	if (*with == "") == !*writers || *role == "" {
		return errors.New("usage: " + usage)
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	var out apiwire.ShareResponse
	if err := cl.do(ctx, http.MethodPut, "/api/v1/workspaces/"+id+"/shares",
		apiwire.ShareRequest{Login: *with, Writers: *writers, Role: *role}, &out); err != nil {
		return err
	}

	// AN ANSWER FOR ANOTHER WORKSPACE OR GRANTEE, OR NONE, is not this request's.
	if out.Workspace != id || out.Revoked || !answersFor(out.Share, *with, *writers) {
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

// unshare is `billet ws unshare <workspace> (--with <login> | --writers)`: a share of one
// of the person's own workspaces revoked, and what it opened ended at once.
func unshare(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet ws unshare", env.Stdout)
	c := addCommon(fs)
	with := fs.String("with", "", "the GitHub login the share names")
	writers := fs.Bool("writers", false, "revoke the share with everyone who may write its repository")

	usage := "billet ws unshare <workspace> (--with <login> | --writers)"

	id, err := oneID(fs, args, usage)
	if err != nil {
		return err
	}

	if (*with == "") == !*writers {
		return errors.New("usage: " + usage)
	}

	cl, err := signedIn(ctx, env, *c.server)
	if err != nil {
		return err
	}

	q := url.Values{}
	if *writers {
		q.Set("writers", "true")
	} else {
		q.Set("login", *with)
	}

	var out apiwire.ShareResponse
	if err := cl.do(ctx, http.MethodDelete, "/api/v1/workspaces/"+id+"/shares?"+q.Encode(), nil, &out); err != nil {
		return err
	}

	if out.Workspace != id || !out.Revoked || !answersFor(out.Share, *with, *writers) {
		return fmt.Errorf("the control plane's answer to the revocation names another; whether it was recorded " +
			"is not known")
	}

	if *c.asJSON {
		return printJSON(env.Stdout, out)
	}

	fmt.Fprintf(env.Stdout, "Revoked %s's share with %s; what it opened has ended.\n", id, granteeWords(out.Share))

	return nil
}

// answersFor says s is the share a command named: the writers share, or a person's by the
// login, compared as GitHub compares logins.
func answersFor(s apiwire.WorkspaceShare, login string, writers bool) bool {
	if writers {
		return s.Grantee == apiwire.GranteeWriters
	}

	return s.Grantee == apiwire.GranteePerson && equalFoldASCII(s.Login, login)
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
		fmt.Fprintf(out, "  shared with: %s as %s, since %s\n", granteeWords(s), s.Role, dash(s.GrantedAt))
	}

	if ws.Role == workspace.BasisOwner && len(ws.Shares) > 0 {
		fmt.Fprintln(out, "  "+workspace.ShareNotice)
	}

	fmt.Fprintf(out, "  agent:       its Remote Control session is titled %q; sharing that session is "+
		"claude.ai's (%s), and billet's share is what reaches this workspace\n", ws.Name, workspace.AgentSessionDoc)
}
