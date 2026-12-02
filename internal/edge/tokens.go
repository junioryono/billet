package edge

import (
	"context"
	"errors"
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/webauth"
)

// ErrNoToken is a token no grant names: never minted, replaced by a rotation, or
// forgotten past retention.
var ErrNoToken = errors.New("edge: no such token")

// ErrTooManyTokens is a grant the store refused because its person holds the
// bound of standing grants; ErrRotationsSpent a rotation it refused because its
// grant was refreshed the bound of times.
var (
	ErrTooManyTokens  = errors.New("edge: the person holds too many standing grants")
	ErrApprovalEnded  = errors.New("edge: the session that approved the grant has ended")
	ErrRotationsSpent = errors.New("edge: the grant was refreshed too many times")
)

// Token is one grant as the store holds it: a person's approval of one client for
// one resource and scope (#517). EndedAt is zero while it stands.
type Token struct {
	ID              string
	AccessExpiresAt time.Time
	ClientID        string
	ClientName      string
	RedirectOrigin  string
	GrantType       string
	Resource        string
	Scope           string
	Subject         string
	SubjectID       string
	DisplayName     string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	EndedAt         time.Time
}

// standsAt says the grant authorises anything at now.
func (t *Token) standsAt(now time.Time) bool {
	return t.EndedAt.IsZero() && !t.ExpiresAt.IsZero() && now.Before(t.ExpiresAt)
}

// NewToken is a grant to write.
type NewToken struct {
	ID              string
	AccessHash      string
	AccessExpiresAt time.Time
	RefreshHash     string
	ClientID        string
	ClientName      string
	RedirectOrigin  string
	GrantType       string
	Resource        string
	Scope           string
	Subject         string
	SubjectID       string
	DisplayName     string
	CreatedAt       time.Time
	ExpiresAt       time.Time
	// ApprovedBy is the session whose approval the grant is made from; the store
	// writes nothing for a session that no longer stands.
	ApprovedBy string
}

// Rotation is one refresh's new tokens, as their hashes.
type Rotation struct {
	AccessHash      string
	AccessExpiresAt time.Time
	RefreshHash     string
	// MaxRotations is how many refresh tokens the grant's rotations may have
	// replaced before this one.
	MaxRotations int64
}

// Why a grant ended early, as the store records it.
const (
	EndTokenRevoked = "revoked"
	EndTokenReused  = "refresh_reused"
	EndTokenLost    = "access_lost"
	EndTokenSpent   = "refreshes_spent"
)

// TokenStore is where grants are kept: the ledger, in a deployment.
type TokenStore interface {
	// Create writes a grant, in the transaction that asks whether its approving
	// session stands and counts its person's standing grants: ErrApprovalEnded
	// when the session does not, ErrTooManyTokens when they hold maxStanding
	// already.
	Create(ctx context.Context, t NewToken, maxStanding int64) error
	// ByAccess is the grant an access token's hash names: ErrNoToken for none, any
	// other error could-not-tell.
	ByAccess(ctx context.Context, accessHash string) (Token, error)
	// ByRefresh is the grant a refresh token's hash names, and whether it is the
	// grant's current one rather than one a rotation replaced.
	ByRefresh(ctx context.Context, refreshHash string) (Token, bool, error)
	// ByIDs is the grants of ids, read together in one batch (#1114): an id that
	// names none is absent from the answer, and an error is could-not-tell for
	// every id.
	ByIDs(ctx context.Context, ids []string) ([]Token, error)
	// Rotate replaces a standing grant's tokens, fenced on the refresh token
	// presented; false is a grant another rotation took first, or one over, and
	// ErrRotationsSpent one refreshed r.MaxRotations times already.
	Rotate(ctx context.Context, id, presentedHash string, r Rotation, now time.Time) (bool, error)
	// End ends one grant once.
	End(ctx context.Context, id, why, by string) (bool, error)
	// EndOfPerson ends every standing grant of one person, by GitHub's id.
	// made at or before madeBy: a grant made after it rests on a later answer.
	EndOfPerson(ctx context.Context, subjectID string, madeBy time.Time, why, by string) (int64, error)
	// EndedSince is the grants ended after the cursor, as SessionStore's.
	EndedSince(ctx context.Context, since time.Time, afterID string, limit int) ([]EndedSession, error)
}

