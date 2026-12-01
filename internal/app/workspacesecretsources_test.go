package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/onepassword"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspacesecret"
)

const (
	opVault = "abcdefghijklmnopqrstuvwxyz"
	opItem  = "0123456789abcdefghijklmnop"
)

func opRef(field string) string { return "op://" + opVault + "/" + opItem + "/" + field }

// fakeSource stands for 1Password: what each reference holds, or the error reading
// it answers, and every token a read was made with.
type fakeSource struct {
	values map[string]string
	errs   map[string]error
	tokens []string
}

func (f *fakeSource) Read(_ context.Context, tok onepassword.Token, ref onepassword.Reference) ([]byte, error) {
	f.tokens = append(f.tokens, tok.Reveal())

	if err := f.errs[ref.String()]; err != nil {
		return nil, err
	}

	v, ok := f.values[ref.String()]
	if !ok {
		return nil, onepassword.ErrUnread
	}

	return []byte(v), nil
}

func opToken(t *testing.T, s string) onepassword.Token {
	t.Helper()

	tok, err := onepassword.NewToken(s)
	if err != nil {
		t.Fatal(err)
	}

	return tok
}

// sourceLedger is a ledger with a sealing key, its ring, and a 1Password source at
// secretScope registered with token ops_first.
func sourceLedger(t *testing.T) (*alloc.Allocator, sealing.Ring, *state.DB, alloc.WorkspaceSecretSource) {
	t.Helper()

	a, cfg, db := secretsLedger(t)

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)

	src, err := RegisterSecretSource(t.Context(), a, ring, secretScope, "vault", opToken(t, "ops_first"), "test")
	if err != nil {
		t.Fatalf("RegisterSecretSource: %v", err)
	}

	return a, ring, db, src
}

func declareReference(t *testing.T, a *alloc.Allocator, src alloc.WorkspaceSecretSource, name, ref string,
) alloc.WorkspaceSecret {
	t.Helper()

	s, err := DeclareSecretReference(t.Context(), a, alloc.DeclareSecretRequest{Scope: src.Scope,
		ScopeName: "acme/test", Target: workspacesecret.TargetEnv, Name: name, SourceID: src.ID, Reference: ref,
		By: "test"})
	if err != nil {
		t.Fatalf("DeclareSecretReference %s: %v", name, err)
	}

	return s
}

// openRow opens what the ledger holds for a declaration, at the version it holds.
func openRow(t *testing.T, a *alloc.Allocator, ring sealing.Ring, db *state.DB, s alloc.WorkspaceSecret) (string,
	int64,
) {
	t.Helper()

	sealed, dataKeyID, version := sealedRow(t, db, s.ID)

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), s.Scope.SealingOwner())
	if err != nil {
		t.Fatal(err)
	}

	v, err := ring.OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
		SecretValuePlace(s.ID, s.Scope, s.Target, s.Name, version, dataKeyID), sealed)
	if err != nil {
		t.Fatalf("open %s at version %d: %v", s.Name, version, err)
	}

	return string(v.Reveal()), version
}

// A SYNC READS EVERY REFERENCE WITH ITS SOURCE'S TOKEN AND RECORDS EVERY VALUE, each
// opening at its declaration's place; read again unchanged, nothing moves; one that
// changed is its declaration's next version.
func TestASyncReadsEveryReferenceWithItsSourcesToken(t *testing.T) {
	a, ring, db, src := sourceLedger(t)

	first := declareReference(t, a, src, "FIRST", opRef("first"))
	second := declareReference(t, a, src, "SECOND", opRef("second"))

	op := &fakeSource{values: map[string]string{opRef("first"): "first's", opRef("second"): "second's"}}

	report, err := SyncSecretSource(t.Context(), a, ring, op, src.ID, "operator test")
	if err != nil || report.Read != 2 || report.Changed != 2 {
		t.Fatalf("SyncSecretSource = %+v, %v; want 2 read and 2 changed", report, err)
	}

	if len(op.tokens) != 2 || op.tokens[0] != "ops_first" || op.tokens[1] != "ops_first" {
		t.Errorf("op read with %d tokens, want the source's own each time", len(op.tokens))
	}

	if got, v := openRow(t, a, ring, db, first); got != "first's" || v != 1 {
		t.Errorf("FIRST holds %q at version %d", got, v)
	}

	if report, err := SyncSecretSource(t.Context(), a, ring, op, src.ID, "test"); err != nil || report.Changed != 0 {
		t.Errorf("a sync of nothing new = %+v, %v; want nothing changed", report, err)
	}

	op.values[opRef("second")] = "second's, rotated"

	if report, err := SyncSecretSource(t.Context(), a, ring, op, src.ID, "test"); err != nil || report.Changed != 1 {
		t.Fatalf("a sync of one change = %+v, %v", report, err)
	}

	if got, v := openRow(t, a, ring, db, second); got != "second's, rotated" || v != 2 {
		t.Errorf("SECOND holds %q at version %d, want the rotated value at 2", got, v)
	}

	if _, v := openRow(t, a, ring, db, first); v != 1 {
		t.Errorf("an unchanged FIRST moved to version %d", v)
	}

	back, err := a.WorkspaceSecretSource(t.Context(), src.ID)
	if err != nil || back.SyncState != alloc.SourceSynced {
		t.Errorf("the source after its syncs: %+v, %v", back, err)
	}
}

