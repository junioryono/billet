package alloc

import (
	"errors"
	"testing"
	"time"
)

// accessIssuer is an identity-aware proxy's issuer, as a configuration names it.
const accessIssuer = "https://acme.cloudflareaccess.com"

// issuerSessionFor is a session the issuer signed subject in with, created at now
// and lasting an hour, whose token is "token-"+id.
func issuerSessionFor(id, issuer, subject string, now time.Time) NewEdgeSession {
	return NewEdgeSession{ID: id, TokenHash: hashOf("token-" + id), CSRFHash: hashOf("csrf-" + id),
		Kind: EdgeSessionOIDC, Issuer: issuer, Subject: subject, DisplayName: subject + "@example.com",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
}

const (
	sessionD = "dddddddddddddddddddddddddddddddd"
	sessionE = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

// sessionRow is the session a test made, by its id, read back by its token.
func sessionRow(t *testing.T, a *Allocator, id string) EdgeSession {
	t.Helper()

	s, err := a.EdgeSession(t.Context(), hashOf("token-"+id))
	if err != nil {
		t.Fatalf("EdgeSession %s: %v", id, err)
	}

	return s
}

// A LINK IS WRITTEN FROM THE SESSION THAT PROVED IT, which carries it at once, and
// a session the subject signs in with later carries it from the ledger.
func TestALinkIsWrittenFromItsSessionAndCarriedByTheNext(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(sessionA, accessIssuer, "s-1", now)); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); !errors.Is(err, ErrNoGitHubLink) {
		t.Fatalf("GitHubLink before any link = %v; want ErrNoGitHubLink", err)
	}

	superseded, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA})
	if err != nil || superseded != 0 {
		t.Fatalf("LinkGitHub = %d, %v; want it written and nothing superseded", superseded, err)
	}

	link, err := a.GitHubLink(t.Context(), accessIssuer, "s-1")
	if err != nil || link.GitHubID != 1001 || link.GitHubLogin != "octocat" || link.LinkedSession != sessionA ||
		!link.LinkedAt.Equal(now) {
		t.Fatalf("GitHubLink = %+v, %v", link, err)
	}
	if s := sessionRow(t, a, sessionA); s.LinkedID != 1001 || s.LinkedLogin != "octocat" || !s.StandsAt(now) {
		t.Errorf("the session that proved the link = %+v; want it standing and carrying 1001", s)
	}

	got, found, err := a.CreateLinkedEdgeSession(t.Context(), issuerSessionFor(sessionB, accessIssuer, "s-1", now))
	if err != nil || !found || got.GitHubID != 1001 {
		t.Fatalf("CreateLinkedEdgeSession = %+v, %v, %v; want the link found", got, found, err)
	}
	if s := sessionRow(t, a, sessionB); s.LinkedID != 1001 || s.LinkedLogin != "octocat" {
		t.Errorf("a later session = %+v; want it carrying 1001", s)
	}

	_, found, err = a.CreateLinkedEdgeSession(t.Context(), issuerSessionFor(sessionC, accessIssuer, "s-2", now))
	if err != nil || found {
		t.Fatalf("CreateLinkedEdgeSession of a subject with no link = %v, %v; want it written unlinked", found, err)
	}
	if s := sessionRow(t, a, sessionC); s.LinkedID != 0 || s.LinkedLogin != "" {
		t.Errorf("an unlinked subject's session = %+v; want no link", s)
	}

	links, err := a.GitHubLinks(t.Context(), 10)
	if err != nil || len(links) != 1 || links[0].Subject != "s-1" || links[0].Issuer != accessIssuer {
		t.Errorf("GitHubLinks = %+v, %v; want the one", links, err)
	}
}

