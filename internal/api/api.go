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
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api/apiwire"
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
	// Status is the success's status, 200 when zero.
	Status int
	// Request, when set, is a value of the type the route's JSON body is, and RequestOptional says
	// the route also takes none at all.
	Request         any
	RequestOptional bool
	// ApplicationKey says the route is an application's, reached only with its key:
	// a person's session or token is refused there, so the document offers only the
	// applicationKey scheme.
	ApplicationKey bool
}

// Parameter is one query parameter, and whether a request must give it.
type Parameter struct {
	Name, Description, Format string
	Required                  bool
}

// baseRoutes is every route of the API but an application's browser sessions'.
func baseRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Pattern: "/api/v1/session", OperationID: "getSession",
			Summary: "Who the request is for and what they may see", Response: SessionResponse{}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs", OperationID: "listJobs",
			Summary: "The jobs the caller may see, newest assignment first", Response: JobList{},
			Parameters: listParameters, Refusals: []int{http.StatusBadRequest}},
		{Method: http.MethodGet, Pattern: "/api/v1/jobs/{lease}", OperationID: "getJob", Summary: "One job's record",
			Response: jobrecord.Record{}, PathParameter: "lease", Withheld: jobrecord.WithheldFromReaders,
			Refusals: []int{http.StatusNotFound}},
		{Method: http.MethodGet, Pattern: "/api/v1/workspaces", OperationID: "listWorkspaces",
			Summary: "The caller's own workspaces, or those shared with them, newest first", Response: WorkspaceList{},
			Parameters: []Parameter{{Name: "all", Description: "true includes destroyed and failed workspaces"},
				{Name: "shared", Description: "true lists the workspaces shared with the caller instead of their own"}},
			Refusals: []int{http.StatusNotImplemented, http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces", OperationID: "createWorkspace",
			Summary: "Record a workspace for the caller; the control plane starts it", Response: WorkspaceResponse{},
			Status: http.StatusAccepted, Request: CreateWorkspaceRequest{},
			Refusals: []int{http.StatusConflict, http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/workspaces/{id}", OperationID: "getWorkspace",
			Summary: "One of the caller's workspaces, or one shared with them", Response: WorkspaceResponse{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodDelete, Pattern: "/api/v1/workspaces/{id}", OperationID: "removeWorkspace",
			Summary: "Record a request to destroy one of the caller's workspaces", Response: WorkspaceResponse{},
			PathParameter: "id", Status: http.StatusAccepted,
			Parameters: []Parameter{{Name: "discard", Description: "true removes it whatever its checkout holds " +
				"that is nowhere else; without it, a checkout with such work, or one that cannot be read, refuses"}},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented, http.StatusServiceUnavailable, http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/fork", OperationID: "forkWorkspace",
			Summary: "Record a fork of one of the caller's running workspaces", Response: WorkspaceResponse{},
			PathParameter: "id", Status: http.StatusAccepted, Request: ForkWorkspaceRequest{},
			Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/suspend", OperationID: "suspendWorkspace",
			Summary: "Record a request to suspend one of the caller's workspaces", Response: WorkspaceResponse{},
			PathParameter: "id", Status: http.StatusAccepted,
			Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/resume", OperationID: "resumeWorkspace",
			Summary:  "Record a request to resume one of the caller's suspended workspaces",
			Response: WorkspaceResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/workspaces/{id}/agent/start", OperationID: "startWorkspaceAgent",
			Summary: "Start the coding agent of one of the caller's running workspaces, or one shared with them as " +
				"a collaborator, again on its conversation; with restart, end a running one's session first. Its " +
				"guest carries it out after this answer, and the workspace's agent shows what became of it",
			Response: StartAgentResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Request: StartAgentRequest{}, RequestOptional: true, Refusals: []int{http.StatusBadRequest, http.StatusForbidden,
				http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented, http.StatusTooManyRequests,
				http.StatusServiceUnavailable}},
		{Method: http.MethodPut, Pattern: "/api/v1/workspaces/{id}/shares", OperationID: "shareWorkspace",
			Summary: "Share one of the caller's workspaces with a person, or with everyone who may write its " +
				"repository, as viewer or collaborator; a collaborator drives its agent on the caller's sign-in",
			Response: ShareResponse{}, PathParameter: "id", Request: ShareRequest{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented, http.StatusTooManyRequests}},
		{Method: http.MethodDelete, Pattern: "/api/v1/workspaces/{id}/shares", OperationID: "unshareWorkspace",
			Summary:  "Revoke a share of one of the caller's workspaces; what it opened ends at once",
			Response: ShareResponse{}, PathParameter: "id",
			Parameters: []Parameter{{Name: "login", Description: "the person the share names, by GitHub login"},
				{Name: "github_id", Description: "the person the share names, by GitHub's id, which a login " +
					"renamed and taken cannot confuse"},
				{Name: "writers", Description: "true revokes the share with everyone who may write its repository"}},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules", OperationID: "listSchedules",
			Summary: "The caller's own schedules, by name", Response: ScheduleList{},
			Parameters: []Parameter{{Name: "all", Description: "true includes deleted schedules"}},
			Refusals:   []int{http.StatusBadRequest, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/schedules", OperationID: "createSchedule",
			Summary: "Record a schedule of the caller's, which opens a workspace and starts its agent on a " +
				"prompt at each slot", Response: ScheduleResponse{}, Status: http.StatusCreated,
			Request: ScheduleRequest{}, Refusals: []int{http.StatusBadRequest, http.StatusForbidden,
				http.StatusNotImplemented, http.StatusTooManyRequests, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules/{id}", OperationID: "getSchedule",
			Summary: "One of the caller's schedules", Response: ScheduleResponse{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodPatch, Pattern: "/api/v1/schedules/{id}", OperationID: "editSchedule",
			Summary: "Change, pause or resume one of the caller's schedules", Response: ScheduleResponse{},
			PathParameter: "id", Request: ScheduleEdit{}, Refusals: []int{http.StatusBadRequest,
				http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodDelete, Pattern: "/api/v1/schedules/{id}", OperationID: "deleteSchedule",
			Summary: "Delete one of the caller's schedules; its runs' history is kept", Response: ScheduleResponse{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodPost, Pattern: "/api/v1/schedules/{id}/run", OperationID: "runScheduleNow",
			Summary:  "Fire one of the caller's schedules now; the run is recorded whatever its quotas say",
			Response: RunResponse{}, PathParameter: "id", Status: http.StatusAccepted,
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusNotImplemented,
				http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules/{id}/runs", OperationID: "listScheduleRuns",
			Summary: "One of the caller's schedules' runs, newest first", Response: RunList{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/schedules/{id}/runs/{run}", OperationID: "getScheduleRun",
			Summary: "One run of one of the caller's schedules", Response: RunResponse{}, PathParameter: "id",
			Refusals: []int{http.StatusNotFound, http.StatusNotImplemented, http.StatusServiceUnavailable}},
		{Method: http.MethodGet, Pattern: "/api/v1/secrets", OperationID: "listSecrets",
			Summary: "The workspace secrets the caller may see for a repository: their own in its organisation, " +
				"and the repository's when GitHub says they are its admin; never a value",
			Response: SecretList{}, Parameters: []Parameter{{Name: "repository", Description: "owner/name",
				Required: true}},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPost, Pattern: "/api/v1/secrets", OperationID: "declareSecret",
			Summary:  "Declare a name the caller's own workspaces, or a repository's, receive; with no value yet",
			Response: SecretDeclaration{}, Status: http.StatusCreated, Request: DeclareSecretBody{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/secrets/{id}", OperationID: "getSecret",
			Summary: "One workspace secret's declaration, never its value", Response: SecretDeclaration{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodDelete, Pattern: "/api/v1/secrets/{id}", OperationID: "removeSecret",
			Summary: "Remove a workspace secret and erase its value", Response: SecretDeclaration{},
			PathParameter: "id", Refusals: []int{http.StatusNotFound, http.StatusConflict, http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPut, Pattern: "/api/v1/secrets/{id}/value", OperationID: "setSecretValue",
			Summary: "Seal the next version of a workspace secret's value", Response: SecretDeclaration{},
			PathParameter: "id", Request: SecretValueBody{},
			Refusals: []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodPut, Pattern: "/api/v1/secrets/{id}/repositories", OperationID: "setSecretRepositories",
			Summary: "Replace the repositories the caller's own secret reaches: those it keeps by id, and those " +
				"it adds by name, each proved", Response: SecretDeclaration{},
			PathParameter: "id", Request: SecretRepositoriesBody{},
			Refusals: []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
				http.StatusNotImplemented,
				http.StatusTooManyRequests}},
		{Method: http.MethodGet, Pattern: "/api/v1/application", OperationID: "getApplication",
			Summary:  "The application whose key the request presented, its quotas, and that key",
			Response: ApplicationResponse{}, Refusals: []int{http.StatusNotImplemented}, ApplicationKey: true},
		{Method: http.MethodPut, Pattern: "/api/v1/application/embed-origins", OperationID: "setEmbedOrigins",
			Summary:  "Replace the https origins that may frame the application's sessions' live view",
			Response: EmbedOriginsResponse{}, Request: EmbedOriginsRequest{},
			Refusals:       []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented},
			ApplicationKey: true},
	}
}

// Routes is every route of the API.
func Routes() []Route {
	return slices.Concat(baseRoutes(), browserRoutes(), contextRoutes(), keepAliveRoutes(), eventRoutes())
}

// API serves the routes.
type API struct {
	jobs         Jobs
	workspaces   *WorkspaceOps
	schedules    *ScheduleOps
	secrets      *SecretOps
	applications Applications
	// browsers is an application's browser sessions, nil where none run, and cdpOrigin
	// the WebSocket origin their CDP endpoints are reached on.
	browsers  Browsers
	cdpOrigin string
	// edgeOrigin is the edge's public origin, where a live view's viewer page is served
	// (#1026).
	edgeOrigin string
	// contexts is an application's browser contexts, nil where none are kept, and
	// keepAlives their keep-alives (#1032), nil where none are configured.
	contexts   Contexts
	keepAlives KeepAlives
	// events is an application's events (#1028), nil where the edge takes no
	// application's key.
	events Events
	now    func() time.Time
	// cursors seals the list's cursors under a key this process drew.
	cursors cipher.AEAD
}

// Option configures the API.
type Option func(*API)

// WithBrowsers serves an application's browser sessions from b, whose CDP endpoints
// are reached on origin, the edge's public origin (https becomes wss, http ws).
func WithBrowsers(b Browsers, origin string) Option {
	return func(a *API) {
		a.browsers = b
		a.edgeOrigin = origin
		a.cdpOrigin = strings.Replace(strings.Replace(origin, "https://", "wss://", 1), "http://", "ws://", 1)
	}
}

// WithSchedules serves a person's own schedules from s (#1321).
func WithSchedules(s Schedules) Option {
	return func(a *API) { a.schedules = NewScheduleOps(s, a.now) }
}

// WithKeepAlives serves a context's keep-alive from k (#1032).
func WithKeepAlives(k KeepAlives) Option {
	return func(a *API) { a.keepAlives = k }
}

// WithContexts serves an application's browser contexts from c.
func WithContexts(c Contexts) Option {
	return func(a *API) { a.contexts = c }
}

// New is the API over jobs, a person's own workspaces when ws is not nil,
// workspace secrets when secrets is not nil, and applications when apps is not
// nil, on clock now.
func New(jobs Jobs, ws Workspaces, secrets Secrets, apps Applications, now func() time.Time, opts ...Option,
) (*API, error) {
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

	a := &API{jobs: jobs, workspaces: NewWorkspaceOps(ws), secrets: NewSecretOps(secrets, now), applications: apps,
		now: now, cursors: aead, schedules: NewScheduleOps(nil, now)}
	for _, opt := range opts {
		opt(a)
	}

	return a, nil
}

// Workspaces is the operations on a person's own workspaces, which MCP's tools
// call too.
func (a *API) Workspaces() *WorkspaceOps { return a.workspaces }

// Schedules is the operations on a person's own schedules (#1321), which MCP's tools call
// too.
func (a *API) Schedules() *ScheduleOps { return a.schedules }

// refuseTokenJobs is a billet-minted token on a jobs route: it was approved for a
// person's workspaces, and a job is read by what a person may see, which only a
// session or an issuer's token carries.
var refuseTokenJobs = &Refusal{http.StatusForbidden, CodeForbidden,
	"this token was approved for workspaces; jobs are read with a session or an issuer's token"}

// ServeHTTP serves a request the edge authenticated. One the edge did not, with
// no grant in its context, is refused: nothing here is anonymous.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := webauth.GrantFrom(r.Context())
	if !ok {
		WriteError(w, http.StatusUnauthorized, CodeUnauthenticated, "this request was not authenticated")

		return
	}

	mux := http.NewServeMux()
	// A PERSON'S ROUTES REFUSE AN APPLICATION, which is nobody: it reads what it may
	// do at GET /api/v1/application.
	person := func(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			if grant.IsApplication() {
				a.writeRefusal(w, refuseApplicationOnPerson)

				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /api/v1/session", person(func(w http.ResponseWriter, _ *http.Request) {
		a.session(w, grant)
	}))
	jobs := func(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return person(func(w http.ResponseWriter, r *http.Request) {
			if grant.IsToken() {
				a.writeRefusal(w, refuseTokenJobs)

				return
			}
			next(w, r)
		})
	}
	mux.HandleFunc("GET /api/v1/jobs", jobs(func(w http.ResponseWriter, r *http.Request) { a.listJobs(w, r, grant) }))
	mux.HandleFunc("GET /api/v1/jobs/{lease}", jobs(func(w http.ResponseWriter, r *http.Request) {
		a.job(w, r, grant, r.PathValue("lease"))
	}))

	on := func(h func(http.ResponseWriter, *http.Request, *webauth.Grant)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) { h(w, r, grant) }
	}
	ops := a.workspaces
	mux.HandleFunc("GET /api/v1/workspaces", person(on(a.listWorkspaces)))
	mux.HandleFunc("POST /api/v1/workspaces", person(on(a.createWorkspace)))
	mux.HandleFunc("GET /api/v1/workspaces/{id}", person(on(a.getWorkspace)))
	mux.HandleFunc("DELETE /api/v1/workspaces/{id}", person(on(a.removeWorkspace)))
	mux.HandleFunc("POST /api/v1/workspaces/{id}/fork", person(on(a.forkWorkspace)))
	mux.HandleFunc("POST /api/v1/workspaces/{id}/suspend", person(on(a.requestWorkspace(ops.Suspend))))
	mux.HandleFunc("POST /api/v1/workspaces/{id}/resume", person(on(a.requestWorkspace(ops.Resume))))
	mux.HandleFunc("POST /api/v1/workspaces/{id}/agent/start", person(on(a.startAgent)))
	mux.HandleFunc("PUT /api/v1/workspaces/{id}/shares", person(on(a.shareWorkspace)))
	mux.HandleFunc("DELETE /api/v1/workspaces/{id}/shares", person(on(a.unshareWorkspace)))
	mux.HandleFunc("GET /api/v1/schedules", person(on(a.listSchedules)))
	mux.HandleFunc("POST /api/v1/schedules", person(on(a.createSchedule)))
	mux.HandleFunc("GET /api/v1/schedules/{id}", person(on(a.getSchedule)))
	mux.HandleFunc("PATCH /api/v1/schedules/{id}", person(on(a.editSchedule)))
	mux.HandleFunc("DELETE /api/v1/schedules/{id}", person(on(a.deleteSchedule)))
	mux.HandleFunc("POST /api/v1/schedules/{id}/run", person(on(a.runScheduleNow)))
	mux.HandleFunc("GET /api/v1/schedules/{id}/runs", person(on(a.listScheduleRuns)))
	mux.HandleFunc("GET /api/v1/schedules/{id}/runs/{run}", person(on(a.getScheduleRun)))
	mux.HandleFunc("GET /api/v1/secrets", person(on(a.secretRoute(a.listSecrets))))
	mux.HandleFunc("POST /api/v1/secrets", person(on(a.secretRoute(a.declareSecret))))
	mux.HandleFunc("GET /api/v1/secrets/{id}", person(on(a.secretRoute(a.getSecret))))
	mux.HandleFunc("DELETE /api/v1/secrets/{id}", person(on(a.secretRoute(a.removeSecret))))
	mux.HandleFunc("PUT /api/v1/secrets/{id}/value", person(on(a.secretRoute(a.setSecretValue))))
	mux.HandleFunc("PUT /api/v1/secrets/{id}/repositories", person(on(a.secretRoute(a.setSecretRepositories))))
	mux.HandleFunc("GET /api/v1/application", on(a.application))
	mux.HandleFunc("PUT /api/v1/application/embed-origins", on(a.setEmbedOrigins))
	mux.HandleFunc("POST /api/v1/browser/sessions", on(a.browserRoute(a.startBrowserSession)))
	mux.HandleFunc("GET /api/v1/browser/sessions", on(a.browserRoute(a.listBrowserSessions)))
	mux.HandleFunc("GET /api/v1/browser/sessions/{id}", on(a.browserRoute(a.getBrowserSession)))
	mux.HandleFunc("POST /api/v1/browser/sessions/{id}/release", on(a.browserRoute(a.releaseBrowserSession)))
	mux.HandleFunc("POST /api/v1/browser/sessions/{id}/live-view", on(a.liveViewRoute(a.mintLiveView)))
	mux.HandleFunc("DELETE /api/v1/browser/live-views/{id}", on(a.liveViewRoute(a.revokeLiveView)))
	mux.HandleFunc("POST /api/v1/browser/contexts", on(a.contextRoute(a.createBrowserContext)))
	mux.HandleFunc("PUT /api/v1/browser/contexts/{id}/keep-alive", on(a.keepAliveRoute(a.setKeepAlive)))
	mux.HandleFunc("GET /api/v1/browser/contexts/{id}/keep-alive", on(a.keepAliveRoute(a.getKeepAlive)))
	mux.HandleFunc("DELETE /api/v1/browser/contexts/{id}/keep-alive", on(a.keepAliveRoute(a.clearKeepAlive)))
	mux.HandleFunc("GET /api/v1/browser/contexts", on(a.contextRoute(a.findBrowserContext)))
	mux.HandleFunc("GET /api/v1/browser/contexts/{id}", on(a.contextRoute(a.getBrowserContext)))
	mux.HandleFunc("DELETE /api/v1/browser/contexts/{id}", on(a.contextRoute(a.deleteBrowserContext)))
	mux.HandleFunc("GET /api/v1/events", on(a.listEvents))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, http.StatusNotFound, CodeNotFound, apiwire.NoSuchRoute)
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
