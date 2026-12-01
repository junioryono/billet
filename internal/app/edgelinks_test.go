package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/webauth"
)

// THE EDGE'S STORE OVER THE LEDGER SAYS WHAT THE EDGE ANSWERS BY: an account
// another identity linked is edge.ErrLinkedElsewhere (a 409, never a 503), a
// session that no longer stands is edge.ErrNoSession, and a session written
// after a link carries it, read back on the session's row.
func TestTheEdgesStoreTranslatesTheLedgersLinkAnswers(t *testing.T) {
	t.Parallel()

	store := edgeSessions{a: bareAllocator(t)}
	now := time.Now().UTC().Truncate(time.Second)
	const issuer = "https://acme.cloudflareaccess.com"

	session := func(id, subject string) edge.NewSession {
		sum := sha256.Sum256([]byte("token-" + id))
		csrf := sha256.Sum256([]byte("csrf-" + id))

		return edge.NewSession{ID: id, TokenHash: hex.EncodeToString(sum[:]), CSRFHash: hex.EncodeToString(csrf[:]),
			Kind: webauth.KindOIDC, Issuer: issuer, Subject: subject, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	}
	const (
		ursula = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		victor = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		later  = "cccccccccccccccccccccccccccccccc"
	)

	for id, subject := range map[string]string{ursula: "u-1", victor: "u-2"} {
		if linked, err := store.CreateLinked(t.Context(), session(id, subject)); err != nil || linked.ID != 0 {
			t.Fatalf("CreateLinked %s = %+v, %v; want it written with no link", id, linked, err)
		}
	}

	octocat := edge.GitHubLink{ID: 1001, Login: "octocat"}
	if _, err := store.Link(t.Context(), edge.NewLink{Issuer: issuer, Subject: "u-1", GitHub: octocat,
		SessionID: ursula, NotAfter: time.Now().Add(-time.Minute)}); !errors.Is(err, edge.ErrLinkTooLate) {
		t.Errorf("a link past its request's deadline = %v; want edge.ErrLinkTooLate (a 401 that keeps the session, "+
			"never the unconfirmed path that ends it)", err)
	}
	if _, err := store.Link(t.Context(), edge.NewLink{Issuer: issuer, Subject: "u-1", GitHub: octocat,
		SessionID: ursula}); err != nil {
		t.Fatalf("Link: %v", err)
	}

	sumOf := func(id string) string {
		sum := sha256.Sum256([]byte("token-" + id))

		return hex.EncodeToString(sum[:])
	}
	if row, err := store.Read(t.Context(), sumOf(ursula)); err != nil || row.Linked != octocat || row.LinkVersion != 1 {
		t.Errorf("the linking session's row = %+v, %v; want it carrying octocat at link version 1", row, err)
	}

	if _, err := store.Link(t.Context(), edge.NewLink{Issuer: issuer, Subject: "u-2", GitHub: octocat,
		SessionID: victor}); !errors.Is(err, edge.ErrLinkedElsewhere) {
		t.Errorf("linking an account another identity holds = %v; want edge.ErrLinkedElsewhere", err)
	}

	if _, err := store.End(t.Context(), victor, edge.EndRevoked, "root"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Link(t.Context(), edge.NewLink{Issuer: issuer, Subject: "u-2",
		GitHub: edge.GitHubLink{ID: 2002, Login: "hubot"}, SessionID: victor}); !errors.Is(err, edge.ErrNoSession) {
		t.Errorf("linking from a session that ended = %v; want edge.ErrNoSession", err)
	}

	byProxy := session(later, "u-1")
	byProxy.ByAssertion = true
	linked, err := store.CreateLinked(t.Context(), byProxy)
	if err != nil || linked != octocat {
		t.Fatalf("a later session of the linked subject = %+v, %v; want it carrying octocat", linked, err)
	}
	sum := sha256.Sum256([]byte("token-" + later))
	row, err := store.Read(t.Context(), hex.EncodeToString(sum[:]))
	if err != nil || row.Linked != octocat || !row.ByAssertion {
		t.Errorf("the later session's row = %+v, %v; want it carrying octocat, made by a proxy's assertion", row, err)
	}

	if _, _, err := store.Unlink(t.Context(), issuer, "u-1", victor, time.Time{}, 1001); !errors.Is(err, edge.ErrNoSession) {
		t.Errorf("an unlink from another subject's ended session = %v; want edge.ErrNoSession", err)
	}

	if _, _, err := store.Unlink(t.Context(), issuer, "u-1", later, time.Now().Add(-time.Minute), 1001); !errors.Is(err,
		edge.ErrLinkTooLate) {
		t.Errorf("an unlink past its request's deadline = %v; want edge.ErrLinkTooLate", err)
	}

	removed, ended, err := store.Unlink(t.Context(), issuer, "u-1", later, time.Time{}, 1001)
	if err != nil || !removed || ended != 2 {
		t.Errorf("Unlink = %v, %d, %v; want the link removed and both of the subject's sessions ended",
			removed, ended, err)
	}

	// THE LEDGER'S BOUND ON A PERSON'S SESSIONS FROM A PROXY is too many sessions
	// to the edge (a 429), through either writer, never a 503.
	for n := range alloc.MaxAssertionSessions {
		s := session(fmt.Sprintf("%032x", 0x100+n), "u-3")
		s.ByAssertion = true
		if err := store.Create(t.Context(), s); err != nil {
			t.Fatalf("session %d of the bound: %v", n+1, err)
		}
	}
	past := session(fmt.Sprintf("%032x", 0x200), "u-3")
	past.ByAssertion = true
	expired := session(fmt.Sprintf("%032x", 0x300), "u-4")
	expired.CreatedAt, expired.ExpiresAt = now.Add(-2*time.Hour), now.Add(-time.Hour)
	if err := store.Create(t.Context(), expired); !errors.Is(err, edge.ErrSessionExpired) {
		t.Errorf("Create of a session already expired = %v; want edge.ErrSessionExpired", err)
	}
	if err := store.Create(t.Context(), past); !errors.Is(err, edge.ErrTooManySessions) {
		t.Errorf("Create past the bound = %v; want edge.ErrTooManySessions", err)
	}
	if _, err := store.CreateLinked(t.Context(), past); !errors.Is(err, edge.ErrTooManySessions) {
		t.Errorf("CreateLinked past the bound = %v; want edge.ErrTooManySessions", err)
	}
}
