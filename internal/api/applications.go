package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/webauth"
)

// CodeQuotaExceeded is a request an application's quota refused (#1025): the
// refusal's quota member names which.
const CodeQuotaExceeded = "quota_exceeded"

// Applications is where the API reads an application and its key: the ledger,
// through the allocator, in a deployment.
type Applications interface {
	// Application is the application id names and its key keyID, read now:
	// ErrNoApplication for an application removed, a key revoked or expired, or
	// either never made, and any other error could-not-tell.
	Application(ctx context.Context, id, keyID string) (ApplicationView, error)
	// SetEmbedOrigins replaces application id's embed origins (#1026) with origins,
	// already held to application.ParseEmbedOrigins, recording by, and answers them as
	// kept: ErrNoApplication for an application that no longer stands, and any other
	// error could-not-tell.
	SetEmbedOrigins(ctx context.Context, id, keyID string, origins []string, by string) ([]string, error)
}

// ErrNoApplication is an application or a key that does not stand.
var ErrNoApplication = errors.New("api: no such application or key")

// ApplicationView is an application and the key a request presented, as the
// ledger holds them now.
type ApplicationView struct {
	ID         string
	Name       string
	OwnerLogin string
	OwnerID    int64
	OwnerType  string
	Quotas     application.Quotas
	KeyID      string
	KeyPrefix  string
	KeyLabel   string
	KeyScopes  []string
	KeyCreated time.Time
	// KeyExpires is zero for a key made with no expiry.
	KeyExpires time.Time
	// EmbedOrigins are the sites that may frame its sessions' live view (#1026), and
	// EmbedOriginsUnreadable says the ledger holds a list billet did not write.
	EmbedOrigins           []string
	EmbedOriginsUnreadable bool
	// Webhook is where its events' deliveries stand (#1028), read only for a key that
	// reads its events.
	Webhook WebhookView
}

// WebhookView is an application's webhook as its application may see it: whether one is
// set and how its deliveries stand, never its address or a secret.
type WebhookView struct {
	Configured      bool
	Pending, Failed int64
	// LastFailureAt and LastFailure are the most recent delivery given up on, and why in
	// billet's own words; zero and empty for none.
	LastFailureAt time.Time
	LastFailure   string
}

// ApplicationResponse is the application a key belongs to, and that key: never
// the key itself, which nothing but its holder has.
type ApplicationResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Owner is the GitHub account the application belongs to, by GitHub's id, as
	// it was named when the application was registered.
	Owner ApplicationOwner `json:"owner"`
	// Quotas are what the application may hold at once, and start in a minute.
	Quotas ApplicationQuotas `json:"quotas"`
	// Key is the key this request presented.
	Key ApplicationKeyResponse `json:"key"`
	// EmbedOrigins are the https origins that may frame the application's sessions'
	// live view (#1026), sorted; empty frames it nowhere.
	EmbedOrigins []string `json:"embed_origins" nullable:"false"`
	// EmbedOriginsUnreadable says the ledger holds a list of embed origins billet did not
	// write: the live view is framed nowhere until they are set again. Absent otherwise.
	EmbedOriginsUnreadable bool `json:"embed_origins_unreadable,omitempty"`
	// Webhook is where the application's events' deliveries stand (#1028), shown to a key
	// that reads its events (events:read) and absent for any other: its operator sets the
	// webhook, and its address and secrets are never shown here.
	Webhook *ApplicationWebhookResponse `json:"webhook,omitempty"`
}

// ApplicationWebhookResponse is how an application's webhook's deliveries stand.
type ApplicationWebhookResponse struct {
	// Configured says its operator set a webhook.
	Configured bool `json:"configured"`
	// Pending is how many deliveries are still owed, and Failed how many of those kept
	// (a week) were given up on after their tries or refused outright.
	Pending int64 `json:"pending"`
	Failed  int64 `json:"failed"`
	// LastFailureAt and LastFailure are the most recent delivery given up on, RFC 3339, and
	// why, in billet's own words; absent for none.
	LastFailureAt string `json:"last_failure_at,omitempty"`
	LastFailure   string `json:"last_failure,omitempty"`
}

// EmbedOriginsRequest replaces the application's embed origins whole.
type EmbedOriginsRequest struct {
	// Origins are https origins written exactly (https://, a host, an optional port
	// other than 443, nothing after it), at most 16; an empty list frames the live view
	// nowhere. Required.
	Origins []string `json:"origins" nullable:"false"`
}

// EmbedOriginsResponse is the application's embed origins as kept: lower-cased and
// sorted.
type EmbedOriginsResponse struct {
	EmbedOrigins []string `json:"embed_origins" nullable:"false"`
}

// ApplicationOwner is a GitHub account.
type ApplicationOwner struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
	// Type is User or Organization.
	Type string `json:"type"`
}

// ApplicationQuotas are an application's quotas.
type ApplicationQuotas struct {
	Contexts           int `json:"contexts"`
	ConcurrentSessions int `json:"concurrent_sessions"`
	SessionsPerMinute  int `json:"sessions_per_minute"`
}

