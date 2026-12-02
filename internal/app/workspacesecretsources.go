package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/onepassword"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// A workspace secret's outside source (#1008, ADR-043): a scope's 1Password service
// account token, sealed under the scope's data key bound to the source's id and the
// token's version (workspacesecret.SourceTokenFields), and the sync that reads every
// value the scope's references name through `op` and records them whole or not at
// all. Nothing here runs in a ledger transaction: every key is used, and every read
// of 1Password made, before alloc records what they gave.

// SourceTokenPlace is what a source's token is sealed for.
func SourceTokenPlace(sourceID string, scope workspacesecret.Scope, version int64, dataKeyID string,
) sealing.ValuePlace {
	place := sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: scope.SealingOwner(),
		DataKeyID: dataKeyID}

	for _, f := range workspacesecret.SourceTokenFields(sourceID, version) {
		place.Fields = append(place.Fields, sealing.Field{Name: f.Name, Value: f.Value})
	}

	return place
}

// sealSourceToken seals tok as source id's token after prior, under scope's data
// key, made when the scope has none.
func sealSourceToken(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, scope workspacesecret.Scope,
	id string, prior int64, tok onepassword.Token,
) (alloc.SealedSourceToken, error) {
	dk, err := DataKeyFor(ctx, a, ring, sealing.DomainWorkspaceSecrets, scope.SealingOwner())
	if err != nil {
		return alloc.SealedSourceToken{}, fmt.Errorf("the data key of %s: %w", scope, err)
	}

	held := sealing.NewValue([]byte(tok.Reveal()))

	sealed, err := ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped, SourceTokenPlace(id, scope, prior+1, dk.ID), held)
	if err != nil {
		return alloc.SealedSourceToken{}, fmt.Errorf("seal the source's token: %w", err)
	}

	return alloc.SealedSourceToken{SourceID: id, Scope: scope, PriorVersion: prior, Version: prior + 1,
		DataKeyID: dk.ID, Sealed: sealed}, nil
}

// RegisterSecretSource registers a 1Password source at scope under name, its token
// sealed before the transaction that records it, sealed again when the scope's data
// key moved meanwhile.
func RegisterSecretSource(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, scope workspacesecret.Scope,
	name string, tok onepassword.Token, by string,
) (alloc.WorkspaceSecretSource, error) {
	if tok.Reveal() == "" {
		return alloc.WorkspaceSecretSource{}, fmt.Errorf("%w: %w", alloc.ErrSecretRefused, onepassword.ErrBadToken)
	}

	// REFUSED BEFORE ANY DATA KEY IS MADE for a scope or a name the store refuses,
	// by the store's own rule.
	if err := alloc.CheckSourceScope(scope); err != nil {
		return alloc.WorkspaceSecretSource{}, err
	}

	if !alloc.SourceName(name) || strings.TrimSpace(by) == "" {
		return alloc.WorkspaceSecretSource{}, fmt.Errorf("%w: a source has a name of lowercase letters, digits and "+
			"hyphens, and names who registered it", alloc.ErrSecretRefused)
	}

	id, err := newSourceID()
	if err != nil {
		return alloc.WorkspaceSecretSource{}, err
	}

	var last error

	for range sealAttempts {
		sealed, err := sealSourceToken(ctx, a, ring, scope, id, 0, tok)
		if err != nil {
			return alloc.WorkspaceSecretSource{}, err
		}

		s, err := a.RegisterSource(ctx, alloc.RegisterSourceRequest{Kind: alloc.SourceOnePassword, Name: name,
			Token: sealed, By: by})

		switch {
		case err == nil:
			return s, nil
		case !errors.Is(err, alloc.ErrSecretValueMoved):
			return alloc.WorkspaceSecretSource{}, err
		}

		last = err
	}

	return alloc.WorkspaceSecretSource{}, fmt.Errorf("%s's data key moved %d times while the token was sealed: %w",
		scope, sealAttempts, last)
}

