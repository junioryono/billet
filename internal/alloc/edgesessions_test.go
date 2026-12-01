package alloc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

// hashOf is the SHA-256 a session keeps of one of its tokens.
func hashOf(token string) string {
	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:])
}

// sessionFor is a session for subject, created at now and lasting an hour, whose
// token is "token-"+id.
func sessionFor(id, subject string, now time.Time) NewEdgeSession {
	return NewEdgeSession{ID: id, TokenHash: hashOf("token-" + id), CSRFHash: hashOf("csrf-" + id),
		Kind: EdgeSessionGitHub, Issuer: "github", Subject: subject, SubjectID: "1001", DisplayName: subject,
		CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
}

const (
	sessionA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sessionB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	sessionC = "cccccccccccccccccccccccccccccccc"
)

// A SESSION IS READ BY ITS TOKEN'S HASH, STANDS UNTIL IT ENDS OR EXPIRES, AND
// ENDS ONCE: a second end keeps the first reason and says it ended nothing.
func TestASessionEndsOnceAndStaysEnded(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.CreateEdgeSession(t.Context(), sessionFor(sessionA, "octocat", now)); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}

	s, err := a.EdgeSession(t.Context(), hashOf("token-"+sessionA))
	if err != nil {
		t.Fatalf("EdgeSession: %v", err)
	}
	if s.ID != sessionA || s.Subject != "octocat" || s.Kind != EdgeSessionGitHub || s.CSRFHash != hashOf("csrf-"+sessionA) ||
		!s.CreatedAt.Equal(now) || !s.ExpiresAt.Equal(now.Add(time.Hour)) || !s.EndedAt.IsZero() {
		t.Fatalf("session = %+v", s)
	}
	if !s.StandsAt(now.Add(59*time.Minute)) || s.StandsAt(now.Add(time.Hour)) {
		t.Errorf("a session stands until its expiry and not at it")
	}

	now = now.Add(time.Minute)
	if ended, err := a.EndEdgeSession(t.Context(), sessionA, EdgeSignedOut, "octocat"); err != nil || !ended {
		t.Fatalf("EndEdgeSession = %v, %v; want it ended", ended, err)
	}
	now = now.Add(time.Minute)
	if ended, err := a.EndEdgeSession(t.Context(), sessionA, EdgeRevoked, "root"); err != nil || ended {
		t.Fatalf("a second end = %v, %v; want nothing ended", ended, err)
	}

	s, err = a.EdgeSession(t.Context(), hashOf("token-"+sessionA))
	if err != nil {
		t.Fatalf("EdgeSession after its end: %v", err)
	}
	if s.EndedReason != EdgeSignedOut || !s.EndedAt.Equal(now.Add(-time.Minute)) || s.StandsAt(now) {
		t.Errorf("an ended session = %+v; want signed out a minute ago and not standing", s)
	}
}

// A TOKEN NO SESSION WAS HANDED OUT FOR IS NOBODY, and a malformed one is refused
// before the ledger is asked.
func TestATokenWithNoSessionIsNobody(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for _, hash := range []string{hashOf("never handed out"), "not a hash", strings.ToUpper(hashOf("x"))} {
		if _, err := a.EdgeSession(t.Context(), hash); !errors.Is(err, ErrEdgeSessionNotFound) {
			t.Errorf("EdgeSession(%q) = %v; want ErrEdgeSessionNotFound", hash, err)
		}
	}
}

