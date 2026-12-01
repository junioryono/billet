package alloc

import (
	"errors"
	"fmt"
	"strings"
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

	links, err := a.GitHubLinks(t.Context(), "", "", 10)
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

	writtenAt(t, a, &now, expired)
	for _, s := range []NewEdgeSession{ended, another, github} {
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

// ONLY THE LEDGER PUTS A LINK ON A SESSION: the ordinary writer carries none,
// even for a subject that linked one, and a GitHub person's session neither
// carries a link nor is made from a proxy's assertion. A session made from one
// says so on its row.
func TestOnlyTheLedgerPutsALinkOnASession(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(sessionA, accessIssuer, "s-1", now)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA}); err != nil {
		t.Fatalf("LinkGitHub: %v", err)
	}

	plain := issuerSessionFor(sessionB, accessIssuer, "s-1", now)
	plain.ByAssertion = true
	if err := a.CreateEdgeSession(t.Context(), plain); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}
	if s := sessionRow(t, a, sessionB); s.LinkedID != 0 || s.LinkedLogin != "" || !s.ByAssertion {
		t.Errorf("a session the ordinary writer made for a linked subject = %+v; want no link, made by assertion", s)
	}
	if s := sessionRow(t, a, sessionA); s.ByAssertion {
		t.Errorf("a session made without an assertion = %+v; want it to say so", s)
	}

	github := sessionFor(sessionC, "octocat", now)
	github.ByAssertion = true
	if err := a.CreateEdgeSession(t.Context(), github); err == nil {
		t.Error("a GitHub person's session made from a proxy's assertion was written")
	}
	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), sessionFor(sessionD, "octocat", now)); err == nil {
		t.Error("a GitHub person's session was written as one that carries a link")
	}
	if standing, err := a.EdgeSessions(t.Context(), now, 10); err != nil || len(standing) != 2 {
		t.Errorf("sessions after the refusals = %d, %v; want the two issuer's sessions alone", len(standing), err)
	}
}

// A SESSION THAT ALREADY EXPIRED IS NOT ONE A RELINK OR AN UNLINK ENDS: it is
// neither stamped nor counted.
func TestAnExpiredSessionIsNeitherEndedNorCounted(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	// WRITTEN WHILE IT STOOD, two hours ago, and expired since.
	expired := issuerSessionFor(sessionC, accessIssuer, "s-1", now.Add(-2*time.Hour))
	writtenAt(t, a, &now, expired)
	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(sessionA, accessIssuer, "s-1", now)); err != nil {
		t.Fatalf("CreateEdgeSession %s: %v", sessionA, err)
	}

	superseded, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA})
	if err != nil || superseded != 0 {
		t.Fatalf("a link beside an expired session = %d, %v; want nothing superseded", superseded, err)
	}

	removed, ended, err := a.UnlinkGitHub(t.Context(), accessIssuer, "s-1", "root")
	if err != nil || !removed || ended != 1 {
		t.Fatalf("UnlinkGitHub = %v, %d, %v; want the one standing session ended", removed, ended, err)
	}
	if s := sessionRow(t, a, sessionC); !s.EndedAt.IsZero() {
		t.Errorf("the expired session = %+v; want it left as it was", s)
	}
}

// THE SAME ACCOUNT RE-PROVED UNDER A NEW LOGIN renames it on every standing
// session carrying its id, and supersedes none of them: GitHub keeps an id across
// a rename, and no session goes on naming the person by a login they gave up.
func TestARelinkUnderANewLoginRenamesTheSessionsCarryingIt(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(sessionA, accessIssuer, "s-1", now)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA}); err != nil {
		t.Fatalf("LinkGitHub: %v", err)
	}
	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), issuerSessionFor(sessionB, accessIssuer, "s-1", now)); err != nil {
		t.Fatalf("CreateLinkedEdgeSession: %v", err)
	}

	superseded, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "mona", SessionID: sessionA})
	if err != nil || superseded != 0 {
		t.Fatalf("a relink of the same account = %d, %v; want nothing superseded", superseded, err)
	}
	// Each row's link version moves with the rename: A's from its link and its
	// relink, B's, which carried the link from its start, from the rename alone.
	for id, version := range map[string]int64{sessionA: 2, sessionB: 1} {
		if s := sessionRow(t, a, id); !s.StandsAt(now) || s.LinkedID != 1001 || s.LinkedLogin != "mona" ||
			s.LinkVersion != version {
			t.Errorf("session %s after the rename = %+v; want it standing, carrying 1001 as mona at version %d", id, s,
				version)
		}
	}
}

