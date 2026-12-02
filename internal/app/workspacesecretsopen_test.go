package app

import (
	"context"
	"database/sql"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// A WORKSPACE'S SECRETS ARE OPENED UNDER THEIR SCOPE'S DATA KEY FOR ITS DELIVERY (#1008),
// and a value proved not to open there is left out, never replaced, and recorded refused
// once however often the workspace is delivered.
func TestAWorkspacesSecretsAreOpenedAndOneThatWillNotOpenIsLeftOut(t *testing.T) {
	t.Parallel()

	ctl, a, _, db, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}})
	ws := runningWorkspace(t, ctl, a)

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	if _, _, _, err := MintSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, "test"); err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)
	scope := workspacesecret.Repository(ws.RepositoryID)

	key := declareSecret(t, a, alloc.DeclareSecretRequest{Scope: scope, ScopeName: ws.Repository, Name: "API_KEY"})
	other := declareSecret(t, a, alloc.DeclareSecretRequest{Scope: scope, ScopeName: ws.Repository, Name: "OTHER"})

	for id, value := range map[string]string{key.ID: "key-value", other.ID: "other-value"} {
		if _, err := SealSecretValue(t.Context(), a, ring, id, workspacesecret.NewValue([]byte(value)), "test"); err != nil {
			t.Fatalf("SealSecretValue: %v", err)
		}
	}

	sets := newWorkspaceSecretSets(cfg, kmsDeployment, a)

	got, err := sets.OpenWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil || len(got) != 2 {
		t.Fatalf("opened %d secrets, %v; want both", len(got), err)
	}

	values := map[string]string{}
	for _, d := range got {
		values[d.Name] = string(d.Value.Reveal())
	}

	if values["API_KEY"] != "key-value" || values["OTHER"] != "other-value" {
		t.Errorf("the values opened as %v", values)
	}

	// ONE ROW GIVEN ANOTHER'S CIPHERTEXT, as a ledger writer could: it opens nowhere but
	// its own place, so it is proved not to open here.
	sealed, _, _ := sealedRow(t, db, key.ID)

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET sealed = ? WHERE id = ?`, sealed, other.ID)

		return err
	}); err != nil {
		t.Fatalf("stage the swapped ciphertext: %v", err)
	}

	for range 3 {
		got, err = sets.OpenWorkspaceSecrets(t.Context(), ws.ID)
		if err != nil || len(got) != 1 || got[0].Name != "API_KEY" {
			t.Fatalf("opened %v, %v; want API_KEY alone, OTHER left out", got, err)
		}
	}

	events, err := a.SecretEvents(t.Context(), nil, 50)
	if err != nil {
		t.Fatal(err)
	}

	refused := 0

	for _, e := range events {
		if e.Kind == alloc.SecretEventRefuse && e.Name == "OTHER" {
			refused++
		}
	}

	if refused != 1 {
		t.Errorf("the value that will not open was recorded refused %d times, want once", refused)
	}
}

// countingService counts the unwraps a key service is asked for.
type countingService struct {
	sealing.KeyService

	unwraps *atomic.Int32
}

func (c countingService) Unwrap(ctx context.Context, ref, wrapped string, binding map[string]string) (sealing.Key,
	error,
) {
	c.unwraps.Add(1)

	return c.KeyService.Unwrap(ctx, ref, wrapped, binding)
}

// A WORKSPACE'S UNION ASKS ITS KEY SERVICE ONCE FOR EACH DATA KEY, never once a value: a
// service asked for every value of a large union would not answer within the open's
// bound, and every start would wait.
func TestAUnionAsksItsKeyServiceOnceForEachDataKey(t *testing.T) {
	kms := withFakeKMS(t)

	ctl, a, _, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}})
	ws := runningWorkspace(t, ctl, a)

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	if _, _, err := MintKMSSealingKey(t.Context(), a, cfg.Server.IdentityDir, kmsDeployment, kmsKeyARN, "test",
		nil); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	ring := SealingRing(t.Context(), cfg, kmsDeployment, a)
	scope := workspacesecret.Repository(ws.RepositoryID)

	for i := range 6 {
		s := declareSecret(t, a, alloc.DeclareSecretRequest{Scope: scope, ScopeName: ws.Repository,
			Name: "KEY_" + strconv.Itoa(i)})

		if _, err := SealSecretValue(t.Context(), a, ring, s.ID, workspacesecret.NewValue([]byte("v")),
			"test"); err != nil {
			t.Fatalf("SealSecretValue: %v", err)
		}
	}

	unwraps := &atomic.Int32{}
	serviceKMS(t, countingService{KeyService: kms, unwraps: unwraps})

	got, err := newWorkspaceSecretSets(cfg, kmsDeployment, a).OpenWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil || len(got) != 6 {
		t.Fatalf("opened %d secrets, %v; want six", len(got), err)
	}

	if n := unwraps.Load(); n != 1 {
		t.Errorf("six values under one data key asked the key service %d times, want once", n)
	}
}