// A SUBJECT'S SESSIONS END TOGETHER, AND EVERYONE'S DO, and the watch sees each
// end once, oldest first.
func TestSessionsEndBySubjectOrAllAndTheWatchSeesThem(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	start := now
	a := quarantineFleet(t, &now)

	for id, subject := range map[string]string{sessionA: "octocat", sessionB: "octocat", sessionC: "hubot"} {
		if err := a.CreateEdgeSession(t.Context(), sessionFor(id, subject, now)); err != nil {
			t.Fatalf("CreateEdgeSession %s: %v", id, err)
		}
	}

	standing, err := a.EdgeSessions(t.Context(), now, 10)
	if err != nil || len(standing) != 3 {
		t.Fatalf("EdgeSessions = %d, %v; want 3", len(standing), err)
	}

	now = now.Add(time.Minute)
	if n, err := a.EndEdgeSessionsOf(t.Context(), "github", "octocat", EdgeRevoked, "root"); err != nil || n != 2 {
		t.Fatalf("EndEdgeSessionsOf = %d, %v; want 2", n, err)
	}
	now = now.Add(time.Minute)
	if n, err := a.EndAllEdgeSessions(t.Context(), EdgeRevoked, "root"); err != nil || n != 1 {
		t.Fatalf("EndAllEdgeSessions = %d, %v; want the 1 still standing", n, err)
	}

	if standing, err := a.EdgeSessions(t.Context(), now, 10); err != nil || len(standing) != 0 {
		t.Errorf("EdgeSessions after every end = %d, %v; want none", len(standing), err)
	}

	ended, err := a.EdgeSessionsEndedSince(t.Context(), start, "", 10)
	if err != nil {
		t.Fatalf("EdgeSessionsEndedSince: %v", err)
	}
	var ids []string
	for _, e := range ended {
		ids = append(ids, e.ID)
	}
	if strings.Join(ids, ",") != sessionA+","+sessionB+","+sessionC {
		t.Errorf("ended since the start = %v; want the two of octocat then hubot's", ids)
	}

	if later, err := a.EdgeSessionsEndedSince(t.Context(), now.Add(time.Second), "", 10); err != nil || len(later) != 0 {
		t.Errorf("ended since after the last end = %v, %v; want none", later, err)
	}
}

// RETENTION FORGETS WHAT EXPIRED OR ENDED BEFORE ITS BOUND, AND NOTHING STANDING.
func TestRetentionForgetsOnlyWhatIsOver(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	old := sessionFor(sessionA, "octocat", now.Add(-48*time.Hour))
	ended := sessionFor(sessionB, "octocat", now)
	ended.ExpiresAt = now.Add(48 * time.Hour)
	standing := sessionFor(sessionC, "hubot", now)
	writtenAt(t, a, &now, old)
	for _, s := range []NewEdgeSession{ended, standing} {
		if err := a.CreateEdgeSession(t.Context(), s); err != nil {
			t.Fatalf("CreateEdgeSession %s: %v", s.ID, err)
		}
	}
	if _, err := a.EndEdgeSession(t.Context(), sessionB, EdgeSignedOut, "octocat"); err != nil {
		t.Fatalf("EndEdgeSession: %v", err)
	}

	now = now.Add(2 * time.Hour)
	if n, err := a.ForgetEdgeSessionsBefore(t.Context(), now.Add(-time.Hour)); err != nil || n != 2 {
		t.Fatalf("ForgetEdgeSessionsBefore = %d, %v; want the expired one and the ended one", n, err)
	}
	for id, gone := range map[string]bool{sessionA: true, sessionB: true, sessionC: false} {
		_, err := a.EdgeSession(t.Context(), hashOf("token-"+id))
		if gone != errors.Is(err, ErrEdgeSessionNotFound) {
			t.Errorf("session %s after retention: %v; want gone %v", id, err, gone)
		}
	}
}

// A SESSION THAT IS NOT WHAT THE LEDGER KEEPS IS REFUSED BEFORE IT IS WRITTEN: a
// token rather than its hash, an id of the wrong shape, an unknown kind, no
// subject, or one that expires before it begins.
func TestASessionTheLedgerShouldNotKeepIsRefused(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	for name, edit := range map[string]func(*NewEdgeSession){
		"a token, not its hash": func(s *NewEdgeSession) { s.TokenHash = "token-" + sessionA },
		"a csrf token":          func(s *NewEdgeSession) { s.CSRFHash = "csrf" },
		"a short id":            func(s *NewEdgeSession) { s.ID = "abc" },
		"an unknown kind":       func(s *NewEdgeSession) { s.Kind = "saml" },
		"no subject":            func(s *NewEdgeSession) { s.Subject = "" },
		"no issuer":             func(s *NewEdgeSession) { s.Issuer = "" },
		"expired at birth":      func(s *NewEdgeSession) { s.ExpiresAt = s.CreatedAt },
	} {
		s := sessionFor(sessionA, "octocat", now)
		edit(&s)
		if err := a.CreateEdgeSession(t.Context(), s); err == nil {
			t.Errorf("%s: written", name)
		}
	}
	if _, err := a.EdgeSession(t.Context(), hashOf("token-"+sessionA)); !errors.Is(err, ErrEdgeSessionNotFound) {
		t.Errorf("a refused session was read back: %v", err)
	}
}

