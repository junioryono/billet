package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// secretsLedger is a fresh ledger, the allocator over it, a config naming an identity
// directory, and the database for what a test stages as a ledger writer would.
func secretsLedger(t *testing.T) (*alloc.Allocator, *config.Config, *state.DB) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	return a, &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}, db
}

var secretScope = workspacesecret.Repository(7777)

func declareSecret(t *testing.T, a *alloc.Allocator, req alloc.DeclareSecretRequest) alloc.WorkspaceSecret {
	t.Helper()

	if req.Scope.Kind == "" {
		req.Scope = secretScope
	}

	if req.Scope.Kind == workspacesecret.ScopeRepository && req.ScopeName == "" {
		req.ScopeName = "acme/test"
	}

	if req.Target == "" {
		req.Target = workspacesecret.TargetEnv
	}

	if req.By == "" {
		req.By = "test"
	}

	s, err := a.DeclareSecret(t.Context(), req)
	if err != nil {
		t.Fatalf("DeclareSecret: %v", err)
	}

	return s
}

// sealedRow is what the ledger holds of a declaration's value.
func sealedRow(t *testing.T, db *state.DB, id string) (string, string, int64) {
	t.Helper()

	var (
		sealed, dataKeyID string
		version           int64
	)

	if err := db.View(t.Context(), func(q state.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT sealed, data_key_id, version FROM workspace_secrets WHERE id = $1`,
			id).Scan(&sealed, &dataKeyID, &version)
	}); err != nil {
		t.Fatalf("read the sealed value: %v", err)
	}

	return sealed, dataKeyID, version
}

// A VALUE IS SEALED FOR ITS DECLARATION, its version and its scope's data key, and
// opens only there: as another version, another name or another declaration, it does
// not open.
func TestASecretValueIsSealedForItsDeclarationAndOpensOnlyThere(t *testing.T) {
	a, cfg, db := secretsLedger(t)

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)
	s := declareSecret(t, a, alloc.DeclareSecretRequest{Name: "API_KEY"})
	other := declareSecret(t, a, alloc.DeclareSecretRequest{Name: "OTHER"})

	const value = "the-secret-value"

	version, err := SealSecretValue(t.Context(), a, ring, s.ID, workspacesecret.NewValue([]byte(value)), "test")
	if err != nil || version != 1 {
		t.Fatalf("SealSecretValue = %d, %v", version, err)
	}

	sealed, dataKeyID, stored := sealedRow(t, db, s.ID)
	if stored != 1 || strings.Contains(sealed, value) {
		t.Fatalf("the ledger holds version %d and %q", stored, sealed)
	}

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), secretScope.SealingOwner())
	if err != nil || dk.ID != dataKeyID {
		t.Fatalf("the scope's data key: %+v, %v; the value names %s", dk, err, dataKeyID)
	}

	open := func(id string, target workspacesecret.TargetKind, name string, version int64) (string, error) {
		v, err := ring.OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
			SecretValuePlace(id, secretScope, target, name, version, dk.ID), sealed)

		return string(v.Reveal()), err
	}

	if got, err := open(s.ID, workspacesecret.TargetEnv, s.Name, 1); err != nil || got != value {
		t.Errorf("the value at its own place: %q, %v", got, err)
	}

	// EACH FIELD ALONE: a declaration removed and declared again under the same name is
	// another id, and a file of the same name another target.
	for what, place := range map[string]struct {
		id      string
		target  workspacesecret.TargetKind
		name    string
		version int64
	}{
		"another version":     {s.ID, workspacesecret.TargetEnv, s.Name, 2},
		"another name":        {s.ID, workspacesecret.TargetEnv, "OTHER", 1},
		"another declaration": {other.ID, workspacesecret.TargetEnv, s.Name, 1},
		"another target":      {s.ID, workspacesecret.TargetFile, s.Name, 1},
	} {
		if _, err := open(place.id, place.target, place.name, place.version); !errors.Is(err, sealing.ErrWrongKey) {
			t.Errorf("as %s: %v, want ErrWrongKey", what, err)
		}
	}
}

// A VALUE PAST ITS TARGET'S BOUND, OR FOR A DECLARATION WHOSE VALUE IS A REFERENCE'S,
// IS REFUSED BEFORE ANYTHING IS SEALED: no data key is made and no version written.
func TestASecretValueTheRulesRefuseIsNeverSealed(t *testing.T) {
	a, cfg, db := secretsLedger(t)

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)
	s := declareSecret(t, a, alloc.DeclareSecretRequest{Name: "API_KEY"})
	// THE REFERENCE IS ANOTHER SCOPE'S, whose source made its own data key.
	otherScope := workspacesecret.Repository(8888)

	src, err := RegisterSecretSource(t.Context(), a, ring, otherScope, "vault", opToken(t, "ops_x"), "test")
	if err != nil {
		t.Fatalf("RegisterSecretSource: %v", err)
	}

	ref := declareSecret(t, a, alloc.DeclareSecretRequest{Scope: otherScope, ScopeName: "acme/other",
		Name: "FROM_VAULT", Source: alloc.SecretFromReference, SourceID: src.ID, Reference: opRef("credential")})

	// ITS SCOPE'S DATA KEY SHREDDED, so a value sealed for it would make a new one: the
	// refusal is proved to come before anything is sealed, not from the store after.
	if err := a.ShredDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), otherScope.SealingOwner(),
		"test"); err != nil {
		t.Fatal(err)
	}

	big := workspacesecret.NewValue([]byte(strings.Repeat("x", workspacesecret.MaxEnvValue+1)))

	if _, err := SealSecretValue(t.Context(), a, ring, s.ID, big, "test"); !errors.Is(err, alloc.ErrSecretRefused) ||
		!errors.Is(err, workspacesecret.ErrValueTooLarge) {
		t.Errorf("a value past its bound: %v, want ErrSecretRefused and ErrValueTooLarge", err)
	}

	if _, err := SealSecretValue(t.Context(), a, ring, ref.ID, workspacesecret.NewValue([]byte("v")),
		"test"); !errors.Is(err, alloc.ErrSecretRefused) {
		t.Errorf("a written value for a reference: %v, want ErrSecretRefused", err)
	}

	for _, id := range []string{s.ID, ref.ID} {
		if _, _, version := sealedRow(t, db, id); version != 0 {
			t.Errorf("a refused value wrote version %d", version)
		}
	}

	for _, scope := range []workspacesecret.Scope{secretScope, otherScope} {
		if _, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets),
			scope.SealingOwner()); !errors.Is(err, alloc.ErrNoDataKey) {
			t.Errorf("a refused value made %s's data key: %v", scope, err)
		}
	}
}

// movingService is a key service that moves a declaration's version, as another
// writer would, the first time it is asked anything.
type movingService struct {
	sealing.KeyService

	once *sync.Once
	move func()
}

func (m movingService) NewDataKey(ctx context.Context, ref string, binding map[string]string) (sealing.Key, string,
	error,
) {
	m.once.Do(m.move)

	return m.KeyService.NewDataKey(ctx, ref, binding)
}

func (m movingService) Unwrap(ctx context.Context, ref, wrapped string, binding map[string]string) (sealing.Key,
	error,
) {
	m.once.Do(m.move)

	return m.KeyService.Unwrap(ctx, ref, wrapped, binding)
}

// A DECLARATION THAT MOVES WHILE ITS VALUE IS SEALED IS SEALED AGAIN against what holds
// now, and the value recorded is the one sealed for the version it is.
func TestASecretValueIsSealedAgainWhenItsDeclarationMoved(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg, db := secretsLedger(t)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test",
		nil); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	s := declareSecret(t, a, alloc.DeclareSecretRequest{Name: "API_KEY"})

	serviceKMS(t, movingService{KeyService: kms, once: &sync.Once{}, move: func() {
		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET version = version + 1 WHERE id = $1`,
				s.ID)

			return err
		}); err != nil {
			t.Errorf("move the declaration: %v", err)
		}
	}})

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)

	version, err := SealSecretValue(t.Context(), a, ring, s.ID, workspacesecret.NewValue([]byte("v")), "test")
	if err != nil || version != 2 {
		t.Fatalf("a value sealed while its declaration moved: version %d, %v; want 2", version, err)
	}

	sealed, dataKeyID, stored := sealedRow(t, db, s.ID)

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), secretScope.SealingOwner())
	if err != nil {
		t.Fatalf("ExistingDataKey: %v", err)
	}

	if got, err := ring.OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped, SecretValuePlace(s.ID, secretScope,
		workspacesecret.TargetEnv, s.Name, stored, dataKeyID), sealed); err != nil || string(got.Reveal()) != "v" {
		t.Errorf("the value recorded at version %d does not open there: %v", stored, err)
	}
}