// A LINK IS NEVER WRITTEN FROM A SESSION THAT CANNOT PROVE IT: one that ended
// while GitHub was being asked, expired, is another subject's, or a GitHub
// person's. Nothing is written, the link included.
func TestALinkFromASessionThatCannotProveItWritesNothing(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	ended := issuerSessionFor(sessionA, accessIssuer, "s-1", now)
	expired := issuerSessionFor(sessionB, accessIssuer, "s-1", now.Add(-2*time.Hour))
	another := issuerSessionFor(sessionC, accessIssuer, "s-2", now)
	github := issuerSessionFor(sessionD, accessIssuer, "s-1", now)
	github.Kind = EdgeSessionGitHub

	for _, s := range []NewEdgeSession{ended, expired, another, github} {
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatalf("CreateEdgeSession %s: %v", s.ID, err)
		}
	}
	if ok, err := a.EndEdgeSession(t.Context(), sessionA, EdgeRevoked, "root"); err != nil || !ok {
		t.Fatalf("EndEdgeSession = %v, %v", ok, err)
	}

	for name, id := range map[string]string{"ended": sessionA, "expired": sessionB, "another subject's": sessionC,
		"a GitHub person's": sessionD, "never handed out": sessionE} {
		_, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
			GitHubLogin: "octocat", SessionID: id})
		if !errors.Is(err, ErrEdgeSessionNotFound) {
			t.Errorf("a link from a session %s = %v; want ErrEdgeSessionNotFound", name, err)
		}
	}

	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); !errors.Is(err, ErrNoGitHubLink) {
		t.Errorf("GitHubLink after every refusal = %v; want no link written", err)
	}
	if s := sessionRow(t, a, sessionD); s.LinkedID != 0 {
		t.Errorf("a GitHub person's session = %+v; want no link on it", s)
	}
}

// ONE GITHUB PERSON IS ONE IDENTITY AT AN ISSUER: a second subject of the issuer
// linking an account the first linked is refused and writes nothing, while a
// subject of another issuer may.
func TestAGitHubAccountIsLinkedToOneIdentityPerIssuer(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	const otherIssuer = "https://idp.example.com"

	for _, s := range []NewEdgeSession{issuerSessionFor(sessionA, accessIssuer, "s-1", now),
		issuerSessionFor(sessionB, accessIssuer, "s-2", now), issuerSessionFor(sessionC, otherIssuer, "s-1", now)} {
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatalf("CreateEdgeSession %s: %v", s.ID, err)
		}
	}

	link := func(issuer, subject, session string) error {
		_, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: issuer, Subject: subject, GitHubID: 1001,
			GitHubLogin: "octocat", SessionID: session})

		return err
	}

	if err := link(accessIssuer, "s-1", sessionA); err != nil {
		t.Fatalf("the first link: %v", err)
	}
	if err := link(accessIssuer, "s-2", sessionB); !errors.Is(err, ErrGitHubLinkedElsewhere) {
		t.Fatalf("a second subject linking the same account = %v; want ErrGitHubLinkedElsewhere", err)
	}
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-2"); !errors.Is(err, ErrNoGitHubLink) {
		t.Errorf("the refused subject's link = %v; want none written", err)
	}
	if s := sessionRow(t, a, sessionB); s.LinkedID != 0 {
		t.Errorf("the refused subject's session = %+v; want no link on it", s)
	}
	if err := link(accessIssuer, "s-1", sessionA); err != nil {
		t.Errorf("the same subject linking the same account again: %v", err)
	}
	if err := link(otherIssuer, "s-1", sessionC); err != nil {
		t.Errorf("a subject of another issuer linking the account: %v", err)
	}
}

// A NEW LINK ENDS EVERY OTHER SESSION THAT DOES NOT CARRY IT: one made with the
// old account, or with none, would go on as somebody the subject no longer is.
// Another subject's sessions are left alone.
func TestANewLinkEndsTheSessionsNotCarryingIt(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for _, s := range []NewEdgeSession{issuerSessionFor(sessionA, accessIssuer, "s-1", now),
		issuerSessionFor(sessionC, accessIssuer, "s-1", now), issuerSessionFor(sessionE, accessIssuer, "s-2", now)} {
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatalf("CreateEdgeSession %s: %v", s.ID, err)
		}
	}

	superseded, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA})
	if err != nil || superseded != 1 {
		t.Fatalf("the first link = %d, %v; want the subject's unlinked session ended", superseded, err)
	}
	if s := sessionRow(t, a, sessionC); s.StandsAt(now) || s.EndedReason != EdgeSuperseded {
		t.Errorf("the subject's session made with no link = %+v; want it superseded", s)
	}

	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), issuerSessionFor(sessionB, accessIssuer, "s-1", now)); err != nil {
		t.Fatalf("CreateLinkedEdgeSession: %v", err)
	}

	now = now.Add(time.Minute)
	superseded, err = a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 2002,
		GitHubLogin: "hubot", SessionID: sessionA})
	if err != nil || superseded != 1 {
		t.Fatalf("a relink = %d, %v; want the session carrying the old account ended", superseded, err)
	}
	if s := sessionRow(t, a, sessionB); s.StandsAt(now) || s.EndedReason != EdgeSuperseded {
		t.Errorf("the session carrying the old account = %+v; want it superseded", s)
	}
	if s := sessionRow(t, a, sessionA); !s.StandsAt(now) || s.LinkedID != 2002 || s.LinkedLogin != "hubot" {
		t.Errorf("the session that relinked = %+v; want it standing with the new account", s)
	}
	if s := sessionRow(t, a, sessionE); !s.StandsAt(now) {
		t.Errorf("another subject's session = %+v; want it left standing", s)
	}
}

