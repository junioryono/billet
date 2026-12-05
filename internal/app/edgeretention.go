package app

import (
	"context"
	"log/slog"
	"time"
)

// What the edge's rows are kept for and how often their retention runs: a
// session, a token or an application's key that ended or expired is forgotten
// thirty days on, and an application's event, and a webhook's delivery once
// settled, a week on (#1028), every hour.
const (
	edgeRowsKept       = 30 * 24 * time.Hour
	applicationEvents  = 7 * 24 * time.Hour
	edgeRetentionEvery = time.Hour
)

// edgeRows is what the retention of the edge's rows forgets, the allocator's.
type edgeRows interface {
	ForgetEdgeSessionsBefore(ctx context.Context, before time.Time) (int64, error)
	ForgetEdgeTokensBefore(ctx context.Context, before time.Time) (int64, error)
	ForgetApplicationKeysBefore(ctx context.Context, before time.Time) (int64, error)
	ForgetApplicationEventsBefore(ctx context.Context, before time.Time) (int64, error)
	ForgetWebhookDeliveriesBefore(ctx context.Context, before time.Time) (int64, error)
}

// retainEdgeRows forgets, when it starts and every hour after until ctx ends,
// the sessions, tokens and applications' keys that ended or expired edgeRowsKept
// ago (#1122), and applications' events and settled webhook deliveries
// applicationEvents old. It is the controller's whether or not an edge is served:
// rows a control plane wrote while it served one, or that `billet applications keys
// revoke` ended since, are forgotten on the migrations' schedule even after
// `server.edge`, or its applications block, is taken away. The pass at the start
// is what a control plane restarted more often than hourly would otherwise never
// run.
func retainEdgeRows(ctx context.Context, rows edgeRows, now func() time.Time, log *slog.Logger) {
	ticker := time.NewTicker(edgeRetentionEvery)
	defer ticker.Stop()

	for {
		forgetEdgeRows(ctx, rows, now(), log)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// forgetEdgeRows is one pass of the retention at now: each kind forgotten past what it
// is kept for, a failure of one never keeping the others from theirs.
func forgetEdgeRows(ctx context.Context, rows edgeRows, now time.Time, log *slog.Logger) {
	for _, kind := range []struct {
		what   string
		kept   time.Duration
		forget func(context.Context, time.Time) (int64, error)
	}{
		{"sessions", edgeRowsKept, rows.ForgetEdgeSessionsBefore},
		{"tokens", edgeRowsKept, rows.ForgetEdgeTokensBefore},
		{"application keys", edgeRowsKept, rows.ForgetApplicationKeysBefore},
		{"application events", applicationEvents, rows.ForgetApplicationEventsBefore},
		{"settled webhook deliveries", applicationEvents, rows.ForgetWebhookDeliveriesBefore},
	} {
		n, err := kind.forget(ctx, now.Add(-kind.kept))
		switch {
		case err != nil:
			log.Warn("the edge's old "+kind.what+" could not be forgotten", "error", err)
		case n > 0:
			log.Info("forgot the edge's old "+kind.what, "count", n)
		}
	}
}
