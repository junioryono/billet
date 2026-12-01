package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// Workspace secrets (#1008) seal through internal/sealing (#1024): a value under its
// scope's data key in the workspace-secrets domain, bound to the declaration's id,
// target, name and version (workspacesecret.SealedFields), so a ciphertext moved to
// another row, another name or an older version does not open.

// sealAttempts bounds how often a value is sealed again after the declaration or its
// scope's data key moved while it was sealed.
const sealAttempts = 3

// SecretValuePlace is what a declaration's value is sealed for: the one place the
// sealer and every opener build from the leaf's sealed fields.
func SecretValuePlace(id string, scope workspacesecret.Scope, target workspacesecret.TargetKind, name string,
	version int64, dataKeyID string,
) sealing.ValuePlace {
	place := sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: scope.SealingOwner(),
		DataKeyID: dataKeyID}

	for _, f := range workspacesecret.SealedFields(id, target, name, version) {
		place.Fields = append(place.Fields, sealing.Field{Name: f.Name, Value: f.Value})
	}

	return place
}

// SealSecretValue seals v as the next version of a declaration's value under its
// scope's data key, made when the scope has none, and records it, answering the
// version written. The value is held to its target's bounds before anything is
// sealed, and sealed before the ledger's transaction begins: a declaration or a data
// key that moved meanwhile is sealed again, at most sealAttempts times.
func SealSecretValue(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, id string,
	v workspacesecret.Value, by string,
) (int64, error) {
	if strings.TrimSpace(by) == "" {
		return 0, fmt.Errorf("%w: a value names who wrote it", alloc.ErrSecretRefused)
	}

	var last error

	for range sealAttempts {
		s, err := a.WorkspaceSecret(ctx, id)
		if err != nil {
			return 0, err
		}

		// NOTHING IS SEALED FOR A REMOVED DECLARATION, so no data key is made for it.
		if s.RemovedAt != "" {
			return 0, fmt.Errorf("%w: %s was removed at %s", alloc.ErrSecretNotFound, id, s.RemovedAt)
		}

		if s.Source != alloc.SecretFromBillet {
			return 0, fmt.Errorf("%w: %s's value comes from its reference, not from a write", alloc.ErrSecretRefused,
				s.Name)
		}

		if err := v.Check(s.Target); err != nil {
			return 0, fmt.Errorf("%w: %w", alloc.ErrSecretRefused, err)
		}

		dk, err := DataKeyFor(ctx, a, ring, sealing.DomainWorkspaceSecrets, s.Scope.SealingOwner())
		if err != nil {
			return 0, fmt.Errorf("the data key of %s: %w", s.Scope, err)
		}

		next := s.Version + 1

		plain := v.Reveal()
		held := sealing.NewValue(plain)
		clear(plain)

		sealed, err := ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped,
			SecretValuePlace(s.ID, s.Scope, s.Target, s.Name, next, dk.ID), held)
		if err != nil {
			return 0, fmt.Errorf("seal %s's value: %w", s.Name, err)
		}

		err = a.PutSecretValue(ctx, alloc.SealedValue{SecretID: s.ID, Scope: s.Scope, Target: s.Target, Name: s.Name,
			PriorVersion: s.Version, Version: next, DataKeyID: dk.ID, Sealed: sealed}, by)

		switch {
		case err == nil:
			return next, nil
		case !errors.Is(err, alloc.ErrSecretValueMoved):
			return 0, err
		}

		last = err
	}

	return 0, fmt.Errorf("%s moved %d times while its value was sealed: %w", id, sealAttempts, last)
}