// UNLINKING REMOVES THE LINK AND ENDS EVERY SESSION OF THE SUBJECT IN ONE STEP,
// and a subject with no link is left alone.
func TestUnlinkingEndsEverySessionOfTheSubject(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for _, s := range []NewEdgeSession{issuerSessionFor(sessionA, accessIssuer, "s-1", now),
		issuerSessionFor(sessionE, accessIssuer, "s-2", now)} {
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatalf("CreateEdgeSession %s: %v", s.ID, err)
		}
	}
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA}); err != nil {
		t.Fatalf("LinkGitHub: %v", err)
	}
	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), issuerSessionFor(sessionB, accessIssuer, "s-1", now)); err != nil {
		t.Fatalf("CreateLinkedEdgeSession: %v", err)
	}

	now = now.Add(time.Minute)
	removed, ended, err := a.UnlinkGitHub(t.Context(), accessIssuer, "s-1", "root")
	if err != nil || !removed || ended != 2 {
		t.Fatalf("UnlinkGitHub = %v, %d, %v; want the link removed and both sessions ended", removed, ended, err)
	}
	for _, id := range []string{sessionA, sessionB} {
		if s := sessionRow(t, a, id); s.StandsAt(now) || s.EndedReason != EdgeUnlinked {
			t.Errorf("session %s after the unlink = %+v; want it ended as unlinked", id, s)
		}
	}
	if s := sessionRow(t, a, sessionE); !s.StandsAt(now) {
		t.Errorf("another subject's session = %+v; want it left standing", s)
	}
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); !errors.Is(err, ErrNoGitHubLink) {
		t.Errorf("GitHubLink after the unlink = %v; want none", err)
	}

	if removed, ended, err := a.UnlinkGitHub(t.Context(), accessIssuer, "s-2", "root"); err != nil || removed ||
		ended != 0 {
		t.Errorf("unlinking a subject with no link = %v, %d, %v; want nothing done", removed, ended, err)
	}
	if s := sessionRow(t, a, sessionE); !s.StandsAt(now) {
		t.Errorf("the subject with no link = %+v; want its session left standing", s)
	}
}

// A LINK A SESSION COULD NOT CARRY IS REFUSED BEFORE IT IS WRITTEN: a GitHub
// person's session, an id without its login, a negative id, and a link given to
// a session that reads its own from the ledger.
func TestALinkASessionCouldNotCarryIsRefused(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	githubLinked := sessionFor(sessionA, "octocat", now)
	githubLinked.LinkedID, githubLinked.LinkedLogin = 2002, "hubot"
	noLogin := issuerSessionFor(sessionB, accessIssuer, "s-1", now)
	noLogin.LinkedID = 1001
	negative := issuerSessionFor(sessionC, accessIssuer, "s-1", now)
	negative.LinkedID, negative.LinkedLogin = -1, "octocat"

	for name, s := range map[string]NewEdgeSession{"a GitHub person's": githubLinked, "an id without a login": noLogin,
		"a negative id": negative} {
		if err := a.CreateEdgeSession(t.Context(), s); err == nil {
			t.Errorf("%s link was written", name)
		}
	}

	given := issuerSessionFor(sessionD, accessIssuer, "s-1", now)
	given.LinkedID, given.LinkedLogin = 1001, "octocat"
	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), given); err == nil {
		t.Error("a linked session given its link was written")
	}
	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), sessionFor(sessionE, "octocat", now)); err == nil {
		t.Error("a GitHub person's session was written as one that carries a link")
	}

	if standing, err := a.EdgeSessions(t.Context(), now, 10); err != nil || len(standing) != 0 {
		t.Errorf("sessions after every refusal = %+v, %v; want none written", standing, err)
	}
}
