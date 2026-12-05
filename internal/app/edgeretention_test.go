package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// forgotRows records each kind's forget, and fails sessions' when told to.
type forgotRows struct {
	mu       sync.Mutex
	asked    map[string][]time.Time
	sessions error
}

func (f *forgotRows) note(kind string, before time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.asked == nil {
		f.asked = map[string][]time.Time{}
	}
	f.asked[kind] = append(f.asked[kind], before)
}

func (f *forgotRows) ForgetEdgeSessionsBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("sessions", before)

	return 0, f.sessions
}

func (f *forgotRows) ForgetEdgeTokensBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("tokens", before)

	return 1, nil
}

func (f *forgotRows) ForgetApplicationKeysBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("keys", before)

	return 2, nil
}

func (f *forgotRows) ForgetApplicationEventsBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("events", before)

	return 3, nil
}

func (f *forgotRows) ForgetWebhookDeliveriesBefore(_ context.Context, before time.Time) (int64, error) {
	f.note("deliveries", before)

	return 4, nil
}

// THE RETENTION FORGETS EVERY KIND THE EDGE KEEPS, WHEN IT STARTS AND EVERY HOUR,
// thirty days back (#1122): sessions, tokens and applications' keys; and an
// application's events and settled webhook deliveries a week back (#1028); a failure of
// one never keeping the others from theirs. The hour, the thirty days and the week are
// the policy's, written here apart from the constants they hold.
func TestTheEdgesRowsAreForgottenEveryHour(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		rows := &forgotRows{sessions: errors.New("ledger busy")}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		start := time.Now()
		go retainEdgeRows(ctx, rows, time.Now, slog.New(slog.DiscardHandler))

		time.Sleep(2*time.Hour + time.Second)
		synctest.Wait()

		rows.mu.Lock()
		defer rows.mu.Unlock()
		for kind, kept := range map[string]time.Duration{"sessions": 30 * 24 * time.Hour,
			"tokens": 30 * 24 * time.Hour, "keys": 30 * 24 * time.Hour, "events": 7 * 24 * time.Hour,
			"deliveries": 7 * 24 * time.Hour} {
			want := []time.Time{start.Add(-kept), start.Add(time.Hour - kept), start.Add(2*time.Hour - kept)}
			got := rows.asked[kind]
			if len(got) != 3 || !got[0].Equal(want[0]) || !got[1].Equal(want[1]) || !got[2].Equal(want[2]) {
				t.Errorf("the start and two hours forgot the %s before %v; want %v", kind, got, want)
			}
		}
	})
}

// THE RETENTION RUNS WHETHER OR NOT AN EDGE IS SERVED (#1122): a controller with
// no server.edge, and one whose edge fails to start (no way to sign in), each
// forget an application's key revoked longer ago than the retention, through
// ServeEdge itself.
func TestTheEdgesRetentionRunsWithoutAnEdge(t *testing.T) {
	t.Parallel()

	for name, edgeCfg := range map[string]*config.EdgeConfig{
		"no edge":                   nil,
		"an edge that cannot start": {Listen: "127.0.0.1:0", PublicURL: "http://127.0.0.1:7718"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			cfg := &config.Config{Server: &config.ServerConfig{Listen: "127.0.0.1:0",
				IdentityDir: ledgertest.Dir(t), MaxVCPU: 8, MaxMemory: 16 * config.GiB, Edge: edgeCfg}}
			host := Host{ServerAccess: noIdentityAccess, AuthorityLock: noIdentityAccess,
				Ready: func() error { return nil }, Status: func(string) error { return nil }, Out: io.Discard}
			cp, err := OpenControlPlane(ctx, cfg, host, nil, ControlPlaneOptions{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cp.Close() })

			// A KEY REVOKED LONG BEFORE THE RETENTION'S THIRTY DAYS.
			app, err := cp.allocator.CreateApplication(ctx, alloc.NewApplication{Name: "backend",
				Owner:    alloc.ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
				Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
				Ceilings: application.Quotas{Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 1},
				By:       "operator test"})
			if err != nil {
				t.Fatal(err)
			}
			key := func(secret string) alloc.ApplicationKey {
				sum := sha256.Sum256([]byte(secret))
				k, err := cp.allocator.CreateApplicationKey(ctx, alloc.NewApplicationKey{ApplicationID: app.ID,
					Hash: hex.EncodeToString(sum[:]), Prefix: "bak_abcdefgh", Scopes: []string{"browser:sessions"},
					By: "operator test"})
				if err != nil {
					t.Fatal(err)
				}

				return k
			}
			// ONE MADE AND REVOKED IN 2020, past the thirty days; one revoked now, and
			// one standing, which the retention keeps.
			k, recent, standing := key("bak_old"), key("bak_recent"), key("bak_standing")
			if _, err := cp.allocator.RevokeApplicationKey(ctx, recent.ID, alloc.ApplicationKeyRevoked,
				"operator test"); err != nil {
				t.Fatal(err)
			}
			if err := cp.db.Tx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE application_keys SET created_at = $1, revoked_at = $2,
					revoked_reason = 'revoked', revoked_by = 'operator test' WHERE key_id = $3`,
					"2020-01-01T00:00:00.000000000Z", "2020-01-02T00:00:00.000000000Z", k.ID)

				return err
			}); err != nil {
				t.Fatal(err)
			}

			ctl, err := cp.BecomeController(ctx, func() {})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ctl.Close() })
			served, err := ctl.ServeEdge(ctx, nil)
			if err != nil {
				t.Fatalf("ServeEdge: %v", err)
			}
			// NEITHER SERVES AN EDGE: no listener, the one with no block and the one
			// that could not start alike.
			if served.Addr() != nil {
				t.Fatalf("an edge listens at %v", served.Addr())
			}

			// OFF THE BUBBLE, A WALL-CLOCK BOUND IS A FAILURE GUARD, never the condition:
			// the key is gone once the retention's first pass ran.
			deadline := time.Now().Add(10 * time.Second)
			for {
				_, err := cp.allocator.ApplicationKey(ctx, k.ID)
				if errors.Is(err, alloc.ErrApplicationKeyNotFound) {
					for _, kept := range []string{recent.ID, standing.ID} {
						if _, err := cp.allocator.ApplicationKey(ctx, kept); err != nil {
							t.Errorf("the retention took key %s, within its thirty days: %v", kept, err)
						}
					}

					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("the key revoked in 2020 still reads as %v: the retention did not run", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