// TokenOptions turns on the edge's authorisation server and, with MCP, its MCP
// endpoint (#517).
type TokenOptions struct {
	Store TokenStore
	// RefreshLifetime is how long an approval lasts before its person approves it
	// again.
	RefreshLifetime time.Duration
	// MCP, when set, is served at /mcp to a token approved for it.
	MCP http.Handler
}

// anyOrigin is a cookieless route any origin may call: it answers a preflight,
// allows the one method each route takes (GET for a document, POST for the rest),
// and refuses any other.
func anyOrigin(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := http.MethodPost
		if strings.HasPrefix(r.URL.Path, "/.well-known/") {
			method = http.MethodGet
		}

		hd := w.Header()
		hd.Set("Access-Control-Allow-Origin", "*")
		hd.Set("Access-Control-Allow-Methods", method)
		hd.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
		hd.Set("Access-Control-Max-Age", "600")

		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
		case method:
			h.ServeHTTP(w, r)
		default:
			hd.Set("Allow", method)
			api.WriteError(w, http.StatusMethodNotAllowed, api.CodeMethodNotAllowed, "this route takes "+method)
		}
	})
}

// accessLifetime is how long an access token lives. Short, because what a
// token's grant is checked against at each request is its row, and a client
// refreshes it without its person.
const accessLifetime = time.Hour

// The resources a token is approved for, below the public origin.
const (
	resourceMCP = "/mcp"
	resourceAPI = "/api/v1"
)

// resource is a resource's whole identifier.
func (s *Server) resource(path string) string { return s.opts.Origin + path }

// knownResource says r names one of the edge's resources.
func (s *Server) knownResource(r string) bool {
	return r == s.resource(resourceMCP) || r == s.resource(resourceAPI)
}

// tokensOn says the authorisation server is served.
func (s *Server) tokensOn() bool { return s.opts.Tokens != nil && s.opts.Tokens.Store != nil }

// refuseWrongResource is a token approved for another of the edge's resources.
var (
	refuseWrongResource = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the bearer token was approved for another resource of this control plane", false}
	refuseTokenExpired = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"the access token has expired; refresh it", false}
	refuseCookieAtMCP = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"MCP takes a bearer token this control plane minted, never a session cookie", false}
	refuseNotBilletToken = &refusal{http.StatusUnauthorized, api.CodeUnauthenticated,
		"MCP takes a bearer token this control plane minted", false}
)

// tokenBearer is a billet-minted access token's grant, bound to the resource it
// was approved for. The grant's row is read at every request, so a revocation is
// refused on the next one.
func (s *Server) tokenBearer(ctx context.Context, raw, resource string) (*webauth.Grant, func(), *refusal) {
	if !s.tokensOn() {
		return nil, nil, refuseBearer
	}

	t, err := s.opts.Tokens.Store.ByAccess(ctx, webauth.HashOf(raw))
	switch {
	case errors.Is(err, ErrNoToken):
		return nil, nil, refuseBearer
	case err != nil:
		s.opts.Log.Warn("a token could not be read", "error", err)

		return nil, nil, refuseUnavailable
	}

	now := s.opts.Now()

	switch {
	case !t.standsAt(now), s.fenced(&t):
		return nil, nil, refuseBearer
	case !now.Before(t.AccessExpiresAt):
		return nil, nil, refuseTokenExpired
	case t.Resource != resource:
		return nil, nil, refuseWrongResource
	}

	expires := t.AccessExpiresAt
	if t.ExpiresAt.Before(expires) {
		expires = t.ExpiresAt
	}

	p := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: t.Subject, SubjectID: t.SubjectID,
		DisplayName: t.DisplayName, TokenID: t.ID}

	g := webauth.NewTokenGrant(s.base, p, t.Resource, strings.Fields(t.Scope), expires) //nolint:contextcheck // a grant lives as long as the edge, not the request that made it
	s.inflight.add(t.ID, g)
	release := func() { s.inflight.remove(t.ID, g) }

	// ASKED AGAIN ONCE IT IS HELD: a fence set between the first look and the
	// hold ended the grants held then, which did not yet include this one.
	if s.fenced(&t) {
		release()
		g.End()

		return nil, nil, refuseBearer
	}

	return g, release, nil
}

