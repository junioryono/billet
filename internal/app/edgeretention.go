package app

import (
	"context"
	"log/slog"
	"time"
)

// What the edge's rows are kept for and how often their retention runs: a
// session, a token or an application's key that ended or expired is forgotten
// thirty days on, every hour.
const (
	edgeRowsKept       = 30 * 24 * time.Hour
	edgeRetentionEvery = time.Hour
)

// edgeRows is what the retention of the edge's rows forgets, the allocator's.
type edgeRows interface {
	ForgetEdgeSessionsBefore(ctx context.Context, before time.Time) (int64, error)
	ForgetEdgeTokensBefore(ctx context.Context, before time.Time) (int64, error)
	ForgetApplicationKeysBefore(ctx context.Context, before time.Time) (int64, error)
}

// retainEdgeRows forgets, when it starts and every hour after until ctx ends,
// the sessions, tokens and applications' keys that ended or expired edgeRowsKept
// ago (#1122). It is the controller's whether or not an edge is served: rows a
// control plane wrote while it served one, or that `billet applications keys
// revoke` ended since, are forgotten on the migrations' schedule even after
// `server.edge`, or its applications block, is taken away. The pass at the start
// is what a control plane restarted more often than hourly would otherwise never
// run.
func retainEdgeRows(ctx context.Context, rows edgeRows, now func() time.Time, log *slog.Logger) {
	ticker := time.NewTicker(edgeRetentionEvery)
	defer ticker.Stop()

	for {
		forgetEdgeRows(ctx, rows, now().Add(-edgeRowsKept), log)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// forgetEdgeRows is one pass of the retention: each kind forgotten before before,
// a failure of one never keeping the others from theirs.
func forgetEdgeRows(ctx context.Context, rows edgeRows, before time.Time, log *slog.Logger) {
	for _, kind := range []struct {
		what   string
		forget func(context.Context, time.Time) (int64, error)
	}{
		{"sessions", rows.ForgetEdgeSessionsBefore},
		{"tokens", rows.ForgetEdgeTokensBefore},
		{"application keys", rows.ForgetApplicationKeysBefore},
	} {
		n, err := kind.forget(ctx, before)
		switch {
		case err != nil:
			log.Warn("the edge's old "+kind.what+" could not be forgotten", "error", err)
		case n > 0:
			log.Info("forgot the edge's old "+kind.what, "count", n)
		}
	}
}