// SESSIONS ENDED IN ONE INSTANT ARE PAGED BY THEIR IDS: revoking everyone stamps
// every row with one time, and a watch reading two at a time must reach all of
// them rather than read the first two forever.
func TestSessionsEndedInOneInstantArePagedByID(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	start := now
	a := quarantineFleet(t, &now)

	ids := []string{sessionA, sessionB, sessionC, "dddddddddddddddddddddddddddddddd", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}
	for _, id := range ids {
		if err := a.CreateEdgeSession(t.Context(), sessionFor(id, "s-"+id, now)); err != nil {
			t.Fatalf("CreateEdgeSession %s: %v", id, err)
		}
	}
	now = now.Add(time.Minute)
	if n, err := a.EndAllEdgeSessions(t.Context(), EdgeRevoked, "root"); err != nil || n != int64(len(ids)) {
		t.Fatalf("EndAllEdgeSessions = %d, %v", n, err)
	}

	var seen []string
	since, after := start, ""
	for range 10 {
		page, err := a.EdgeSessionsEndedSince(t.Context(), since, after, 2)
		if err != nil {
			t.Fatalf("EdgeSessionsEndedSince: %v", err)
		}
		for _, e := range page {
			seen = append(seen, e.ID)
			since, after = e.EndedAt, e.ID
		}
		if len(page) < 2 {
			break
		}
	}
	if strings.Join(seen, ",") != strings.Join(ids, ",") {
		t.Errorf("paged %v; want every session once, in id order", seen)
	}
}

// A PREFIX IS LOOKED UP AMONG EVERY STANDING SESSION: one older session sharing
// it is seen, however many newer ones stand, and an ended or expired one is not.
func TestAPrefixIsLookedUpAmongEveryStandingSession(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	old := "abcd0000000000000000000000000001"
	if err := a.CreateEdgeSession(t.Context(), sessionFor(old, "octocat", now)); err != nil {
		t.Fatalf("CreateEdgeSession: %v", err)
	}
	now = now.Add(time.Minute)
	for _, id := range []string{"abcd0000000000000000000000000002", sessionB, sessionC} {
		if err := a.CreateEdgeSession(t.Context(), sessionFor(id, "hubot", now)); err != nil {
			t.Fatalf("CreateEdgeSession: %v", err)
		}
	}

	if got, err := a.EdgeSessionsWithPrefix(t.Context(), now, "abcd0000"); err != nil || len(got) != 2 {
		t.Errorf("a prefix two sessions share = %v, %v; want both", got, err)
	}
	if got, err := a.EdgeSessionsWithPrefix(t.Context(), now, "bbbb"); err != nil || len(got) != 1 || got[0] != sessionB {
		t.Errorf("a prefix one session has = %v, %v", got, err)
	}

	if ended, err := a.EndEdgeSession(t.Context(), old, EdgeRevoked, "root"); err != nil || !ended {
		t.Fatalf("EndEdgeSession = %v, %v", ended, err)
	}
	if got, err := a.EdgeSessionsWithPrefix(t.Context(), now, "abcd0000"); err != nil || len(got) != 1 {
		t.Errorf("after the older one ended = %v, %v; want the one standing", got, err)
	}
	if got, err := a.EdgeSessionsWithPrefix(t.Context(), now.Add(2*time.Hour), "bbbb"); err != nil || len(got) != 0 {
		t.Errorf("an expired session = %v, %v; want none", got, err)
	}
	if _, err := a.EdgeSessionsWithPrefix(t.Context(), now, ""); err == nil {
		t.Error("an empty prefix was taken")
	}

	// WHAT STANDS IS LISTED IN ID ORDER, A PAGE AT A TIME, without the ended one.
	first, err := a.StandingEdgeSessionIDs(t.Context(), now, "", 2)
	if err != nil || strings.Join(first, ",") != "abcd0000000000000000000000000002,"+sessionB {
		t.Fatalf("the first page of what stands = %v, %v", first, err)
	}
	rest, err := a.StandingEdgeSessionIDs(t.Context(), now, first[1], 2)
	if err != nil || strings.Join(rest, ",") != sessionC {
		t.Errorf("the next page = %v, %v", rest, err)
	}
	if late, err := a.StandingEdgeSessionIDs(t.Context(), now.Add(2*time.Hour), "", 10); err != nil || len(late) != 0 {
		t.Errorf("what stands once every session expired = %v, %v", late, err)
	}
}
