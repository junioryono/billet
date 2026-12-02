package edge

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// ErrNoApplicationKey is a key no row names: never made, or forgotten past
// retention.
var ErrNoApplicationKey = errors.New("edge: no such application key")

// ApplicationKey is one application's key as the store holds it (#1025): never
// the key, which the store keeps as its hash.
type ApplicationKey struct {
	ID              string
	ApplicationID   string
	ApplicationName string
	Scopes          []string
	// CreatedAt is when it was made; zero is a row that does not read, which stands
	// for nothing.
	CreatedAt time.Time
	// ExpiresAt is zero for a key made with no expiry.
	ExpiresAt  time.Time
	LastUsedAt time.Time
	// RevokedAt and ApplicationRemovedAt are zero while the key and its
	// application stand.
	RevokedAt            time.Time
	ApplicationRemovedAt time.Time
}

// revoked says the key, or its application, was ended, or its row does not read as
// a key made: the one standing rule the ledger's ApplicationKey.StandsAt keeps too.
func (k *ApplicationKey) revoked() bool {
	return !k.RevokedAt.IsZero() || !k.ApplicationRemovedAt.IsZero() || k.CreatedAt.IsZero()
}

// expiredAt says the key's own expiry has come.
func (k *ApplicationKey) expiredAt(now time.Time) bool {
	return !k.ExpiresAt.IsZero() && !now.Before(k.ExpiresAt)
}

// ApplicationKeyStore is where applications' keys are kept: the ledger, in a
// deployment.
type ApplicationKeyStore interface {
	// ByHash is the key a SHA-256 names: ErrNoApplicationKey for none, any other
	// error could-not-tell.
	ByHash(ctx context.Context, hash string) (ApplicationKey, error)
	// ByIDs is the keys of ids, each as ByHash reads one, read together in one
	// batch (#1114): an id that names none is absent from the answer, and an error
	// is could-not-tell for every id.
	ByIDs(ctx context.Context, ids []string) ([]ApplicationKey, error)
	// EndedSince is the keys revoked after the cursor, as SessionStore's.
	EndedSince(ctx context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error)
	// Touch records that a key was used at at; it decides nothing.
	Touch(ctx context.Context, id string, at time.Time) error
}

// ApplicationOptions turns on applications' keys at the edge (#1025).
type ApplicationOptions struct {
	Store ApplicationKeyStore
}

// applicationsOn says applications' keys are accepted.
func (s *Server) applicationsOn() bool {
	return s.opts.Applications != nil && s.opts.Applications.Store != nil
}

var (
	refuseApplicationKey = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the application key is not one this control plane holds, or it was revoked", false}
	refuseApplicationKeyExpired = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the application key has expired; ask the operator for another", false}
	refuseApplicationKeyAtMCP = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"an application's key is for /api/v1; MCP takes a token a person approved", false}
)

// applicationBearer is an application's key's grant (#1025, ADR-044): its row is
// read at every request, so a revocation is refused on the next one, and the
// grant is held under the key until the request ends, so the watch ends what a
// revoked key is running. It answers how the hold is given back.
func (s *Server) applicationBearer(ctx context.Context, raw string) (*webauth.Grant, func(), *refusal) {
	if !s.applicationsOn() {
		return nil, nil, refuseBearer
	}

	k, err := s.opts.Applications.Store.ByHash(ctx, webauth.HashOf(raw))
	switch {
	case errors.Is(err, ErrNoApplicationKey):
		return nil, nil, refuseApplicationKey
	case err != nil:
		s.opts.Log.Warn("an application key could not be read", "error", err)

		return nil, nil, refuseUnavailable
	}

	now := s.opts.Now()

	switch {
	case k.revoked():
		return nil, nil, refuseApplicationKey
	case k.expiredAt(now):
		return nil, nil, refuseApplicationKeyExpired
	}

	// THE SCOPES ARE READ AGAIN HERE, not taken from the row on trust: a scope this
	// billet does not know grants nothing, and a row carrying one is no key it made.
	scopes, ok := webauth.StoredApplicationScopes(k.Scopes)
	if !ok {
		s.opts.Log.Warn("an application key carries scopes this control plane does not grant", "key", k.ID)

		return nil, nil, refuseApplicationKey
	}

	p := webauth.Principal{Kind: webauth.KindApplication, Issuer: webauth.IssuerApplication,
		Subject: k.ApplicationName, DisplayName: k.ApplicationName, ApplicationID: k.ApplicationID, KeyID: k.ID}

	g := webauth.NewApplicationGrant(s.base, p, scopes, k.ExpiresAt) //nolint:contextcheck // a grant lives as long as the edge, not the request that made it
	release := s.holdForKey(k.ID, g)
	s.touchKey(k.ID, k.LastUsedAt, now) //nolint:contextcheck // the write outlives the request that set it off, and ends with the edge

	return g, release, nil
}