// A PROXY'S SESSIONS OF ONE PERSON ARE BOUNDED: such a sign-in costs a request,
// so past MaxAssertionSessions standing the next is refused; another person's,
// another kind of sign-in, and a slot an ended session gave back are not.
func TestAProxysSessionsOfOnePersonAreBounded(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	byProxy := func(n int, subject string) NewEdgeSession {
		s := issuerSessionFor(fmt.Sprintf("%032x", n), accessIssuer, subject, now)
		s.ByAssertion = true

		return s
	}

	for n := range MaxAssertionSessions {
		if err := a.CreateEdgeSession(t.Context(), byProxy(n+1, "s-1")); err != nil {
			t.Fatalf("session %d: %v", n+1, err)
		}
	}
	if err := a.CreateEdgeSession(t.Context(), byProxy(100, "s-1")); !errors.Is(err, ErrTooManyEdgeSessions) {
		t.Fatalf("one past the bound = %v; want ErrTooManyEdgeSessions", err)
	}
	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), byProxy(101, "s-1")); !errors.Is(err,
		ErrTooManyEdgeSessions) {
		t.Errorf("one past the bound through the linked writer = %v; want ErrTooManyEdgeSessions", err)
	}

	if err := a.CreateEdgeSession(t.Context(), byProxy(102, "s-2")); err != nil {
		t.Errorf("another person's: %v", err)
	}
	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(fmt.Sprintf("%032x", 103), accessIssuer, "s-1",
		now)); err != nil {
		t.Errorf("a sign-in of another kind: %v", err)
	}
	if ok, err := a.EndEdgeSession(t.Context(), fmt.Sprintf("%032x", 1), EdgeSignedOut, "s-1"); err != nil || !ok {
		t.Fatalf("EndEdgeSession = %v, %v", ok, err)
	}
	if err := a.CreateEdgeSession(t.Context(), byProxy(104, "s-1")); err != nil {
		t.Errorf("after one ended: %v", err)
	}
}

// A PROXY'S SIGN-INS OF ONE PERSON ARE BOUNDED IN TIME TOO: each row is kept past
// its end, so sessions made and ended at once still count, up to
// MaxAssertionSessionsPerHour in the hour, and an hour on they no longer do.
func TestAProxysSignInsOfOnePersonAreBoundedInTime(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	made := 0
	next := func() error {
		made++
		s := issuerSessionFor(fmt.Sprintf("%032x", made), accessIssuer, "s-1", now)
		s.ByAssertion = true

		return a.CreateEdgeSession(t.Context(), s)
	}

	for range MaxAssertionSessionsPerHour {
		if err := next(); err != nil {
			t.Fatalf("sign-in %d: %v", made, err)
		}
		if ok, err := a.EndEdgeSession(t.Context(), fmt.Sprintf("%032x", made), EdgeSignedOut, "s-1"); err != nil ||
			!ok {
			t.Fatalf("sign-out %d = %v, %v", made, ok, err)
		}
	}
	if err := next(); !errors.Is(err, ErrTooManyEdgeSessions) {
		t.Fatalf("a sign-in past the hour's bound, with none standing = %v; want ErrTooManyEdgeSessions", err)
	}

	now = now.Add(time.Hour + time.Second)
	if err := next(); err != nil {
		t.Errorf("a sign-in an hour on: %v", err)
	}
}

