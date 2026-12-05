package app

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/webauth"
)

// edgeApplications is the edge's store of applications' keys, and the API's
// reader of an application, over the ledger (#1025).
type edgeApplications struct {
	a *alloc.Allocator
	// now is the clock a key is judged by, the edge's own.
	now func() time.Time
}

func edgeKeyFrom(k *alloc.ApplicationKey) edge.ApplicationKey {
	return edge.ApplicationKey{ID: k.ID, ApplicationID: k.ApplicationID, ApplicationName: k.ApplicationName,
		Scopes: k.Scopes, CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt, LastUsedAt: k.LastUsedAt, RevokedAt: k.RevokedAt,
		ApplicationRemovedAt: k.ApplicationRemovedAt}
}

func (s edgeApplications) ByHash(ctx context.Context, hash string) (edge.ApplicationKey, error) {
	k, err := s.a.ApplicationKeyByHash(ctx, hash)
	switch {
	case errors.Is(err, alloc.ErrApplicationKeyNotFound):
		return edge.ApplicationKey{}, edge.ErrNoApplicationKey
	case err != nil:
		return edge.ApplicationKey{}, err
	}

	return edgeKeyFrom(&k), nil
}

// ByIDs reads the keys of ids in the ledger's batches (#1114).
func (s edgeApplications) ByIDs(ctx context.Context, ids []string) ([]edge.ApplicationKey, error) {
	read, err := readInBatches(ctx, ids, s.a.ApplicationKeysByID)
	if err != nil {
		return nil, err
	}

	out := make([]edge.ApplicationKey, 0, len(read))
	for i := range read {
		out = append(out, edgeKeyFrom(&read[i]))
	}

	return out, nil
}

func (s edgeApplications) EndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]edge.EndedSession, error) {
	rows, err := s.a.ApplicationKeysEndedSince(ctx, since, afterID, limit)
	if err != nil {
		return nil, err
	}

	out := make([]edge.EndedSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, edge.EndedSession{ID: r.ID, EndedAt: r.RevokedAt})
	}

	return out, nil
}

func (s edgeApplications) Touch(ctx context.Context, id string, at time.Time) error {
	return s.a.TouchApplicationKey(ctx, id, at)
}

// Application is the API's read of an application and the key a request
// presented: neither standing, or the key not the application's, is no
// application.
func (s edgeApplications) Application(ctx context.Context, id, keyID string) (api.ApplicationView, error) {
	k, err := s.a.ApplicationKey(ctx, keyID)
	switch {
	case errors.Is(err, alloc.ErrApplicationKeyNotFound):
		return api.ApplicationView{}, api.ErrNoApplication
	case err != nil:
		return api.ApplicationView{}, err
	case k.ApplicationID != id || !k.StandsAt(s.now()):
		return api.ApplicationView{}, api.ErrNoApplication
	}

	app, err := s.a.Application(ctx, id)
	switch {
	case errors.Is(err, alloc.ErrApplicationNotFound):
		return api.ApplicationView{}, api.ErrNoApplication
	case err != nil:
		return api.ApplicationView{}, err
	case !app.Stands():
		return api.ApplicationView{}, api.ErrNoApplication
	}

	// WHERE ITS DELIVERIES STAND IS READ ONLY FOR A KEY THAT READS ITS EVENTS, which alone
	// is shown it.
	var webhook api.WebhookView

	if slices.Contains(k.Scopes, string(webauth.ScopeEventsRead)) {
		if webhook, err = webhookView(ctx, s.a, id); err != nil {
			return api.ApplicationView{}, err
		}
	}

	return api.ApplicationView{ID: app.ID, Name: app.Name, OwnerLogin: app.Owner.Login, OwnerID: app.Owner.ID,
		OwnerType: app.Owner.Type, Quotas: app.Quotas, KeyID: k.ID, KeyPrefix: k.Prefix, KeyLabel: k.Label,
		KeyScopes: k.Scopes, KeyCreated: k.CreatedAt, KeyExpires: k.ExpiresAt, EmbedOrigins: app.EmbedOrigins,
		EmbedOriginsUnreadable: app.EmbedOriginsUnreadable, Webhook: webhook}, nil
}

// webhookView is how application id's webhook's deliveries stand: whether one is set, its
// deliveries by state and the most recent given up on. Never its address or a secret.
func webhookView(ctx context.Context, a *alloc.Allocator, id string) (api.WebhookView, error) {
	var out api.WebhookView

	_, err := a.ReadApplicationWebhook(ctx, id)

	switch {
	case err == nil:
		out.Configured = true
	case !errors.Is(err, alloc.ErrApplicationWebhookNotFound):
		return api.WebhookView{}, err
	}

	counts, err := a.WebhookDeliveryCounts(ctx, id)
	if err != nil {
		return api.WebhookView{}, err
	}

	out.Pending, out.Failed = counts[alloc.DeliveryPending], counts[alloc.DeliveryFailed]

	failed, err := a.FailedWebhookDeliveries(ctx, id, 1)
	if err != nil {
		return api.WebhookView{}, err
	}

	if len(failed) > 0 {
		out.LastFailureAt, out.LastFailure = failed[0].SettledAt, failed[0].LastError
	}

	return out, nil
}

// After is the API's page of an application's events (#1028).
func (s edgeApplications) After(ctx context.Context, applicationID string, after int64, limit int,
) ([]api.LoggedEvent, error) {
	logged, err := s.a.ApplicationEventsAfter(ctx, applicationID, after, limit)
	if err != nil {
		return nil, err
	}

	out := make([]api.LoggedEvent, 0, len(logged))
	for _, e := range logged {
		out = append(out, api.LoggedEvent{Seq: e.Seq, ID: e.ID, Payload: []byte(e.Payload)})
	}

	return out, nil
}

// SetEmbedOrigins is the API's write of an application's own embed origins (#1026): an
// application not found or removed is no application.
// The key that asked must still stand in the write's transaction.
func (s edgeApplications) SetEmbedOrigins(ctx context.Context, id, keyID string, origins []string, by string,
) ([]string, error) {
	kept, err := s.a.SetApplicationEmbedOriginsByKey(ctx, id, keyID, origins, by)
	if errors.Is(err, alloc.ErrApplicationNotFound) || errors.Is(err, alloc.ErrApplicationRemoved) {
		return nil, api.ErrNoApplication
	}

	return kept, err
}