// ReplaceSecretSourceToken seals tok as a standing source's next token and records
// it, sealed again when the source's token or its scope's data key moved meanwhile.
func ReplaceSecretSourceToken(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, id string,
	tok onepassword.Token, by string,
) (int64, error) {
	if tok.Reveal() == "" {
		return 0, fmt.Errorf("%w: %w", alloc.ErrSecretRefused, onepassword.ErrBadToken)
	}

	var last error

	for range sealAttempts {
		s, err := a.WorkspaceSecretSource(ctx, id)
		if err != nil {
			return 0, err
		}

		if s.RemovedAt != "" {
			return 0, fmt.Errorf("%w: %s was removed at %s", alloc.ErrSourceNotFound, id, s.RemovedAt)
		}

		sealed, err := sealSourceToken(ctx, a, ring, s.Scope, s.ID, s.TokenVersion, tok)
		if err != nil {
			return 0, err
		}

		err = a.ReplaceSourceToken(ctx, sealed, by)

		switch {
		case err == nil:
			return sealed.Version, nil
		case !errors.Is(err, alloc.ErrSecretValueMoved) && !errors.Is(err, alloc.ErrSourceMoved):
			return 0, err
		}

		last = err
	}

	return 0, fmt.Errorf("source %s moved %d times while its token was sealed: %w", id, sealAttempts, last)
}

func newSourceID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("a source's id: %w", err)
	}

	return hex.EncodeToString(b), nil
}

// CheckSecretReference refuses a reference that is not one its source's kind reads:
// for 1Password, billet's grammar of op:// by vault and item id
// (onepassword.ParseReference), answering it as that grammar writes it.
func CheckSecretReference(kind alloc.SourceKind, ref string) (string, error) {
	if kind != alloc.SourceOnePassword {
		return "", fmt.Errorf("%w: %q is not a kind of source", alloc.ErrSecretRefused, kind)
	}

	r, err := onepassword.ParseReference(ref)
	if err != nil {
		return "", fmt.Errorf("%w: %w", alloc.ErrSecretRefused, err)
	}

	return r.String(), nil
}

// DeclareSecretReference declares a value read from a source: the reference held to
// the source's grammar before the store's own rules, which hold the source to the
// declaration's scope.
func DeclareSecretReference(ctx context.Context, a *alloc.Allocator, req alloc.DeclareSecretRequest,
) (alloc.WorkspaceSecret, error) {
	src, err := a.WorkspaceSecretSource(ctx, req.SourceID)
	if err != nil {
		return alloc.WorkspaceSecret{}, err
	}

	ref, err := CheckSecretReference(src.Kind, req.Reference)
	if err != nil {
		return alloc.WorkspaceSecret{}, err
	}

	req.Source, req.Reference = alloc.SecretFromReference, ref

	return a.DeclareSecret(ctx, req)
}

// SourceReader reads one reference with a source's token: onepassword.Runner's Read.
type SourceReader interface {
	Read(ctx context.Context, tok onepassword.Token, ref onepassword.Reference) ([]byte, error)
}

// SyncReport is what a sync read and recorded: the source as the sync read it, how
// many values it read, and how many of them it recorded changed.
type SyncReport struct {
	Source  alloc.WorkspaceSecretSource
	Read    int
	Changed int
}

// ErrSyncFailed is a sync that could not read every value: recorded stale, every
// value kept.
var ErrSyncFailed = errors.New("the sync could not read every value; every value is kept, and stale")