// holdForKey holds g under an application's key until the returned function is
// called: the watch ends every grant held under a key that is revoked, so a
// stream a key authorised (a request's, or one a later route opens on a key's
// authority, such as a browser session's live view) ends with it.
func (s *Server) holdForKey(keyID string, g *webauth.Grant) func() {
	s.keys.add(keyID, g)

	return func() { s.keys.remove(keyID, g) }
}

// keySource is the applications' keys as a held source.
func (s *Server) keySource() heldSource {
	return heldSource{what: "application key", set: &s.keys, endedSince: s.opts.Applications.Store.EndedSince,
		standing: func(ctx context.Context, ids []string, now time.Time) (map[string]bool, error) {
			keys, err := s.opts.Applications.Store.ByIDs(ctx, ids)
			if err != nil {
				return nil, err
			}
			out := make(map[string]bool, len(keys))
			for i := range keys {
				out[keys[i].ID] = !keys[i].revoked() && !keys[i].expiredAt(now)
			}

			return out, nil
		}}
}

// The bounds of recording a key's use: at most once a minute a key, at most
// touchesAtOnce writes in flight, each within touchBudget, and a key's stamp
// forgotten once it is touchKept old.
const (
	touchEvery    = time.Minute
	touchesAtOnce = 8
	touchBudget   = 5 * time.Second
	touchKept     = 2 * touchEvery
)

// touchKey records, off the request's path, that a key was used at now: at most
// once a minute a key, so a key's use is not a ledger write a request. A use that
// finds no free slot is written at the key's next request, and a write that fails
// a minute later; it decides nothing.
func (s *Server) touchKey(id string, lastUsed, now time.Time) {
	if now.Sub(lastUsed) < touchEvery {
		return
	}

	// THE MINUTE IS CLAIMED ONLY WITH A SLOT: a key that found every slot taken
	// tries again at its next request rather than wait out a minute it never wrote.
	s.touchMu.Lock()
	if at, ok := s.touched[id]; ok && now.Sub(at) < touchEvery {
		s.touchMu.Unlock()

		return
	}
	select {
	case s.touching <- struct{}{}:
	default:
		s.touchMu.Unlock()

		return
	}
	s.touched[id] = now
	s.touchMu.Unlock()

	go func() {
		defer func() { <-s.touching }()

		// THE EDGE'S LIFE, NOT THE REQUEST'S: the request has usually ended by now, and
		// a write that decides nothing ends with the edge rather than outlive it.
		ctx, cancel := context.WithTimeout(s.base, touchBudget)
		defer cancel()

		if err := s.opts.Applications.Store.Touch(ctx, id, now); err != nil {
			s.opts.Log.Warn("an application key's use could not be recorded", "key", id, "error", err)
		}
	}()
}

// pruneTouches forgets the stamps of keys not used for touchKept.
func (s *Server) pruneTouches(now time.Time) {
	s.touchMu.Lock()
	defer s.touchMu.Unlock()

	for id, at := range s.touched {
		if now.Sub(at) >= touchKept {
			delete(s.touched, id)
		}
	}
}