// A LINK IS JUDGED AGAINST ITS REQUEST'S DEADLINE INSIDE THE WRITER: one whose
// proxy token expired by the time its transaction ran writes nothing, and one
// before writes the link and moves the session's link version.
func TestALinkPastItsRequestsDeadlineWritesNothing(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(sessionA, accessIssuer, "s-1", now)); err != nil {
		t.Fatal(err)
	}
	link := NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001, GitHubLogin: "octocat",
		SessionID: sessionA, NotAfter: now}
	if _, err := a.LinkGitHub(t.Context(), link); !errors.Is(err, ErrLinkTooLate) {
		t.Fatalf("a link at its deadline = %v; want ErrLinkTooLate", err)
	}
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); !errors.Is(err, ErrNoGitHubLink) {
		t.Fatalf("after a link too late, the link = %v; want none", err)
	}
	if s := sessionRow(t, a, sessionA); s.LinkedID != 0 || s.LinkVersion != 0 {
		t.Fatalf("the session after a link too late = %+v; want it untouched", s)
	}

	link.NotAfter = now.Add(time.Second)
	if _, err := a.LinkGitHub(t.Context(), link); err != nil {
		t.Fatalf("a link before its deadline: %v", err)
	}
	if s := sessionRow(t, a, sessionA); s.LinkedID != 1001 || s.LinkVersion != 1 {
		t.Errorf("the session after the link = %+v; want it carrying 1001 at version 1", s)
	}
}

// A PERSON'S OWN UNLINK NEEDS THEIR SESSION STANDING when it runs: one that was
// revoked, or is another subject's, removes nothing; the operator's needs none.
func TestAPersonsUnlinkNeedsTheirSessionStanding(t *testing.T) {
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
	if ok, err := a.EndEdgeSession(t.Context(), sessionB, EdgeRevoked, "root"); err != nil || !ok {
		t.Fatalf("EndEdgeSession = %v, %v", ok, err)
	}

	for name, id := range map[string]string{"a revoked session": sessionB, "another subject's": sessionE,
		"no session at all": "not-an-id"} {
		if removed, _, err := a.UnlinkGitHubFrom(t.Context(), accessIssuer, "s-1", id, time.Time{}, 1001); !errors.Is(err,
			ErrEdgeSessionNotFound) || removed {
			t.Errorf("an unlink from %s = %v, %v; want ErrEdgeSessionNotFound and nothing removed", name, removed, err)
		}
	}
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); err != nil {
		t.Fatalf("the link after the refused unlinks = %v; want it kept", err)
	}

	removed, ended, err := a.UnlinkGitHubFrom(t.Context(), accessIssuer, "s-1", sessionA, time.Time{}, 1001)
	if err != nil || !removed || ended != 1 {
		t.Errorf("an unlink from the person's standing session = %v, %d, %v; want it removed and that session ended",
			removed, ended, err)
	}
}

// A DEADLINE THAT PASSES WHILE THE LINK'S WRITES RUN rolls them back: the link is
// judged again before its commit, against the clock then, not only on entry.
func TestALinkWhoseDeadlinePassesMidTransactionIsRolledBack(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(sessionA, accessIssuer, "s-1", now)); err != nil {
		t.Fatal(err)
	}

	asked := 0
	a.now = func() time.Time {
		asked++
		if asked == 1 {
			return now
		}

		return now.Add(time.Hour)
	}
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA, NotAfter: now.Add(time.Minute)}); !errors.Is(err,
		ErrLinkTooLate) {
		t.Fatalf("a link whose deadline passed mid-transaction = %v; want ErrLinkTooLate", err)
	}
	if asked < 2 {
		t.Fatalf("the clock was read %d times; the deadline was never judged again", asked)
	}

	a.now = func() time.Time { return now }
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); !errors.Is(err, ErrNoGitHubLink) {
		t.Errorf("after the rolled-back link, the link = %v; want none", err)
	}
	if s := sessionRow(t, a, sessionA); s.LinkedID != 0 || s.LinkVersion != 0 {
		t.Errorf("the session after the rolled-back link = %+v; want it untouched", s)
	}
}