// SyncSecretSource reads every value a source's declarations reference with its
// token and records them whole: each value that changed sealed as its declaration's
// next version, each unchanged one current again. A sync that cannot read every
// value, or whose token does not open, records the source stale with a reason in
// billet's own words, keeps every value and writes none (ErrSyncFailed). A sync whose
// source moved while it read (its token, its declarations or a newer outcome) is not
// recorded at all (ErrSourceMoved), and is run again.
func SyncSecretSource(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, r SourceReader, id, by string,
) (SyncReport, error) {
	if strings.TrimSpace(by) == "" {
		return SyncReport{}, fmt.Errorf("%w: a sync names who ran it", alloc.ErrSecretRefused)
	}

	snap, err := a.ReadSourceForSync(ctx, id)
	if err != nil {
		return SyncReport{}, err
	}

	report := SyncReport{Source: snap.Source}

	synced, read, failure, err := readSource(ctx, a, ring, r, snap, by)
	report.Read = read

	if err != nil {
		return report, err
	}

	if failure != nil {
		// THE WORDS OF THE FAILURE THIS SYNC RECORDED, never the source's reason read
		// again afterwards, which another sync may have written since.
		words, err := a.RecordSyncFailure(ctx, *failure, by)
		if err != nil {
			return report, fmt.Errorf("record source %s's failed sync: %w", snap.Source.Name, err)
		}

		return report, fmt.Errorf("%w: %s", ErrSyncFailed, words)
	}

	if err := a.RecordSync(ctx, synced); err != nil {
		return report, err
	}

	report.Changed = len(synced.Changed)

	return report, nil
}

// readSource reads every reference snap holds and seals each changed value,
// answering the sync to record and how many values it read, or why, in billet's
// closed set of failures, it could not: never a word op wrote, and never a value.
func readSource(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, r SourceReader,
	snap alloc.SourceSnapshot, by string,
) (alloc.SyncedSource, int, *alloc.FailedSync, error) {
	out := alloc.SyncedSource{SourceID: snap.Source.ID, Revision: snap.Source.Revision,
		DataKeyID: snap.Token.DataKeyID, By: by}

	read := 0

	fail := func(f alloc.SyncFailure, secretID string) (alloc.SyncedSource, int, *alloc.FailedSync, error) {
		failed := &alloc.FailedSync{SourceID: snap.Source.ID, Revision: snap.Source.Revision, Failure: f,
			SecretID: secretID}

		if f != alloc.SyncTokenUnopened {
			failed.DataKeyID = snap.Token.DataKeyID
		}

		return out, read, failed, nil
	}

	if snap.Source.Kind != alloc.SourceOnePassword {
		return out, read, nil, fmt.Errorf("%w: %q is not a kind of source billet reads", alloc.ErrSecretRefused,
			snap.Source.Kind)
	}

	dk, err := a.ExistingDataKey(ctx, string(sealing.DomainWorkspaceSecrets), snap.Source.Scope.SealingOwner())

	switch {
	case errors.Is(err, alloc.ErrNoDataKey) || err == nil && dk.ID != snap.Token.DataKeyID:
		return fail(alloc.SyncTokenUnopened, "")
	case err != nil:
		return out, read, nil, fmt.Errorf("the data key of %s: %w", snap.Source.Scope, err)
	}

	tok, opened, err := openSourceToken(ctx, ring, dk, snap)
	if err != nil {
		return out, read, nil, err
	}

	if !opened {
		return fail(alloc.SyncTokenUnopened, "")
	}

	for i := range snap.Declarations {
		d := &snap.Declarations[i]

		ref, err := onepassword.ParseReference(d.Reference)
		if err != nil {
			return fail(alloc.SyncBadReference, d.SecretID)
		}

		raw, err := r.Read(ctx, tok, ref)

		switch {
		case ctx.Err() != nil:
			clear(raw)

			return out, read, nil, ctx.Err()
		case errors.Is(err, onepassword.ErrBadRunner), errors.Is(err, onepassword.ErrUntrustedOp),
			errors.Is(err, onepassword.ErrOpNotRun):
			// 1PASSWORD WAS NEVER ASKED: the op this host named is the operator's to
			// fix, and says nothing of the source, so nothing is recorded against it.
			return out, read, nil, err
		case errors.Is(err, onepassword.ErrTooLarge):
			return fail(alloc.SyncTooLarge, d.SecretID)
		case err != nil:
			// ANYTHING BUT A VALUE COULD NOT TELL, never an absence: the value is kept.
			return fail(alloc.SyncUnread, d.SecretID)
		}

		read++

		// THE SOURCE'S OWN TOKEN IS NEVER A WORKSPACE'S VALUE: a reference to an item that
		// holds a copy of it (a backup of the token) would otherwise seal the bearer that
		// reads the vault for delivery into every workspace that receives the secret. The
		// whole sync fails, its values kept, and the reason names the declaration.
		bearer := tok.Reveal()
		holdsToken := bearer != "" && bytes.Contains(raw, []byte(bearer))

		if holdsToken {
			clear(raw)

			return fail(alloc.SyncHoldsToken, d.SecretID)
		}

		v := workspacesecret.NewValue(raw)
		clear(raw)

		if err := v.Check(d.Target); err != nil {
			return fail(alloc.SyncNotTargets, d.SecretID)
		}

		same, err := sameAsCurrent(ctx, a, ring, dk, d, v)
		if err != nil {
			return out, read, nil, err
		}

		if same {
			out.Unchanged = append(out.Unchanged, alloc.UnchangedValue{SecretID: d.SecretID, Version: d.Version})

			continue
		}

		next := d.Version + 1

		plain := v.Reveal()
		held := sealing.NewValue(plain)
		clear(plain)

		sealed, err := ring.SealValue(ctx, dataKeyPlace(dk), dk.Wrapped,
			SecretValuePlace(d.SecretID, d.Scope, d.Target, d.Name, next, dk.ID), held)
		if err != nil {
			return out, read, nil, fmt.Errorf("seal %s's value: %w", d.Name, err)
		}

		out.Changed = append(out.Changed, alloc.SealedValue{SecretID: d.SecretID, Scope: d.Scope, Target: d.Target,
			Name: d.Name, PriorVersion: d.Version, Version: next, DataKeyID: dk.ID, Sealed: sealed})
	}

	return out, read, nil, nil
}

