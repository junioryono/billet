package fleetops

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
)

const linkIssuer = "https://acme.cloudflareaccess.com"

// seedLinkedSession writes a standing session the issuer signed subject in with,
// and links it to the GitHub account login (id), as the edge would after the
// person proved it.
func seedLinkedSession(t *testing.T, cfg, id, subject string, githubID int64, login string) {
	t.Helper()

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer closeDB()

	now := time.Now()
	sum := sha256.Sum256([]byte("token-" + id))
	csrf := sha256.Sum256([]byte("csrf-" + id))
	if err := a.CreateEdgeSession(t.Context(), alloc.NewEdgeSession{ID: id, TokenHash: hex.EncodeToString(sum[:]),
		CSRFHash: hex.EncodeToString(csrf[:]), Kind: alloc.EdgeSessionOIDC, Issuer: linkIssuer, Subject: subject,
		DisplayName: subject + "@example.com", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}
	if login == "" {
		return
	}
	if _, err := a.LinkGitHub(t.Context(), alloc.NewGitHubLink{Issuer: linkIssuer, Subject: subject,
		GitHubID: githubID, GitHubLogin: login, SessionID: id}); err != nil {
		t.Fatalf("LinkGitHub: %v", err)
	}
}

// A LINK IS LISTED WITH THE SESSIONS THAT CARRY IT, AND UNLINKING ENDS THEM: the
// link and the sessions are gone together, and another subject's are left.
func TestALinkIsListedAndUnlinkingEndsItsSessions(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	seedLinkedSession(t, cfg, sessOcto1, "s-1", 1001, "octocat")
	seedLinkedSession(t, cfg, sessHubot, "s-2", 0, "")
	seedSessions(t, cfg, map[string]string{sessOcto2: "hubot"})

	env, out := bufferedEnv()
	if err := Sessions(t.Context(), env, []string{"list", "--config", cfg, "--json"}); err != nil {
		t.Fatalf("billet sessions list --json: %v", err)
	}
	var listed []sessionJSON
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil {
		t.Fatalf("decode the list: %v\n%s", err, out)
	}
	byID := map[string]sessionJSON{}
	for _, s := range listed {
		byID[s.ID] = s
	}
	if s := byID[sessOcto1]; s.LinkedID != 1001 || s.LinkedLogin != "octocat" {
		t.Errorf("the linked session in the list = %+v; want it carrying octocat (1001)", s)
	}
	if s := byID[sessHubot]; s.LinkedID != 0 || s.LinkedLogin != "" {
		t.Errorf("the unlinked session in the list = %+v; want no link", s)
	}

	text, said := bufferedEnv()
	if err := Sessions(t.Context(), text, []string{"list", "--config", cfg}); err != nil {
		t.Fatalf("billet sessions list: %v", err)
	}
	for id, want := range map[string]string{sessOcto1: `"octocat"`, sessHubot: " - ", sessOcto2: `"hubot"`} {
		line := lineWith(said.String(), id)
		if !strings.Contains(line, want) {
			t.Errorf("the list's line for %s = %q; want its GitHub column %s", id, line, want)
		}
	}

	links, shown := bufferedEnv()
	if err := Sessions(t.Context(), links, []string{"links", "--config", cfg, "--json"}); err != nil {
		t.Fatalf("billet sessions links --json: %v", err)
	}
	var got []linkJSON
	if err := json.Unmarshal(shown.Bytes(), &got); err != nil {
		t.Fatalf("decode the links: %v\n%s", err, shown)
	}
	if len(got) != 1 || got[0].Subject != "s-1" || got[0].GitHubID != 1001 || got[0].Issuer != linkIssuer ||
		got[0].LinkedSession != sessOcto1 {
		t.Fatalf("links = %+v; want s-1's alone", got)
	}

	done, reported := bufferedEnv()
	if err := Sessions(t.Context(), done, []string{"unlink", "--config", cfg, "--subject", "s-1", "--issuer",
		linkIssuer}); err != nil {
		t.Fatalf("billet sessions unlink: %v", err)
	}
	if !strings.Contains(reported.String(), "ended 1 of its sessions") {
		t.Errorf("unlink said %q; want the one session it ended counted", reported)
	}

	standing := standingIDs(t, cfg)
	if strings.Contains(strings.Join(standing, ","), sessOcto1) || len(standing) != 2 {
		t.Errorf("standing after the unlink = %v; want the unlinked subject's session gone and the others left",
			standing)
	}

	again, _ := bufferedEnv()
	if err := Sessions(t.Context(), again, []string{"unlink", "--config", cfg, "--subject", "s-1", "--issuer",
		linkIssuer}); err == nil || !strings.Contains(err.Error(), "has no GitHub account linked") {
		t.Errorf("unlinking a subject with no link: %v; want it refused as nothing removed", err)
	}
}

// AN UNLINK THAT DOES NOT NAME EXACTLY ONE LINK IS REFUSED, and removes nothing.
func TestAnUnlinkThatSaysTooLittleIsRefused(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	seedLinkedSession(t, cfg, sessOcto1, "s-1", 1001, "octocat")

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no subject":    {[]string{"--issuer", linkIssuer}, "usage: billet sessions unlink"},
		"no issuer":     {[]string{"--subject", "s-1"}, "usage: billet sessions unlink"},
		"an empty one":  {[]string{"--subject", "", "--issuer", linkIssuer}, "usage: billet sessions unlink"},
		"an id instead": {[]string{"--subject", "s-1", "--issuer", linkIssuer, sessOcto1}, "unexpected argument"},
		"github":        {[]string{"--subject", "octocat", "--issuer", "github"}, "a GitHub person links nothing"},
	} {
		env, _ := bufferedEnv()
		err := Sessions(t.Context(), env, append([]string{"unlink", "--config", cfg}, tc.args...))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v; want one saying %q", name, err, tc.want)
		}
	}

	if got := standingIDs(t, cfg); len(got) != 1 {
		t.Errorf("standing after every refusal = %v; want the linked session left", got)
	}
}

// lineWith is the line of s holding needle, or "" for none.
func lineWith(s, needle string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}

	return ""
}

// EVERY LINK IS LISTED, in one reading, and more than the command lists is
// refused, never listed in part as though it were all; a list its destination
// cut short fails the command.
func TestEveryLinkIsListedOrNoneIs(t *testing.T) {
	cfg := writeJobsConfig(t, t.TempDir())
	for n := range 5 {
		seedLinkedSession(t, cfg, fmt.Sprintf("%032x", n+1), fmt.Sprintf("s-%d", n), int64(2000+n),
			fmt.Sprintf("person-%d", n))
	}

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	links, err := allLinks(t.Context(), a, 5)
	if err != nil || len(links) != 5 {
		t.Errorf("every link, at most 5 = %d, %v; want all 5", len(links), err)
	}
	if links, err := allLinks(t.Context(), a, 4); err == nil || !strings.Contains(err.Error(), "more than 4 links") {
		t.Errorf("every link, at most 4 = %d, %v; want refused as more than it lists", len(links), err)
	}
	closeDB()

	for _, args := range [][]string{{"links", "--config", cfg}, {"links", "--config", cfg, "--json"}} {
		env, _ := bufferedEnv()
		env.Stdout = brokenWriter{}
		if err := Sessions(t.Context(), env, args); err == nil {
			t.Errorf("billet sessions %v to a destination that refuses every write succeeded", args)
		}
	}
}

// brokenWriter refuses every write, as a full disk does.
type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }
