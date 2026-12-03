package ws

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// SHARE SENDS ONE GRANTEE AND A ROLE, AND SAYS WHAT A COLLABORATOR MAY DO ON THE OWNER'S
// BEHALF; UNSHARE NAMES THE GRANTEE IN ITS QUERY; A COMMAND THAT NAMES NEITHER OR BOTH IS
// REFUSED BEFORE ANYTHING IS SENT (#1322).
func TestShareAndUnshareSayWhomTheyName(t *testing.T) {
	t.Parallel()

	e := newFakeEdge(t)
	out := &syncBuffer{}
	env := testEnv(t, out, nil)

	if err := loginWith(t, e, env, out); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}

	id := strings.Repeat("a", 32)

	var said bytes.Buffer
	senv := env
	senv.Stdout = &said

	// A COLLABORATOR WITHOUT --yes: the owner is told what one reaches, and nothing is sent.
	err := Run(t.Context(), senv, []string{"share", id, "--with", "hubot", "--role", "collaborator"})
	if err == nil || !strings.Contains(err.Error(), "--yes") || !strings.Contains(said.String(),
		"can read and write your home") {
		t.Fatalf("a collaborator share without --yes: %v, said %q", err, said.String())
	}

	e.mu.Lock()
	sent := e.shared
	e.mu.Unlock()

	if sent != (apiwire.ShareRequest{}) {
		t.Fatalf("a collaborator share without --yes sent %+v", sent)
	}

	said.Reset()

	if err := Run(t.Context(), senv, []string{"share", id, "--with", "hubot", "--role", "collaborator",
		"--yes"}); err != nil {
		t.Fatalf("share: %v", err)
	}

	e.mu.Lock()
	shared := e.shared
	e.mu.Unlock()

	if shared != (apiwire.ShareRequest{Login: "hubot", Role: "collaborator", AcknowledgeOwnerAccess: true}) {
		t.Errorf("the share sent %+v", shared)
	}

	// WITH --yes TOO, the owner is told what a collaborator reaches.
	if !strings.Contains(said.String(), "can read and write your home") {
		t.Errorf("a collaborator share with --yes said %q, want the notice", said.String())
	}

	if !strings.Contains(said.String(), "Shared "+id+" with hubot as collaborator") ||
		!strings.Contains(said.String(), "drives your agent on your sign-in") {
		t.Errorf("share printed %q", said.String())
	}

	if err := Run(t.Context(), senv, []string{"share", id, "--writers", "--role", "viewer"}); err != nil {
		t.Fatalf("share with the writers: %v", err)
	}

	e.mu.Lock()
	shared = e.shared
	e.mu.Unlock()

	if shared != (apiwire.ShareRequest{Writers: true, Role: "viewer"}) {
		t.Errorf("the writers' share sent %+v", shared)
	}

	// AN ANSWER NAMING ANOTHER GRANTEE is not this share's.
	e.mu.Lock()
	e.shareLogin = "monalisa"
	e.mu.Unlock()

	if err := Run(t.Context(), senv, []string{"share", id, "--with", "hubot", "--role", "viewer"}); err == nil {
		t.Error("an answer naming another grantee was taken")
	}

	// AN ANSWER NAMING ANOTHER ROLE is not this share's either.
	e.mu.Lock()
	e.shareLogin, e.shareRole = "", "collaborator"
	e.mu.Unlock()

	if err := Run(t.Context(), senv, []string{"share", id, "--with", "hubot", "--role", "viewer"}); err == nil {
		t.Error("an answer naming another role was taken")
	}

	// A REVOCATION BY GITHUB'S ID asks by it.
	if err := Run(t.Context(), senv, []string{"unshare", id, "--github-id", "2002"}); err != nil {
		t.Fatalf("unshare by GitHub's id: %v", err)
	}

	e.mu.Lock()
	byID := e.unshared
	e.mu.Unlock()

	if byID != "github_id=2002" {
		t.Errorf("the revocation by id asked %q", byID)
	}

	if err := Run(t.Context(), senv, []string{"unshare", id, "--with", "hubot"}); err != nil {
		t.Fatalf("unshare: %v", err)
	}

	e.mu.Lock()
	unshared := e.unshared
	e.mu.Unlock()

	if unshared != "login=hubot" {
		t.Errorf("the revocation asked %q", unshared)
	}

	for _, args := range [][]string{
		{"share", id, "--role", "viewer"},
		{"share", id, "--with", "hubot", "--writers", "--role", "viewer"},
		{"share", id, "--with", "hubot"},
		{"unshare", id},
		{"unshare", id, "--with", "hubot", "--writers"},
		{"unshare", id, "--with", "hubot", "--github-id", "2002"},
		{"unshare", id, "--github-id", "010"},
		{"unshare", id, "--github-id", "0x7d2"},
		{"unshare", id, "--github-id", "0", "--writers"},
	} {
		if err := Run(t.Context(), senv, args); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%v: %v, want its usage", args, err)
		}
	}
}

// SHOW SAYS HOW A WORKSPACE IS SHARED: to a grantee the role they reach it as, to its owner
// whom it is shared with and what that means, and to both where the agent's own session
// may be shared.
func TestShowSaysHowAWorkspaceIsShared(t *testing.T) {
	t.Parallel()

	owner := apiwire.WorkspaceResponse{ID: "w1", Name: "steady", Owner: "octocat", Repository: "acme/web",
		State: "running", Role: "owner", Shares: []apiwire.WorkspaceShare{
			{Grantee: apiwire.GranteePerson, Login: "hubot", GitHubID: 2002, Role: "viewer", GrantedAt: "then"},
			{Grantee: apiwire.GranteeWriters, Role: "collaborator", GrantedAt: "later"}}}

	var out bytes.Buffer
	if err := printWorkspace(&out, owner, false); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"shared with: hubot (GitHub id 2002) as viewer", "shared with: everyone GitHub says may write " +
		"its repository as collaborator", "drives your agent on your sign-in", `session is titled "steady"`,
		"https://code.claude.com/docs/en/share-sessions"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the owner's show printed %q, want it to say %q", out.String(), want)
		}
	}

	grantee := owner
	grantee.Role, grantee.Shares = "viewer", nil
	out.Reset()

	if err := printWorkspace(&out, grantee, false); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out.String(), "shared with you as viewer, by octocat") ||
		strings.Contains(out.String(), "shared with: ") {
		t.Errorf("a viewer's show printed %q", out.String())
	}
}
