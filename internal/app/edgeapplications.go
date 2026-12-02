package app

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/edge"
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
	out := make([]edge.ApplicationKey, 0, len(ids))
	for start := 0; start < len(ids); start += alloc.EdgeReadBatch {
		read, err := s.a.ApplicationKeysByID(ctx, ids[start:min(start+alloc.EdgeReadBatch, len(ids))])
		if err != nil {
			return nil, err
		}
		for i := range read {
			out = append(out, edgeKeyFrom(&read[i]))
		}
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

	return api.ApplicationView{ID: app.ID, Name: app.Name, OwnerLogin: app.Owner.Login, OwnerID: app.Owner.ID,
		OwnerType: app.Owner.Type, Quotas: app.Quotas, KeyID: k.ID, KeyPrefix: k.Prefix, KeyLabel: k.Label,
		KeyScopes: k.Scopes, KeyCreated: k.CreatedAt, KeyExpires: k.ExpiresAt}, nil
}