// tokenSource is the tokens as a held source: a row that does not stand, or that
// this process refuses whatever it says (fenced), ends what it authorised.
func (s *Server) tokenSource() heldSource {
	return heldSource{what: "token", set: &s.inflight, endedSince: s.opts.Tokens.Store.EndedSince,
		standing: func(ctx context.Context, ids []string, now time.Time) (map[string]bool, error) {
			tokens, err := s.opts.Tokens.Store.ByIDs(ctx, ids)
			if err != nil {
				return nil, err
			}
			out := make(map[string]bool, len(tokens))
			for i := range tokens {
				out[tokens[i].ID] = tokens[i].standsAt(now) && !s.fenced(&tokens[i])
			}

			return out, nil
		}}
}

// reconcileTokens is reconcileHeld for the tokens.
func (s *Server) reconcileTokens(ctx context.Context, now time.Time, ids []string) []string {
	left, _ := s.reconcileHeld(ctx, s.tokenSource(), now, ids, s.heldBatch)

	return left
}

// fenceTokensOf refuses, in this process and from now, every grant of a person
// GitHub no longer signs in made before now and every approval of theirs given
// before now, ends what their grants are running, and answers the fence's time.
// It writes nothing, so it is done the moment GitHub's answer is known, before any
// write that can wait.
func (s *Server) fenceTokensOf(subjectID string) time.Time {
	at := s.opts.Now()
	if subjectID == "" {
		return at
	}

	// EVERY SESSION OF THE PERSON'S, and the fence a sign-in in flight is judged
	// by, whether or not this edge mints tokens: recorded under the account's gate,
	// so no link of the account is between its check and its commit meanwhile.
	gate := s.accountGate(subjectID)
	gate.Lock()
	s.loseAccess(subjectID, at)
	gate.Unlock()
	s.dropPerson(subjectID)
	if s.tokensOn() {
		s.inflight.endPerson(subjectID)
	}

	return at
}

// accountGate is the lock of GitHub account id that a link and the recording of
// the account's loss share.
func (s *Server) accountGate(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id)) // a hash's Write never fails

	return &s.accountGates[h.Sum32()%uint32(len(s.accountGates))]
}

// githubLost is what GitHub refusing a person it has named sets off, whichever
// callback or recheck learns it: every GitHub session and approval of theirs this
// process holds ends, the fence a sign-in in flight is judged by is set, and their
// grants end in the ledger.
func (s *Server) githubLost(ctx context.Context, githubID int64, by string) {
	id := strconv.FormatInt(githubID, 10)
	s.endTokensOf(ctx, id, s.fenceTokensOf(id), by)
}

// endTokensOf ends in the ledger every grant of a person made by the fence set
// at madeBy, after fenceTokensOf. One the ledger did not take is asked again by
// the watch until it does: the fence refuses the grants here meanwhile, but their
// rows still count against their person's bound.
func (s *Server) endTokensOf(ctx context.Context, subjectID string, madeBy time.Time, by string) {
	if !s.tokensOn() || subjectID == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	if _, err := s.opts.Tokens.Store.EndOfPerson(ctx, subjectID, madeBy, EndTokenLost, by); err != nil {
		s.opts.Log.Warn("a person's tokens could not be ended in the ledger; this process refuses them and "+
			"asks again", "subject_id", subjectID, "error", err)
		s.pend(pendingEnd{subjectID: subjectID, madeBy: madeBy, by: by})
	}
}

// loseAccess records that GitHub ended a person's access at at. A record is
// kept for the life of the process, one per person, and only ever moves later:
// forgetting one could let a grant it refuses stand again, whatever lifetime a
// grant was given when it was made.
func (s *Server) loseAccess(subjectID string, at time.Time) {
	s.lostMu.Lock()
	defer s.lostMu.Unlock()

	if s.lost == nil {
		s.lost = map[string]time.Time{}
	}
	if at.After(s.lost[subjectID]) {
		s.lost[subjectID] = at
	}
}

// markEnded records that this process ended a grant, before the ledger is asked
// to: a grant whose end the ledger did not take is still refused here. Kept until
// the grant would have expired, when its row refuses it whatever it says; not
// across a restart, when the ledger's word is all there is.
func (s *Server) markEnded(id string, until time.Time) {
	s.lostMu.Lock()
	defer s.lostMu.Unlock()

	now := s.opts.Now()
	if s.endedHere == nil {
		s.endedHere = map[string]time.Time{}
	}
	for other, expires := range s.endedHere {
		if !now.Before(expires) {
			delete(s.endedHere, other)
		}
	}
	s.endedHere[id] = until
}