// A DECLARATION THAT KEEPS MOVING IS REFUSED once the attempts are spent, as moved,
// never answered as written and never with a version.
func TestASecretValueIsRefusedWhenItsDeclarationKeepsMoving(t *testing.T) {
	kms := withFakeKMS(t)
	a, cfg, db := secretsLedger(t)

	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test",
		nil); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	s := declareSecret(t, a, alloc.DeclareSecretRequest{Name: "API_KEY"})

	// THE SCOPE'S DATA KEY MADE FIRST, so each attempt asks the service exactly once.
	other := declareSecret(t, a, alloc.DeclareSecretRequest{Name: "OTHER"})
	if _, err := SealSecretValue(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a), other.ID,
		workspacesecret.NewValue([]byte("o")), "test"); err != nil {
		t.Fatalf("seal another value of the scope: %v", err)
	}

	moves := 0

	serviceKMS(t, alwaysMoving{KeyService: kms, move: func() {
		moves++

		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET version = version + 1 WHERE id = $1`,
				s.ID)

			return err
		}); err != nil {
			t.Errorf("move the declaration: %v", err)
		}
	}})

	version, err := SealSecretValue(t.Context(), a, SealingRing(t.Context(), cfg, kmsDeployment, a), s.ID,
		workspacesecret.NewValue([]byte("v")), "test")
	if !errors.Is(err, alloc.ErrSecretValueMoved) || version != 0 {
		t.Errorf("a declaration that kept moving: version %d, %v; want 0 and ErrSecretValueMoved", version, err)
	}

	if moves != 3 {
		t.Errorf("the declaration was sealed %d times, want every one of its 3 attempts", moves)
	}

	if sealed, _, stored := sealedRow(t, db, s.ID); sealed != "" || stored != int64(moves) {
		t.Errorf("a refused value left %q at version %d after %d moves", sealed, stored, moves)
	}
}

// alwaysMoving moves a declaration every time its key service is asked anything.
type alwaysMoving struct {
	sealing.KeyService

	move func()
}

func (m alwaysMoving) NewDataKey(ctx context.Context, ref string, binding map[string]string) (sealing.Key, string,
	error,
) {
	m.move()

	return m.KeyService.NewDataKey(ctx, ref, binding)
}

func (m alwaysMoving) Unwrap(ctx context.Context, ref, wrapped string, binding map[string]string) (sealing.Key,
	error,
) {
	m.move()

	return m.KeyService.Unwrap(ctx, ref, wrapped, binding)
}

// A VALUE FOR A REMOVED DECLARATION, OR NAMING NOBODY, IS REFUSED BEFORE ANYTHING IS
// SEALED: no data key is made for it.
func TestASecretValueForNothingIsRefusedBeforeItIsSealed(t *testing.T) {
	a, cfg, _ := secretsLedger(t)

	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)
	s := declareSecret(t, a, alloc.DeclareSecretRequest{Name: "API_KEY"})

	if version, err := SealSecretValue(t.Context(), a, ring, s.ID, workspacesecret.NewValue([]byte("v")),
		" "); !errors.Is(err, alloc.ErrSecretRefused) || version != 0 {
		t.Errorf("a value naming nobody: %d, %v; want ErrSecretRefused", version, err)
	}

	if err := a.RemoveSecret(t.Context(), s.ID, "test"); err != nil {
		t.Fatalf("RemoveSecret: %v", err)
	}

	if version, err := SealSecretValue(t.Context(), a, ring, s.ID, workspacesecret.NewValue([]byte("v")),
		"test"); !errors.Is(err, alloc.ErrSecretNotFound) || version != 0 {
		t.Errorf("a value for a removed declaration: %d, %v; want ErrSecretNotFound", version, err)
	}

	if _, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets),
		secretScope.SealingOwner()); !errors.Is(err, alloc.ErrNoDataKey) {
		t.Errorf("a refused value made the scope's data key: %v", err)
	}
}