// openSourceToken opens a source's token, answering whether it opened: a token
// proved not to open there (sealing.ErrWrongKey) is one billet cannot read with,
// never an empty one; any other error could not tell, and is answered as one.
func openSourceToken(ctx context.Context, ring sealing.Ring, dk alloc.DataKey, snap alloc.SourceSnapshot,
) (onepassword.Token, bool, error) {
	v, err := ring.OpenValue(ctx, dataKeyPlace(dk), dk.Wrapped,
		SourceTokenPlace(snap.Source.ID, snap.Source.Scope, snap.Token.Version, snap.Token.DataKeyID), snap.Token.Sealed)
	if errors.Is(err, sealing.ErrWrongKey) {
		return onepassword.Token{}, false, nil
	}

	if err != nil {
		return onepassword.Token{}, false, fmt.Errorf("open source %s's token: %w", snap.Source.Name, err)
	}

	plain := v.Reveal()
	defer clear(plain)

	tok, err := onepassword.NewToken(string(plain))
	if err != nil {
		return onepassword.Token{}, false, nil
	}

	return tok, true, nil
}

// sameAsCurrent reports whether v is the value d holds now, read one value at a time
// at the version the snapshot holds. A value proved not to open there
// (sealing.ErrWrongKey), one that has moved, or none yet is not the same: what was
// read is sealed as the next version, and a version that moved is refused when the
// sync is recorded. Any other error could not tell, and is answered, so a key
// service's hiccup never makes an unchanged value a new version.
func sameAsCurrent(ctx context.Context, a *alloc.Allocator, ring sealing.Ring, dk alloc.DataKey,
	d *alloc.SourceDeclaration, v workspacesecret.Value,
) (bool, error) {
	if d.ValueState == alloc.SecretUnset || d.DataKeyID != dk.ID {
		return false, nil
	}

	version, dataKeyID, sealed, _, err := a.SealedSecretValue(ctx, d.SecretID)
	if errors.Is(err, alloc.ErrSecretNotFound) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	if version != d.Version || dataKeyID != dk.ID || sealed == "" {
		return false, nil
	}

	cur, err := ring.OpenValue(ctx, dataKeyPlace(dk), dk.Wrapped,
		SecretValuePlace(d.SecretID, d.Scope, d.Target, d.Name, version, dataKeyID), sealed)
	if errors.Is(err, sealing.ErrWrongKey) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("open %s's value: %w", d.Name, err)
	}

	have, want := cur.Reveal(), v.Reveal()
	defer clear(have)
	defer clear(want)

	return bytes.Equal(have, want), nil
}
