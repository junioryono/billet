package workspaces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/workspace"
)

// shareEventsShown bounds the share events `billet workspaces show` prints.
const shareEventsShown = 20

// printShares is who a workspace is shared with (#1322), and its latest share events.
func printShares(out io.Writer, shares []workspace.Share, events []alloc.ShareEvent) {
	if len(shares) > 0 {
		fmt.Fprintln(out, "\nShared with:")

		w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "  GRANTEE\tGITHUB ID\tROLE\tGRANTED BY\tSINCE")

		for i := range shares {
			s := &shares[i]
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", grantee(s.Kind, s.GranteeLogin), githubID(s.GranteeID), s.Role,
				dash(s.GrantedBy), s.GrantedAt)
		}

		_ = w.Flush()
	}

	if len(events) > 0 {
		fmt.Fprintln(out, "\nShare events, newest first:")

		w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "  AT\tEVENT\tGRANTEE\tROLE\tBY")

		for i := range events {
			e := &events[i]
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", e.At, e.Kind, grantee(e.GranteeKind, e.GranteeLogin), e.Role,
				dash(e.Actor))
		}

		_ = w.Flush()
	}
}

// grantee is whom a share names, in a column.
func grantee(kind workspace.GranteeKind, login string) string {
	if kind == workspace.GranteeWriters {
		return "(the repository's writers)"
	}

	return dash(login)
}

func githubID(id int64) string {
	if id <= 0 {
		return "-"
	}

	return fmt.Sprint(id)
}

// unshare is `billet workspaces unshare <workspace> (--with <login> | --writers) --by NAME`: an
// operator revoking a share of any workspace, which ends what it opened at once, recorded
// in its share events as theirs. It asks nothing of GitHub.
func unshare(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces unshare", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	with := fs.String("with", "", "the GitHub login the share names")
	githubIDFlag := fs.String("github-id", "", "GitHub's id for the person the share names, as show lists it")
	writers := fs.Bool("writers", false, "revoke the share with everyone who may write its repository")
	by := fs.String("by", "", "who is revoking it, recorded with the revocation")

	usage := "billet workspaces unshare <workspace> (--with <login> | --github-id <id> | --writers) [--by NAME]"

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

	a, _, closeDB, err := app.OpenOperator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	kind := workspace.GranteePerson
	if *writers {
		kind = workspace.GranteeWriters
	}

	s, err := a.UnshareWorkspace(ctx, alloc.UnshareRequest{WorkspaceID: id, Actor: operatorName(*by), Kind: kind,
		GranteeLogin: *with, GranteeID: githubID})
	if err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Revoked workspace %s's share with %s; the control plane ends what it opened within "+
		"seconds.\n", id, grantee(s.Kind, s.GranteeLogin))

	return nil
}