// A LATE LINK LEARNS NOTHING: one whose deadline passed before it reached the
// writer is refused as too late even for an account another identity holds, so
// a request no longer vouched for cannot ask who has linked what.
func TestALateLinkLearnsNothing(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for _, s := range []NewEdgeSession{issuerSessionFor(sessionA, accessIssuer, "s-1", now),
		issuerSessionFor(sessionB, accessIssuer, "s-2", now)} {
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA}); err != nil {
		t.Fatalf("LinkGitHub: %v", err)
	}

	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-2", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionB, NotAfter: now}); !errors.Is(err, ErrLinkTooLate) {
		t.Errorf("a late link of an account another identity holds = %v; want ErrLinkTooLate", err)
	}

	// A SESSION THAT NO LONGER STANDS learns nothing either: revoked, or expired,
	// it is refused as no session, never told who holds the account.
	if ok, err := a.EndEdgeSession(t.Context(), sessionB, EdgeRevoked, "root"); err != nil || !ok {
		t.Fatalf("EndEdgeSession = %v, %v", ok, err)
	}
	writtenAt(t, a, &now, issuerSessionFor(sessionC, accessIssuer, "s-3", now.Add(-2*time.Hour)))
	for id, subject := range map[string]string{sessionB: "s-2", sessionC: "s-3"} {
		if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: subject, GitHubID: 1001,
			GitHubLogin: "octocat", SessionID: id}); !errors.Is(err, ErrEdgeSessionNotFound) {
			t.Errorf("a link from %s, which no longer stands, of an account another identity holds = %v; want "+
				"ErrEdgeSessionNotFound", subject, err)
		}
	}
}

// A SESSION THAT EXPIRES WHILE ITS LINK IS WRITTEN writes nothing: the session is
// judged again, last, as the deadline is, though its proxy token still holds.
func TestALinkWhoseSessionExpiresMidTransactionIsRolledBack(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	s := issuerSessionFor(sessionA, accessIssuer, "s-1", now)
	s.ExpiresAt = now.Add(time.Minute)
	if err := a.CreateEdgeSession(t.Context(), s); err != nil {
		t.Fatal(err)
	}

	asked := 0
	a.now = func() time.Time {
		asked++
		if asked == 1 {
			return now
		}

		return now.Add(2 * time.Minute)
	}
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA, NotAfter: now.Add(time.Hour)}); !errors.Is(err,
		ErrEdgeSessionNotFound) {
		t.Fatalf("a link whose session expired mid-transaction = %v; want ErrEdgeSessionNotFound", err)
	}

	a.now = func() time.Time { return now }
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); !errors.Is(err, ErrNoGitHubLink) {
		t.Errorf("after the rolled-back link, the link = %v; want none", err)
	}
}

// EVERY ANSWER TO A BROWSER IS JUDGED AGAINST ITS DEADLINE LAST: a conflict, an
// unlink that found nothing, and an unlink that removed something are each too
// late once the request's deadline passed while the transaction ran, and the
// removal is rolled back with the sessions it ended.
func TestEveryBrowserAnswerIsJudgedLast(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for _, s := range []NewEdgeSession{issuerSessionFor(sessionA, accessIssuer, "s-1", now),
		issuerSessionFor(sessionB, accessIssuer, "s-2", now)} {
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA}); err != nil {
		t.Fatalf("LinkGitHub: %v", err)
	}

	lapsing := func() {
		asked := 0
		a.now = func() time.Time {
			asked++
			if asked == 1 {
				return now
			}

			return now.Add(time.Hour)
		}
	}
	deadline := now.Add(time.Minute)

	lapsing()
	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-2", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionB, NotAfter: deadline}); !errors.Is(err, ErrLinkTooLate) {
		t.Errorf("a conflict found after the deadline passed = %v; want ErrLinkTooLate", err)
	}

	lapsing()
	if _, _, err := a.UnlinkGitHubFrom(t.Context(), accessIssuer, "s-2", sessionB, deadline, 1001); !errors.Is(err,
		ErrLinkTooLate) {
		t.Errorf("an unlink that found nothing after the deadline passed = %v; want ErrLinkTooLate", err)
	}

	lapsing()
	if _, _, err := a.UnlinkGitHubFrom(t.Context(), accessIssuer, "s-1", sessionA, deadline, 1001); !errors.Is(err,
		ErrLinkTooLate) {
		t.Errorf("an unlink that removed the link after the deadline passed = %v; want ErrLinkTooLate", err)
	}

	a.now = func() time.Time { return now }
	if _, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); err != nil {
		t.Errorf("after the late unlink was rolled back, the link = %v; want it kept", err)
	}
	if s := sessionRow(t, a, sessionA); !s.StandsAt(now) {
		t.Error("the late unlink's end of the session was not rolled back")
	}
}

