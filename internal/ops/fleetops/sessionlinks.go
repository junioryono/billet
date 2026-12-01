package fleetops

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
)

// linksListed bounds the links `billet sessions links` lists.
const linksListed = 100_000

// allLinks is every link, read in one statement, so the list is one moment's:
// an account moving from one subject to another while it is read appears under
// one of them. More than most is refused, never listed in part as though it
// were all.
func allLinks(ctx context.Context, a *alloc.Allocator, most int) ([]alloc.EdgeGitHubLink, error) {
	links, err := a.GitHubLinks(ctx, "", "", most+1)
	switch {
	case err != nil:
		return nil, err
	case len(links) > most:
		return nil, fmt.Errorf("there are more than %d links, more than this command lists; read them from the "+
			"ledger's edge_github_links table", most)
	}

	return links, nil
}

// firstError is a writer that keeps the first error a write answered, so a list
// cut short by its destination fails the command rather than ending as though
// whole.
type firstError struct {
	w   io.Writer
	err error
}

func (f *firstError) Write(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	n, err := f.w.Write(p)
	f.err = err

	return n, err
}

// githubOf is the GitHub person a session's row records, quoted, as the list
// prints it: a GitHub person themselves, an issuer's subject by the account it
// linked, and "-" for an issuer's subject that linked none. The row, not the
// edge: the edge counts a link only while its issuer sets link_github, which this
// command does not read.
func githubOf(s *alloc.EdgeSession) string {
	switch {
	case s.Kind == alloc.EdgeSessionGitHub:
		return strconv.Quote(s.Subject)
	case s.LinkedLogin != "":
		return strconv.Quote(s.LinkedLogin)
	}

	return "-"
}

// linkJSON is one link in `billet sessions links --json`.
type linkJSON struct {
	Issuer        string `json:"issuer"`
	Subject       string `json:"subject"`
	GitHubID      int64  `json:"github_id"`
	GitHubLogin   string `json:"github_login"`
	LinkedAt      string `json:"linked_at"`
	LinkedSession string `json:"linked_session"`
}

// cmdSessionsLinks lists the GitHub accounts people an issuer signed in have
// linked (ADR-036).
func cmdSessionsLinks(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sessions links", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the links as one JSON array")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	links, err := allLinks(ctx, a, linksListed)
	if err != nil {
		return err
	}
	dst := &firstError{w: env.Stdout}

	if *asJSON {
		out := make([]linkJSON, 0, len(links))
		for i := range links {
			l := &links[i]
			out = append(out, linkJSON{Issuer: l.Issuer, Subject: l.Subject, GitHubID: l.GitHubID,
				GitHubLogin: l.GitHubLogin, LinkedAt: l.LinkedAt.UTC().Format(time.RFC3339),
				LinkedSession: l.LinkedSession})
		}
		body, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return fmt.Errorf("encode the links: %w", err)
		}
		fmt.Fprintf(dst, "%s\n", body)

		return dst.err
	}

	if len(links) == 0 {
		fmt.Fprintln(dst, "Nobody has linked a GitHub account.")

		return dst.err
	}

	// EVERY NAME A PERSON, THEIR ISSUER OR GITHUB CHOSE IS QUOTED, so none can forge
	// a line of this list.
	fmt.Fprintf(dst, "%-38s  %-24s  %-20s  %-32s  %s\n", "SUBJECT", "GITHUB", "LINKED", "FROM SESSION", "ISSUER")
	for i := range links {
		l := &links[i]
		fmt.Fprintf(dst, "%-38s  %-24s  %-20s  %-32s  %s\n", strconv.Quote(l.Subject),
			strconv.Quote(l.GitHubLogin)+" ("+strconv.FormatInt(l.GitHubID, 10)+")",
			l.LinkedAt.UTC().Format(time.RFC3339), l.LinkedSession, strconv.Quote(l.Issuer))
	}

	return dst.err
}

// cmdSessionsUnlink removes the GitHub account a subject of an issuer linked and
// ends every session of theirs, so none goes on counting as that GitHub person.
// The edge refuses each on its next request and ends what it was running.
func cmdSessionsUnlink(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sessions unlink", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	subject := fs.String("subject", "", "the issuer's subject whose GitHub link to remove, as `billet sessions links` shows it")
	issuer := fs.String("issuer", "", "the issuer's identifier, as `billet sessions links` shows it")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	switch {
	case !given["subject"] || !given["issuer"] || *subject == "" || *issuer == "":
		return errors.New("usage: billet sessions unlink --subject <sub> --issuer <issuer>")
	case *issuer == "github":
		return errors.New("billet sessions unlink: a GitHub person links nothing; `billet sessions revoke " +
			"--subject <login> --issuer github` ends their sessions")
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	removed, ended, err := a.UnlinkGitHub(ctx, *issuer, *subject, alertMuter())
	if err != nil {
		return err
	}
	// NOTHING REMOVED IS NOT SUCCESS: an operator removing a link under a spelling
	// no link has must not read that it is gone.
	if !removed {
		return fmt.Errorf("billet sessions unlink: %s of issuer %s has no GitHub account linked; "+
			"`billet sessions links` shows each link's subject and issuer as they are kept",
			strconv.Quote(*subject), strconv.Quote(*issuer))
	}

	fmt.Fprintf(env.Stdout, "Removed the GitHub link of %s and ended %d of its sessions. Each is refused on its "+
		"next request.\n", strconv.Quote(*subject), ended)

	return nil
}
