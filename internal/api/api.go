// Package api is the control plane's HTTP API (ADR-035): what the app, and the
// CLI and MCP acting for a person, read. The edge authenticates every request
// before it reaches this package and puts the request's grant in its context;
// this package authorises every request for what it names, from that grant, and
// refuses one that carries none.
//
// The response types here are the API's schema: scripts/openapigen writes
// openapi.json from them and the route table, and a test holds the committed
// file to what the types generate.
package api

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	_ "embed"
	"fmt"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/webauth"
)

// Schema is the API's OpenAPI document, as scripts/openapigen writes it.
//
//go:embed openapi.json
var Schema []byte

// Jobs is where the API reads jobs from: the ledger, through the allocator, in a
// deployment.
type Jobs interface {
	// List is one page of ListJobs.
	List(ctx context.Context, f alloc.JobFilter, after alloc.JobCursor, limit int) ([]alloc.JobSummary, error)
	// Record is one job's record (jobrecord.Read), read only once admit says its
	// repository may be seen: jobrecord.ErrNotAdmitted for one it refuses,
	// alloc.ErrLeaseNotFound for a lease never assigned a job, and any other error
	// could-not-tell.
	Record(ctx context.Context, lease string, admit func(repo string) bool) (jobrecord.Record, error)
}

// Route is one route of the API: its method and pattern, what it answers with,
// and the query parameters it reads. The handler and the schema are both built
// from Routes, so the schema cannot name a route that is not served.
type Route struct {
	Method, Pattern, OperationID, Summary string
	// Refusals are the error statuses the route answers with besides 401 and
	// 503, which every route can.
	Refusals []int
	// Response is a value of the type a 200 answers with.
	Response any
	// Parameters are the query parameters, in order.
	Parameters []Parameter
	// PathParameter, when set, is the one {name} in the pattern.
	PathParameter string
	// Withheld, when set, are members of Response's type the route never
	// answers with.
	Withheld []string
}

// Parameter is one query parameter.
type Parameter struct {
	Name, Description, Format string
}

// Routes is every route of the API.
func Routes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/session", OperationID: "getSession",
			Summary: "Who the request is for and what they may see", Response: SessionResponse{}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs", OperationID: "listJobs",
			Summary: "The jobs the caller may see, newest assignment first", Response: JobList{},
			Parameters: listParameters, Refusals: []int{http.StatusBadRequest}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/{lease}", OperationID: "getJob", Summary: "One job's record",
			Response: jobrecord.Record{}, PathParameter: "lease", Withheld: jobrecord.WithheldFromReaders,
			Refusals: []int{http.StatusNotFound}},
	}
}

// API serves the routes.
type API struct {
	jobs Jobs
	now  func() time.Time
	// cursors seals the list's cursors under a key this process drew.
	cursors cipher.AEAD
}

// New is the API over jobs, on clock now.
func New(jobs Jobs, now func() time.Time) (*API, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("api: draw the cursor key: %w", err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("api: the cursor key: %w", err)
	}

	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("api: the cursor key: %w", err)
	}

	return &API{jobs: jobs, now: now, cursors: aead}, nil
}

// ServeHTTP serves a request the edge authenticated. One the edge did not, with
// no grant in its context, is refused: nothing here is anonymous.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := webauth.GrantFrom(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, CodeUnauthenticated, "this request was not authenticated")

		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/session", func(w http.ResponseWriter, _ *http.Request) { a.session(w, grant) })
	mux.HandleFunc("GET /api/v1/jobs", func(w http.ResponseWriter, r *http.Request) { a.listJobs(w, r, grant) })
	mux.HandleFunc("GET /api/v1/jobs/{lease}", func(w http.ResponseWriter, r *http.Request) {
		a.job(w, r, grant, r.PathValue("lease"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, http.StatusNotFound, CodeNotFound, "no such route")
	})

	mux.ServeHTTP(w, r)
}

// SessionResponse is who a request is for and what they may see.
type SessionResponse struct {
	// Kind is how they were authenticated: github or oidc.
	Kind string `json:"kind"`
	// Issuer is "github", or the issuer's identifier.
	Issuer      string `json:"issuer"`
	Subject     string `json:"subject"`
	DisplayName string `json:"display_name"`
	// SessionID names the session to its holder and to an operator; empty for a
	// bearer token, which has none.
	SessionID string `json:"session_id"`
	// ExpiresAt is when the authentication ends, RFC 3339.
	ExpiresAt string `json:"expires_at"`
	// GitHubLogin and GitHubID are the GitHub person the request counts as: a
	// GitHub person themselves, or the account an issuer's subject linked
	// (ADR-036). Absent for anybody else.
	GitHubLogin string `json:"github_login,omitempty"`
	GitHubID    int64  `json:"github_id,omitempty"`
	// Linked says an issuer's subject counts as GitHubLogin through a link.
	Linked bool `json:"linked"`
	// Scope is what they may see now, which a recheck can narrow.
	Scope ScopeResponse `json:"scope"`
}

// ScopeResponse is the organisations seen whole and the single repositories
// seen, each lower-cased.
type ScopeResponse struct {
	Owners       []string `json:"owners"`
	Repositories []string `json:"repositories"`
}

func (a *API) session(w http.ResponseWriter, g *webauth.Grant) {
	scope := g.Scope()
	p := g.Principal

	out := SessionResponse{Kind: string(p.Kind), Issuer: p.Issuer, Subject: p.Subject,
		DisplayName: p.DisplayName, SessionID: p.SessionID, ExpiresAt: g.ExpiresAt.UTC().Format(time.RFC3339),
		Scope: ScopeResponse{Owners: scope.Owners(), Repositories: scope.Repositories()}}
	if id, ok := p.GitHubID(); ok {
		out.GitHubID = id
		out.GitHubLogin, _ = p.GitHubLogin()
		out.Linked = p.Kind == webauth.KindOIDC
	}

	WriteJSON(w, http.StatusOK, out)
}
