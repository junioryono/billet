package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspacectl"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// openSecretsBound bounds opening one workspace's set: every value under its scope's
// data key, a key service asked at most once per scope by the ring's own cache.
const openSecretsBound = 20 * time.Second

// workspaceSecretSets opens each workspace's secrets for the controller's deliveries
// (#1008, ADR-043): the union the ledger resolves, every value opened under its scope's
// data key, outside any transaction.
type workspaceSecretSets struct {
	cfg        *config.Config
	deployment string
	a          *alloc.Allocator
	log        *slog.Logger

	// refused is each value recorded as not opening, by its id and version, so a value
	// that never will is recorded once, not at every delivery.
	mu      sync.Mutex
	refused map[string]bool
}

var _ workspacectl.SecretSets = (*workspaceSecretSets)(nil)

// newWorkspaceSecretSets is the controller's opener of workspaces' secrets.
func newWorkspaceSecretSets(cfg *config.Config, deployment string, a *alloc.Allocator) *workspaceSecretSets {
	return &workspaceSecretSets{cfg: cfg, deployment: deployment, a: a, log: slog.Default(), refused: map[string]bool{}}
}

// OpenWorkspaceSecrets is the workspace's union, every value opened. A value proved not
// to open under its scope's data key (sealing.ErrWrongKey: its key replaced or shredded)
// is left out, never replaced by a wider scope's, and recorded refused; any other failure
// to open is could-not-tell, and the whole set is.
func (s *workspaceSecretSets) OpenWorkspaceSecrets(ctx context.Context, workspaceID string) (
	[]workspacesecret.Delivered, error,
) {
	// BOUNDED WHOLE: a key service slow to answer makes this one set could-not-tell, never
	// the pass that renews every other workspace's token wait on it.
	ctx, cancel := context.WithTimeout(ctx, openSecretsBound)
	defer cancel()

	union, err := s.a.ResolveWorkspaceSecrets(ctx, workspaceID)
	if err != nil {
		return nil, err
	}

	if len(union.Secrets) == 0 {
		return nil, nil
	}

	ring := SealingRing(ctx, s.cfg, s.deployment, s.a)
	out := make([]workspacesecret.Delivered, 0, len(union.Secrets))

	for i := range union.Secrets {
		sec := &union.Secrets[i]
		dk := alloc.DataKey{ID: sec.DataKeyID, Domain: string(sealing.DomainWorkspaceSecrets),
			Owner: sec.Scope.SealingOwner(), KeyID: sec.KeyID, Wrapped: sec.Wrapped}

		v, err := ring.OpenValue(ctx, dataKeyPlace(dk), dk.Wrapped,
			SecretValuePlace(sec.ID, sec.Scope, sec.Target, sec.Name, sec.Version, sec.DataKeyID), sec.Sealed)
		if errors.Is(err, sealing.ErrWrongKey) {
			s.refuse(ctx, sec)

			continue
		}

		if err != nil {
			return nil, fmt.Errorf("open %s's value: %w", sec.Name, err)
		}

		plain := v.Reveal()
		out = append(out, workspacesecret.Delivered{Target: sec.Target, Name: sec.Name,
			Value: workspacesecret.NewValue(plain)})
		clear(plain)
	}

	return out, nil
}

// refuse records once that sec's value does not open, so it is delivered to nobody.
func (s *workspaceSecretSets) refuse(ctx context.Context, sec *alloc.SealedSecret) {
	key := fmt.Sprintf("%s/%d", sec.ID, sec.Version)

	s.mu.Lock()
	seen := s.refused[key]
	s.refused[key] = true
	s.mu.Unlock()

	if seen {
		return
	}

	why := "its value does not open under its scope's data key, so no workspace is delivered it"
	if err := s.a.RecordSecretRefusal(ctx, sec.Scope, sec.Target, sec.Name, "controller", why); err != nil {
		s.log.Warn("could not record a secret whose value does not open", "secret", sec.ID, "error", err)

		s.mu.Lock()
		delete(s.refused, key)
		s.mu.Unlock()
	}
}