// fenced says this process refuses a grant whatever its row says: GitHub ended
// its person's access after it was made, or this process ended it.
func (s *Server) fenced(t *Token) bool {
	s.lostMu.Lock()
	_, ended := s.endedHere[t.ID]
	s.lostMu.Unlock()

	return ended || s.lostSince(t.SubjectID, t.CreatedAt)
}

// pendingEnd is an end the ledger did not take: one grant's (id), or a person's
// grants made by madeBy (subjectID).
type pendingEnd struct {
	id, subjectID string
	madeBy        time.Time
	why, by       string
}

// maxPendingEnds bounds the grants' ends waiting to be asked again; past it a new
// one is logged and left to this process's fence, its client having been answered
// 503. A person's end is never dropped: there is one a person. retryBatch bounds
// how many are asked in one pass, retryCallBudget one ask and retryPassBudget the
// pass, so the watch that carries revocations is never held by a ledger that does
// not answer.
const (
	maxPendingEnds  = 1024
	retryBatch      = 64
	retryCallBudget = 2 * time.Second
	retryPassBudget = 5 * time.Second
)

// pend keeps an end to be asked again: once per grant, and once per person at
// the latest fence asked for.
func (s *Server) pend(e pendingEnd) {
	s.pendMu.Lock()
	defer s.pendMu.Unlock()

	if e.id == "" {
		if s.pendingPeople == nil {
			s.pendingPeople = map[string]pendingEnd{}
		}
		if was, ok := s.pendingPeople[e.subjectID]; !ok || e.madeBy.After(was.madeBy) {
			s.pendingPeople[e.subjectID] = e
		}

		return
	}

	if s.pendingGrants == nil {
		s.pendingGrants = map[string]pendingEnd{}
	}
	if _, ok := s.pendingGrants[e.id]; ok {
		return
	}
	if len(s.pendingGrants) >= maxPendingEnds {
		s.opts.Log.Warn("an end the ledger did not take is not asked again: too many wait; this process "+
			"refuses the grant until it restarts", "token", e.id)

		return
	}
	s.pendingGrants[e.id] = e
}

// waitingEnds is how many ends wait: people's, then grants'.
func (s *Server) waitingEnds() (int, int) {
	s.pendMu.Lock()
	defer s.pendMu.Unlock()

	return len(s.pendingPeople), len(s.pendingGrants)
}

// retryEnds asks the ledger again for a batch of the ends it did not take, people's
// first, within a pass's budget, forgetting each one it takes unless a later one
// replaced it meanwhile.
func (s *Server) retryEnds(ctx context.Context) {
	// PEOPLE'S AND GRANTS' ENDS GO FIRST IN TURN, a pass each, so a batch of one
	// kind whose asks run out the pass never keeps the other waiting for ever.
	s.pendMu.Lock()
	batch := make([]pendingEnd, 0, retryBatch)
	take := func(from map[string]pendingEnd) {
		for _, e := range from {
			if len(batch) == retryBatch {
				return
			}
			batch = append(batch, e)
		}
	}
	s.grantsFirst = !s.grantsFirst
	if s.grantsFirst {
		take(s.pendingGrants)
		take(s.pendingPeople)
	} else {
		take(s.pendingPeople)
		take(s.pendingGrants)
	}
	s.pendMu.Unlock()

	pass, cancel := context.WithTimeout(ctx, retryPassBudget)
	defer cancel()

	for _, e := range batch {
		if pass.Err() != nil {
			return
		}

		call, done := context.WithTimeout(pass, retryCallBudget)
		var err error
		if e.id != "" {
			_, err = s.opts.Tokens.Store.End(call, e.id, e.why, e.by)
		} else {
			_, err = s.opts.Tokens.Store.EndOfPerson(call, e.subjectID, e.madeBy, EndTokenLost, e.by)
		}
		done()

		if err != nil {
			continue
		}

		s.pendMu.Lock()
		if e.id != "" {
			delete(s.pendingGrants, e.id)
		} else if now, ok := s.pendingPeople[e.subjectID]; ok && !now.madeBy.After(e.madeBy) {
			delete(s.pendingPeople, e.subjectID)
		}
		s.pendMu.Unlock()
	}
}

// lostSince says GitHub ended a person's access at or after since: whatever they
// were granted, or approved, at since no longer holds.
func (s *Server) lostSince(subjectID string, since time.Time) bool {
	s.lostMu.Lock()
	defer s.lostMu.Unlock()

	when, ok := s.lost[subjectID]

	return ok && !when.Before(since)
}