// A SYNC THAT CANNOT READ EVERY VALUE KEEPS THEM ALL, STALE, writes none, and says
// why in billet's own words: never a word op wrote, never a value.
func TestASyncThatCannotReadEveryValueKeepsThemAllStale(t *testing.T) {
	for name, c := range map[string]struct {
		errs   map[string]error
		values map[string]string
		want   string
	}{
		"op could not read": {errs: map[string]error{opRef("second"): errors.New("[ERROR] the-secret-word")},
			want: "the source's CLI read no value"},
		"past the bound":    {errs: map[string]error{opRef("second"): onepassword.ErrTooLarge}, want: "past the bound"},
		"not a target's":    {values: map[string]string{opRef("second"): "a\x00b"}, want: "not one its target holds"},
		"absent from vault": {values: map[string]string{}, want: "the source's CLI read no value"},
	} {
		t.Run(name, func(t *testing.T) {
			a, ring, db, src := sourceLedger(t)
			first := declareReference(t, a, src, "FIRST", opRef("first"))
			second := declareReference(t, a, src, "SECOND", opRef("second"))

			op := &fakeSource{values: map[string]string{opRef("first"): "v1", opRef("second"): "v2"}}
			if _, err := SyncSecretSource(t.Context(), a, ring, op, src.ID, "test"); err != nil {
				t.Fatalf("the first sync: %v", err)
			}

			op.values[opRef("first")] = "v1, rotated"
			op.errs = c.errs

			for k, v := range c.values {
				op.values[k] = v
			}

			if len(c.values) == 0 && c.errs == nil {
				delete(op.values, opRef("second"))
			}

			_, err := SyncSecretSource(t.Context(), a, ring, op, src.ID, "test")
			if !errors.Is(err, ErrSyncFailed) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("a sync that could not read: %v, want ErrSyncFailed saying %q", err, c.want)
			}

			if strings.Contains(err.Error(), "secret-word") || strings.Contains(err.Error(), "v1") {
				t.Errorf("the error quotes op or a value: %v", err)
			}

			// NOTHING WRITTEN, not even the value it could read.
			for _, s := range []alloc.WorkspaceSecret{first, second} {
				got, v := openRow(t, a, ring, db, s)
				if v != 1 || got == "v1, rotated" {
					t.Errorf("%s holds %q at version %d after a failed sync, want its last good value", s.Name, got, v)
				}

				back, err := a.WorkspaceSecret(t.Context(), s.ID)
				if err != nil || back.ValueState != alloc.SecretStale || !strings.Contains(back.StaleReason, c.want) {
					t.Errorf("%s after a failed sync: %+v, %v; want stale with the reason", s.Name, back, err)
				}
			}

			back, err := a.WorkspaceSecretSource(t.Context(), src.ID)
			if err != nil || back.SyncState != alloc.SourceStale {
				t.Errorf("the source after a failed sync: %+v, %v", back, err)
			}
		})
	}
}