// ApplicationKeyResponse is a key as it is listed.
type ApplicationKeyResponse struct {
	ID string `json:"id"`
	// Prefix is the key's own first characters.
	Prefix string   `json:"prefix"`
	Label  string   `json:"label"`
	Scopes []string `json:"scopes"`
	// CreatedAt and ExpiresAt are RFC 3339; ExpiresAt is absent for a key made with
	// no expiry.
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

var (
	refuseNotAnApplication = &Refusal{http.StatusForbidden, CodeForbidden,
		"this route is an application's; present one of its keys"}
	refuseApplicationOnPerson = &Refusal{http.StatusForbidden, CodeForbidden,
		"an application's key acts for its application, never for a person; GET /api/v1/application says what " +
			"it may do"}
	refuseApplicationGone = &Refusal{http.StatusUnauthorized, CodeUnauthenticated,
		"the application key is not one this control plane holds, or it was revoked"}
	refuseApplicationsNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane's edge takes no applications' keys"}
	refuseApplicationUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the application could not be read just now; try again"}
)

// RequireApplication says whether a route that acts for an application may serve
// g: an application's key carrying scope, or any of its keys for an empty scope.
// A person is refused, and so is a key without the scope, naming it. What the
// route then acts on is scoped by g.Principal.ApplicationID alone.
func RequireApplication(g *webauth.Grant, scope string) *Refusal {
	switch {
	case !g.IsApplication() || g.Principal.ApplicationID == "":
		return refuseNotAnApplication
	case scope != "" && !g.Permits(scope):
		return &Refusal{http.StatusForbidden, CodeForbidden, "this key does not carry the scope " + scope}
	}

	return nil
}

// WriteQuotaRefusal answers a request an application's quota refused: 429, the
// quota named in the body's quota member, and for a rate a Retry-After in whole
// seconds, rounded up. The routes that admit against a quota (#1022, #1023) answer
// with it.
func WriteQuotaRefusal(w http.ResponseWriter, e *application.Exceeded) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}

	WriteJSON(w, http.StatusTooManyRequests, ErrorResponse{Error: ErrorBody{Code: CodeQuotaExceeded,
		Message: e.Error(), Quota: e.Which}})
}

func (a *API) application(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	// NOT OFFERED, TO EVERYONE ALIKE, where the edge takes no application's key: a
	// person learns nothing more of a route that is not there for anybody.
	if a.applications == nil {
		a.writeRefusal(w, refuseApplicationsNotOffered)

		return
	}
	if refused := RequireApplication(g, ""); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	v, err := a.applications.Application(r.Context(), g.Principal.ApplicationID, g.Principal.KeyID)
	switch {
	case errors.Is(err, ErrNoApplication):
		a.writeRefusal(w, refuseApplicationGone)

		return
	case err != nil:
		a.writeRefusal(w, refuseApplicationUnreadable)

		return
	}

	out := ApplicationResponse{ID: v.ID, Name: v.Name,
		Owner: ApplicationOwner{Login: v.OwnerLogin, ID: v.OwnerID, Type: v.OwnerType},
		Quotas: ApplicationQuotas{Contexts: v.Quotas.Contexts, ConcurrentSessions: v.Quotas.ConcurrentSessions,
			SessionsPerMinute: v.Quotas.SessionsPerMinute},
		Key: ApplicationKeyResponse{ID: v.KeyID, Prefix: v.KeyPrefix, Label: v.KeyLabel, Scopes: v.KeyScopes,
			CreatedAt: v.KeyCreated.UTC().Format(time.RFC3339)}}
	if out.Key.Scopes == nil {
		out.Key.Scopes = []string{}
	}
	if !v.KeyExpires.IsZero() {
		out.Key.ExpiresAt = v.KeyExpires.UTC().Format(time.RFC3339)
	}

	out.EmbedOrigins, out.EmbedOriginsUnreadable = v.EmbedOrigins, v.EmbedOriginsUnreadable
	if out.EmbedOrigins == nil {
		out.EmbedOrigins = []string{}
	}

	if g.Permits(webauth.ScopeEventsRead) {
		out.Webhook = &ApplicationWebhookResponse{Configured: v.Webhook.Configured, Pending: v.Webhook.Pending,
			Failed: v.Webhook.Failed, LastFailure: v.Webhook.LastFailure}
		if !v.Webhook.LastFailureAt.IsZero() {
			out.Webhook.LastFailureAt = v.Webhook.LastFailureAt.UTC().Format(time.RFC3339)
		}
	}

	WriteJSON(w, http.StatusOK, out)
}

// setEmbedOrigins serves PUT /api/v1/application/embed-origins: an application's key
// carrying browser:embed replaces its own application's embed origins (#1026, ADR-050),
// each held to application.ParseEmbedOrigins before anything is written.
func (a *API) setEmbedOrigins(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if a.applications == nil {
		a.writeRefusal(w, refuseApplicationsNotOffered)

		return
	}

	if refused := RequireApplication(g, webauth.ScopeBrowserEmbed); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	// A KEY WITH NO ID IS NO KEY: the write is held to the key that asked, and an empty id
	// would ask it to hold to none.
	if g.Principal.KeyID == "" {
		a.writeRefusal(w, refuseNotAnApplication)

		return
	}

	var req EmbedOriginsRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	if req.Origins == nil {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
			"origins is required: the whole list of https origins, or an empty one to frame the live view nowhere"})

		return
	}

	origins, err := application.ParseEmbedOrigins(req.Origins)
	if err != nil {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
			strings.TrimPrefix(err.Error(), "application: ")})

		return
	}

	kept, err := a.applications.SetEmbedOrigins(r.Context(), g.Principal.ApplicationID, g.Principal.KeyID, origins,
		"application "+g.Principal.ApplicationID+" key "+g.Principal.KeyID)

	if exceeded, ok := errors.AsType[*application.Exceeded](err); ok {
		WriteQuotaRefusal(w, exceeded)

		return
	}

	switch {
	case errors.Is(err, ErrNoApplication):
		a.writeRefusal(w, refuseApplicationGone)

		return
	case err != nil:
		a.writeRefusal(w, refuseApplicationUnreadable)

		return
	}

	if kept == nil {
		kept = []string{}
	}

	WriteJSON(w, http.StatusOK, EmbedOriginsResponse{EmbedOrigins: kept})
}