// A SESSION THE WRITER REACHES ONCE IT WOULD HAVE EXPIRED IS NOT WRITTEN, by
// either writer, and spends nothing.
func TestASessionExpiredByTheTimeItIsWrittenIsNot(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	s := issuerSessionFor(sessionA, accessIssuer, "s-1", now)
	s.ExpiresAt = now.Add(time.Minute)
	now = now.Add(2 * time.Minute)
	if err := a.CreateEdgeSession(t.Context(), s); !errors.Is(err, ErrEdgeSessionExpired) {
		t.Errorf("CreateEdgeSession of a session already expired = %v; want ErrEdgeSessionExpired", err)
	}
	if _, _, err := a.CreateLinkedEdgeSession(t.Context(), s); !errors.Is(err, ErrEdgeSessionExpired) {
		t.Errorf("CreateLinkedEdgeSession of a session already expired = %v; want ErrEdgeSessionExpired", err)
	}
	if _, err := a.EdgeSession(t.Context(), hashOf("token-"+sessionA)); !errors.Is(err, ErrEdgeSessionNotFound) {
		t.Errorf("the session expired before its write = %v; want none written", err)
	}
}

// writtenAt writes s with the allocator's clock at s.CreatedAt, as it was written
// then, and puts the clock back.
func writtenAt(t *testing.T, a *Allocator, now *time.Time, s NewEdgeSession) {
	t.Helper()

	saved := *now
	*now = s.CreatedAt
	defer func() { *now = saved }()
	if err := a.CreateEdgeSession(t.Context(), s); err != nil {
		t.Fatalf("CreateEdgeSession %s: %v", s.ID, err)
	}
}

// A SESSION WHOSE ISSUER OR SUBJECT HOLDS A NUL IS NOT WRITTEN: PostgreSQL cannot
// store one, and no command line carries one to unlink it.
func TestASessionWithANulIsNotWritten(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for name, edit := range map[string]func(*NewEdgeSession){
		"subject": func(s *NewEdgeSession) { s.Subject = "u-1\x00u-2" },
		"issuer":  func(s *NewEdgeSession) { s.Issuer = accessIssuer + "\x00" },
	} {
		s := issuerSessionFor(sessionA, accessIssuer, "u-1", now)
		edit(&s)
		if err := a.CreateEdgeSession(t.Context(), s); err == nil || !strings.Contains(err.Error(), "NUL") {
			t.Errorf("a session whose %s holds a NUL = %v; want it refused", name, err)
		}
	}
}

// A PROXY'S SESSIONS ARE COUNTED AT THE WRITER'S TIME: a session that expired
// while the request waited for the writer frees its slot for it.
func TestTheBoundsAreCountedWhenTheWriterRuns(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for n := range MaxAssertionSessions {
		s := issuerSessionFor(fmt.Sprintf("%032x", n+1), accessIssuer, "s-1", now)
		s.ByAssertion = true
		s.ExpiresAt = now.Add(time.Minute)
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatalf("session %d: %v", n+1, err)
		}
	}

	// THE REQUEST WAS STAMPED BEFORE THE OTHERS EXPIRED; THE WRITER RUNS AFTER.
	late := issuerSessionFor(fmt.Sprintf("%032x", 100), accessIssuer, "s-1", now)
	late.ByAssertion = true
	now = now.Add(2 * time.Minute)
	if err := a.CreateEdgeSession(t.Context(), late); err != nil {
		t.Errorf("a session whose request was stamped while the bound was full, written after it emptied: %v", err)
	}
}