// A TOKEN NEVER OPENS AS A VALUE, NOR A VALUE AS A TOKEN, though both are sealed under
// the scope's one data key.
func TestATokenNeverOpensAsAValueNorAValueAsAToken(t *testing.T) {
	a, ring, db, src := sourceLedger(t)
	s := declareReference(t, a, src, "API_KEY", opRef("credential"))

	if _, err := SyncSecretSource(t.Context(), a, ring, &fakeSource{values: map[string]string{
		opRef("credential"): "v",
	}}, src.ID, "test"); err != nil {
		t.Fatal(err)
	}

	snap, err := a.ReadSourceForSync(t.Context(), src.ID)
	if err != nil {
		t.Fatal(err)
	}

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), secretScope.SealingOwner())
	if err != nil {
		t.Fatal(err)
	}

	if v, err := ring.OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
		SourceTokenPlace(src.ID, secretScope, 1, dk.ID), snap.Token.Sealed); err != nil || string(v.Reveal()) != "ops_first" {
		t.Fatalf("the token at its own place: %v", err)
	}

	for what, id := range map[string]string{"its source's id": src.ID, "the declaration's id": s.ID} {
		if _, err := ring.OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
			SecretValuePlace(id, secretScope, workspacesecret.TargetEnv, "API_KEY", 1, dk.ID),
			snap.Token.Sealed); !errors.Is(err, sealing.ErrWrongKey) {
			t.Errorf("the token as a value at %s: %v, want ErrWrongKey", what, err)
		}
	}

	if _, err := ring.OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
		SourceTokenPlace(src.ID, secretScope, 2, dk.ID), snap.Token.Sealed); !errors.Is(err, sealing.ErrWrongKey) {
		t.Errorf("the token as its next version: %v, want ErrWrongKey", err)
	}

	sealed, _, _ := sealedRow(t, db, s.ID)
	for what, id := range map[string]string{"its source's id": src.ID, "the declaration's id": s.ID} {
		if _, err := ring.OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
			SourceTokenPlace(id, secretScope, 1, dk.ID), sealed); !errors.Is(err, sealing.ErrWrongKey) {
			t.Errorf("a value as the token at %s: %v, want ErrWrongKey", what, err)
		}
	}
}

// A REPLACED TOKEN IS WHAT THE NEXT SYNC READS WITH.
func TestAReplacedTokenIsWhatTheNextSyncReadsWith(t *testing.T) {
	a, ring, _, src := sourceLedger(t)
	declareReference(t, a, src, "API_KEY", opRef("credential"))

	version, err := ReplaceSecretSourceToken(t.Context(), a, ring, src.ID, opToken(t, "ops_second"), "test")
	if err != nil || version != 2 {
		t.Fatalf("ReplaceSecretSourceToken = %d, %v", version, err)
	}

	op := &fakeSource{values: map[string]string{opRef("credential"): "v"}}
	if _, err := SyncSecretSource(t.Context(), a, ring, op, src.ID, "test"); err != nil {
		t.Fatal(err)
	}

	if len(op.tokens) != 1 || op.tokens[0] != "ops_second" {
		t.Errorf("the sync read with %d tokens, want the replacement", len(op.tokens))
	}
}

// A REFERENCE IS HELD TO ITS SOURCE'S GRAMMAR before the store's rules, and recorded
// as that grammar writes it; no value is ever written for it but by a sync.
func TestAReferenceIsHeldToItsSourcesGrammar(t *testing.T) {
	a, ring, _, src := sourceLedger(t)

	for _, ref := range []string{"op://Vault/Item/credential", "op://" + opVault + "/" + opItem + "/a/b",
		"https://example.com", ""} {
		if _, err := DeclareSecretReference(t.Context(), a, alloc.DeclareSecretRequest{Scope: secretScope,
			ScopeName: "acme/test", Target: workspacesecret.TargetEnv, Name: "API_KEY", SourceID: src.ID,
			Reference: ref, By: "test"}); !errors.Is(err, alloc.ErrSecretRefused) {
			t.Errorf("%q: %v, want ErrSecretRefused", ref, err)
		}
	}

	s := declareReference(t, a, src, "API_KEY", opRef("credential"))
	if s.Reference != opRef("credential") || s.Source != alloc.SecretFromReference {
		t.Errorf("the reference was recorded as %+v", s)
	}

	if _, err := SealSecretValue(t.Context(), a, ring, s.ID, workspacesecret.NewValue([]byte("v")),
		"test"); !errors.Is(err, alloc.ErrSecretRefused) {
		t.Errorf("a written value for a reference: %v, want ErrSecretRefused", err)
	}
}

// A SOURCE IS REFUSED BEFORE ANY DATA KEY IS MADE when its scope, name or token is
// not one the store records.
func TestARefusedSourceMakesNoDataKey(t *testing.T) {
	a, cfg, _ := secretsLedger(t)

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatal(err)
	}

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)

	for what, c := range map[string]struct {
		scope workspacesecret.Scope
		name  string
		tok   onepassword.Token
	}{
		"no token":   {secretScope, "vault", onepassword.Token{}},
		"a bad name": {secretScope, "Vault!", opToken(t, "ops_x")},
		"no scope":   {workspacesecret.Scope{}, "vault", opToken(t, "ops_x")},
	} {
		if _, err := RegisterSecretSource(t.Context(), a, ring, c.scope, c.name, c.tok, "test"); !errors.Is(err,
			alloc.ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", what, err)
		}
	}

	if _, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets),
		secretScope.SealingOwner()); !errors.Is(err, alloc.ErrNoDataKey) {
		t.Errorf("a refused source made the scope's data key: %v", err)
	}
}