// NO LINK IS WRITTEN FOR A SUBJECT HOLDING A NUL: it would outlive its session
// for an identity no sign-in makes again and no command line can name.
func TestNoLinkIsWrittenForASubjectHoldingANul(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "u-1\x00", GitHubID: 1001,
		GitHubLogin: "octocat", SessionID: sessionA}); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Errorf("a link for a subject holding a NUL = %v; want it refused", err)
	}
}

// THE HOUR IS COUNTED BY WHEN EACH SESSION WAS WRITTEN: a request stamped before
// it waited for the writer is counted from when the writer took it, so the bound
// holds over any hour of admissions.
func TestTheHourIsCountedFromEachAdmission(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	requested := now
	now = now.Add(2 * time.Minute) // the writer took each two minutes after its request
	for n := range MaxAssertionSessionsPerHour {
		s := issuerSessionFor(fmt.Sprintf("%032x", n+1), accessIssuer, "s-1", requested)
		s.ByAssertion = true
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatalf("session %d: %v", n+1, err)
		}
		if ok, err := a.EndEdgeSession(t.Context(), s.ID, EdgeSignedOut, "s-1"); err != nil || !ok {
			t.Fatalf("sign-out %d = %v, %v", n+1, ok, err)
		}
	}

	// FIFTY-NINE MINUTES AFTER THE ADMISSIONS, sixty-one after the requests.
	now = now.Add(59 * time.Minute)
	next := issuerSessionFor(fmt.Sprintf("%032x", 500), accessIssuer, "s-1", now)
	next.ByAssertion = true
	if err := a.CreateEdgeSession(t.Context(), next); !errors.Is(err, ErrTooManyEdgeSessions) {
		t.Errorf("a sign-in fifty-nine minutes after the hour's admissions = %v; want ErrTooManyEdgeSessions", err)
	}
}

// A PERSON'S UNLINK OF AN ACCOUNT NO LONGER LINKED removes nothing: a page shown
// before a relink cannot remove the newer link, nor end a session.
func TestAnUnlinkOfAnAccountNoLongerLinkedRemovesNothing(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeSession(t.Context(), issuerSessionFor(sessionA, accessIssuer, "s-1", now)); err != nil {
		t.Fatal(err)
	}
	for _, account := range []struct {
		id    int64
		login string
	}{{1001, "octocat"}, {2002, "hubot"}} {
		if _, err := a.LinkGitHub(t.Context(), NewGitHubLink{Issuer: accessIssuer, Subject: "s-1", GitHubID: account.id,
			GitHubLogin: account.login, SessionID: sessionA}); err != nil {
			t.Fatalf("LinkGitHub %s: %v", account.login, err)
		}
	}

	if removed, _, err := a.UnlinkGitHubFrom(t.Context(), accessIssuer, "s-1", sessionA, time.Time{},
		1001); !errors.Is(err, ErrGitHubLinkChanged) || removed {
		t.Errorf("an unlink of the account linked before = %v, %v; want ErrGitHubLinkChanged, nothing removed",
			removed, err)
	}
	if l, err := a.GitHubLink(t.Context(), accessIssuer, "s-1"); err != nil || l.GitHubID != 2002 {
		t.Errorf("the link after = %+v, %v; want hubot's kept", l, err)
	}
	if s := sessionRow(t, a, sessionA); !s.StandsAt(now) {
		t.Error("an unlink of an account no longer linked ended the session")
	}

	// A LATE REQUEST IS TOLD IT IS LATE, never which account is linked now: the
	// mismatch is answered only to a request still vouched for.
	asked := 0
	a.now = func() time.Time {
		asked++
		if asked == 1 {
			return now
		}

		return now.Add(time.Hour)
	}
	if _, _, err := a.UnlinkGitHubFrom(t.Context(), accessIssuer, "s-1", sessionA, now.Add(time.Minute),
		1001); !errors.Is(err, ErrLinkTooLate) {
		t.Errorf("a late unlink of an account no longer linked = %v; want ErrLinkTooLate", err)
	}
}
