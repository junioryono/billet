package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// secretsDeployment is the deployment the tests' key files name: a key file names a
// 32-digit identity.
const secretsDeployment = "0123456789abcdef0123456789abcdef"

// keyed is a ring with one key installed and registered as the ledger's current one,
// as `billet workspaces secrets` makes the first, holding every key file to the
// fingerprint this ledger recorded, as the control plane's ring does.
func keyed(t *testing.T, a *Allocator) (secretkeys.Ring, string, string) {
	t.Helper()

	identity := t.TempDir()
	ring := ledgerRing(t, a, identity)
	id, fp := installKey(t, identity)

	if err := a.RegisterSecretKey(t.Context(), id, fp, "operator test"); err != nil {
		t.Fatalf("RegisterSecretKey: %v", err)
	}

	return ring, identity, id
}

// ledgerRing is a ring over identity whose fingerprints are a's registry's.
func ledgerRing(t *testing.T, a *Allocator, identity string) secretkeys.Ring {
	t.Helper()

	return secretkeys.NewRing(identity, secretsDeployment, func(id string) (string, error) {
		keys, err := a.SecretKeys(t.Context())
		if err != nil {
			return "", err
		}

		for _, k := range keys {
			if k.ID == id {
				return k.Fingerprint, nil
			}
		}

		return "", errors.New("the ledger names no such key")
	})
}

// installKey writes a new key's file under identity and answers its id and
// fingerprint.
func installKey(t *testing.T, identity string) (string, string) {
	t.Helper()

	id, err := secretkeys.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	k, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	if err := secretkeys.Install(durablefile.Installer{}, secretkeys.Dir(identity), secretsDeployment, id,
		k); err != nil {
		t.Fatalf("Install: %v", err)
	}

	return id, secretkeys.Fingerprint(secretsDeployment, id, k)
}

// rotate makes a new key current through ring, as `key rotate` does.
func rotate(t *testing.T, a *Allocator, ring secretkeys.Ring, identity, by string) (string, int) {
	t.Helper()

	id, fp := installKey(t, identity)
	ring.Expect(id, fp)

	from, err := a.CurrentSecretKey(t.Context())
	if err != nil {
		t.Fatalf("CurrentSecretKey: %v", err)
	}

	n, err := a.RotateSecretKey(t.Context(), from, id, fp, by, ring)
	if err != nil {
		t.Fatalf("RotateSecretKey: %v", err)
	}

	return id, n
}

func declare(t *testing.T, a *Allocator, req DeclareSecretRequest) WorkspaceSecret {
	t.Helper()

	if req.By == "" {
		req.By = "operator test"
	}

	s, err := a.DeclareSecret(t.Context(), req)
	if err != nil {
		t.Fatalf("DeclareSecret %s %s: %v", req.Scope, req.Name, err)
	}

	return s
}

func put(t *testing.T, a *Allocator, ring secretkeys.Ring, s WorkspaceSecret, value string) {
	t.Helper()

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte(value)), "operator test",
		ring); err != nil {
		t.Fatalf("PutSecretValue %s: %v", s.Name, err)
	}
}

// opened is what a workspace receives, each value opened through the ring, keyed by
// target and name; a name delivered twice fails the test.
func opened(t *testing.T, a *Allocator, ring secretkeys.Ring, workspaceID string) map[string]string {
	t.Helper()

	got, err := a.ResolveWorkspaceSecrets(t.Context(), workspaceID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	out := map[string]string{}

	for i := range got.Secrets {
		s := &got.Secrets[i]

		v, err := ring.OpenValue(s.DataKey, s.Wrapped, s.Place(), s.Sealed)
		if err != nil {
			t.Fatalf("open %s %s: %v", s.Target, s.Name, err)
		}

		key := string(s.Target) + " " + s.Name
		if _, twice := out[key]; twice {
			t.Fatalf("%s was delivered twice", key)
		}

		out[key] = string(v.Reveal())
	}

	return out
}

var (
	thisRepository = SecretRepository{ID: 7777, Name: "acme/test"}
	otherRepo      = SecretRepository{ID: 8888, Name: "acme/other"}
	ownerScope     = workspacesecret.Owner(9919, 583231)
	repoScope      = workspacesecret.Repository(7777)
	orgScope       = workspacesecret.Organisation(9919)
)

// A WORKSPACE RECEIVES THE UNION FOR ITS OWNER AND ITS REPOSITORY, a narrower scope
// winning by name, and nothing from another owner, another repository, an owner's
// secret its list does not reach, or a declaration with no value yet (#1008).
func TestAWorkspaceReceivesTheUnionForItsOwnerAndRepositoryTheNarrowestWinning(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "union")

	env, file := workspacesecret.TargetEnv, workspacesecret.TargetFile

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: env, Name: "API_KEY"}), "repository's")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: env, Name: "API_KEY",
		Repositories: []SecretRepository{thisRepository}}), "owner's")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: orgScope, Target: env, Name: "API_KEY",
		Policy: PolicyAll}), "organisation's")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: file, Name: "api/.env"}),
		"JWT_SECRET_KEY=x\n")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: orgScope, Target: env, Name: "ORG_WIDE",
		Policy: PolicyAll}), "everyone's")

	// WHAT THE WORKSPACE MUST NOT RECEIVE, each with a value.
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: env, Name: "ELSEWHERE",
		Repositories: []SecretRepository{otherRepo}}), "the owner's, for another repository")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: workspacesecret.Owner(9919, 1), Target: env,
		Name: "SOMEONE_ELSE", Repositories: []SecretRepository{thisRepository}}), "another owner's")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: workspacesecret.Repository(8888), Target: env,
		Name: "OTHER_REPO"}), "another repository's")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: orgScope, Target: env, Name: "ORG_SELECTED",
		Repositories: []SecretRepository{otherRepo}}), "the organisation's, for another repository")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: workspacesecret.Organisation(1), Target: env,
		Name: "OTHER_ORG", Policy: PolicyAll}), "another organisation's")
	declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: env, Name: "NO_VALUE_YET"})

	got := opened(t, a, ring, ws.ID)
	want := map[string]string{
		"env API_KEY": "owner's", "file api/.env": "JWT_SECRET_KEY=x\n", "env ORG_WIDE": "everyone's",
	}

	if len(got) != len(want) {
		t.Errorf("the workspace received %d secrets, want %d: %v", len(got), len(want), keysOf(got))
	}

	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

// THE PRECEDENCE IS BY SCOPE, NOT BY ORDER: with no owner's secret, the repository's
// wins over the organisation's whichever was written first.
func TestARepositorysSecretWinsOverAnOrganisationsWhicheverCameFirst(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "order")

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: orgScope, Target: workspacesecret.TargetEnv,
		Name: "TOKEN", Policy: PolicyAll}), "organisation's")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "TOKEN"}), "repository's")

	if got := opened(t, a, ring, ws.ID)["env TOKEN"]; got != "repository's" {
		t.Errorf("TOKEN = %q, want the repository's", got)
	}
}

func TestAnEndedWorkspaceReceivesNoSecret(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, c := createWorkspace(t, a, publishedGolden(t, a, epoch), "ended")

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "API_KEY"}), "v")

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	if err := a.BeginDestroy(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); err != nil {
		t.Fatalf("BeginDestroy: %v", err)
	}

	if err := a.MarkComputeRefused(t.Context(), c.ID, c.Epoch, "never started", false); err != nil {
		t.Fatalf("MarkComputeRefused: %v", err)
	}

	if now := wsOf(t, a, ws.ID); now.State != workspace.StateDestroyed {
		if err := a.FinishDestroy(t.Context(), ws.ID, now.Epoch); err != nil {
			t.Fatalf("FinishDestroy: %v", err)
		}
	}

	if now := wsOf(t, a, ws.ID); now.State != workspace.StateDestroyed {
		t.Fatalf("the workspace is %s, not destroyed", now.State)
	}

	if got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a destroyed workspace resolved %d secrets, err %v; want ErrWorkspaceRefused", len(got.Secrets), err)
	}
}

// NOTHING IS SEALED UNTIL A KEY IS REGISTERED, and the registry holds one current key:
// a second registration is refused, never a second current key.
func TestNoValueIsSealedBeforeAKeyAndOnlyOneKeyIsCurrent(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	identity := t.TempDir()
	ring := ledgerRing(t, a, identity)
	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte("v")), "test", ring); !errors.Is(
		err, ErrNoSecretKey) {
		t.Fatalf("a value with no key registered: %v, want ErrNoSecretKey", err)
	}

	if _, err := a.CurrentSecretKey(t.Context()); !errors.Is(err, ErrNoSecretKey) {
		t.Errorf("CurrentSecretKey with none: %v, want ErrNoSecretKey", err)
	}

	first, firstFP := installKey(t, identity)
	second, secondFP := installKey(t, identity)

	if err := a.RegisterSecretKey(t.Context(), first, "not-a-fingerprint", "test"); !errors.Is(err,
		ErrSecretKeyRefused) {
		t.Errorf("a key registered without its fingerprint: %v, want ErrSecretKeyRefused", err)
	}

	if err := a.RegisterSecretKey(t.Context(), first, firstFP, "test"); err != nil {
		t.Fatalf("the first registration: %v", err)
	}

	if err := a.RegisterSecretKey(t.Context(), second, secondFP, "test"); !errors.Is(err, ErrSecretKeyRefused) {
		t.Errorf("a second current key: %v, want ErrSecretKeyRefused", err)
	}

	// THE CURRENT KEY IS NEVER RETIRED, even one that wraps nothing yet.
	if err := a.RetireSecretKey(t.Context(), first, "test"); !errors.Is(err, ErrSecretKeyRefused) ||
		!strings.Contains(err.Error(), "is current") {
		t.Errorf("retiring the current key that wraps nothing: %v, want the current-key refusal", err)
	}

	if cur, err := a.CurrentSecretKey(t.Context()); err != nil || cur != first {
		t.Errorf("CurrentSecretKey = %q, %v; want %s", cur, err, first)
	}

	put(t, a, ring, s, "v")
}

func TestADeclarationIsRefusedWhereTheRulesRefuseIt(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	env, file := workspacesecret.TargetEnv, workspacesecret.TargetFile

	declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: env, Name: "API_KEY"})

	for name, req := range map[string]DeclareSecretRequest{
		"a reserved name":         {Scope: repoScope, Target: env, Name: "LD_PRELOAD"},
		"an unconfirmed .envrc":   {Scope: repoScope, Target: file, Name: ".envrc"},
		"a .git path":             {Scope: repoScope, Target: file, Name: ".git/hooks/post-checkout"},
		"a path outside the root": {Scope: repoScope, Target: file, Name: "~/.config/x"},
		"a name declared already": {Scope: repoScope, Target: env, Name: "API_KEY"},
		"a scope with no id":      {Scope: workspacesecret.Repository(0), Target: env, Name: "X"},
		"a repository's list":     {Scope: repoScope, Target: env, Name: "X", Repositories: []SecretRepository{otherRepo}},
		"an owner's everything":   {Scope: ownerScope, Target: env, Name: "X", Policy: PolicyAll},
		"everything and a list": {Scope: orgScope, Target: env, Name: "X", Policy: PolicyAll,
			Repositories: []SecretRepository{otherRepo}},
		"a reference without a source": {Scope: repoScope, Target: env, Name: "X", Source: SecretFromReference,
			Reference: "op://vault/item/field"},
		"billet's value with a reference": {Scope: repoScope, Target: env, Name: "X", Reference: "op://v/i/f"},
		"a repository named twice": {Scope: ownerScope, Target: env, Name: "X",
			Repositories: []SecretRepository{thisRepository, thisRepository}},
		"a repository with no id": {Scope: ownerScope, Target: env, Name: "X",
			Repositories: []SecretRepository{{Name: "acme/test"}}},
		"a repository name with a space": {Scope: ownerScope, Target: env, Name: "X",
			Repositories: []SecretRepository{{ID: 1, Name: "acme/te st"}}},
	} {
		if req.By == "" {
			req.By = "test"
		}

		if _, err := a.DeclareSecret(t.Context(), req); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}
	}

	if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: repoScope, Target: env,
		Name: "NOBODY"}); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("a declaration naming nobody: %v, want ErrSecretRefused", err)
	}

	// A CONFIRMED PATH A TOOL EXECUTES IS DECLARED; the confirmation is kept.
	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: file, Name: ".envrc", Confirmed: true})
	if !s.Confirmed {
		t.Error("a confirmed declaration was recorded unconfirmed")
	}
}

// A REFERENCE'S VALUE IS ITS SOURCE'S TO SUPPLY, never a write's.
func TestAReferencesValueIsNotWritten(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY",
		Source: SecretFromReference, SourceID: "source-1", Reference: "op://vault/item/credential"})

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte("v")), "test", ring); !errors.Is(
		err, ErrSecretRefused) {
		t.Errorf("a written value for a reference: %v, want ErrSecretRefused", err)
	}
}

// A VALUE IS SEALED FOR ITS ROW AND ITS VERSION: a ledger writer that moves one row's
// ciphertext into another's gets a value that does not open.
func TestACiphertextMovedToAnotherRowDoesNotOpen(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "swap")

	first := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "FIRST"})
	second := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "SECOND"})

	put(t, a, ring, first, "first's")
	put(t, a, ring, second, "second's")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET sealed = (SELECT sealed FROM
			workspace_secrets WHERE id = $1) WHERE id = $2`, first.ID, second.ID)

		return err
	}); err != nil {
		t.Fatalf("move the ciphertext: %v", err)
	}

	got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	seen := map[string]int{}

	for i := range got.Secrets {
		s := &got.Secrets[i]
		seen[s.Name]++

		_, err := ring.OpenValue(s.DataKey, s.Wrapped, s.Place(), s.Sealed)

		switch s.Name {
		case "FIRST":
			if err != nil {
				t.Errorf("the untouched row does not open: %v", err)
			}
		case "SECOND":
			if !errors.Is(err, secretkeys.ErrWrongKey) {
				t.Errorf("the moved ciphertext opened as the other row's: %v", err)
			}
		}
	}

	if seen["FIRST"] != 1 || seen["SECOND"] != 1 || len(got.Secrets) != 2 {
		t.Errorf("the resolution answered %v, want FIRST and SECOND once each", seen)
	}
}

// A NARROWER VALUE BILLET CANNOT OPEN IS REFUSED FOR ITS NAME, never replaced by a
// wider scope's: an owner's value whose data key is gone leaves the name undelivered,
// the repository's value of the same name held back.
func TestABrokenNarrowerValueIsRefusedNotReplaced(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "broken")

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "API_KEY"}), "repository's")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv,
		Name: "API_KEY", Repositories: []SecretRepository{thisRepository}}), "owner's")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM secret_data_keys WHERE scope_kind = 'owner'`)

		return err
	}); err != nil {
		t.Fatalf("lose the owner's data key: %v", err)
	}

	got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	if len(got.Secrets) != 0 {
		t.Errorf("a wider value stood in for the broken narrower one: %+v", got.Secrets)
	}

	if len(got.Refused) != 1 || got.Refused[0].Name != "API_KEY" || !strings.HasPrefix(got.Refused[0].Scope, "owner") {
		t.Errorf("the broken owner's value was not refused for its name: %+v", got.Refused)
	}
}

// A ROW THE RULES REFUSE NOW IS REFUSED AT DELIVERY AS AT DECLARATION: one written
// into the ledger past the declaration's check reaches no workspace.
func TestARowTheRulesRefuseIsNotDelivered(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "refused")

	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "HARMLESS"})
	put(t, a, ring, s, "v")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET name = 'LD_PRELOAD' WHERE id = $1`, s.ID)

		return err
	}); err != nil {
		t.Fatalf("rename past the check: %v", err)
	}

	got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	if len(got.Secrets) != 0 || len(got.Refused) != 1 || got.Refused[0].Name != "LD_PRELOAD" {
		t.Errorf("a reserved name in the ledger: delivered %+v, refused %+v", got.Secrets, got.Refused)
	}
}

// THE PRECEDENCE IS THE SCOPE'S, WHATEVER ORDER THE ROWS COME IN.
func TestNarrowestIsTheScopesWhateverTheRowOrder(t *testing.T) {
	row := func(id, kind, scopeID string) ledgerdb.ResolveWorkspaceSecretsRow {
		return ledgerdb.ResolveWorkspaceSecretsRow{ID: id, ScopeKind: kind, ScopeID: scopeID, TargetKind: "env",
			Name: "TOKEN", Version: 1, DataKeyID: strings.Repeat("d", 32), SealedLength: 64, ValueState: "current",
			KeyID: strings.Repeat("k", 32), Wrapped: strings.Repeat("w", 80)}
	}

	org := row(strings.Repeat("1", 32), "organisation", "9919")
	repo := row(strings.Repeat("2", 32), "repository", "7777")
	owner := row(strings.Repeat("3", 32), "owner", "9919:583231")

	for name, rows := range map[string][]ledgerdb.ResolveWorkspaceSecretsRow{
		"widest first":    {org, repo, owner},
		"narrowest first": {owner, repo, org},
		"mixed":           {repo, owner, org},
	} {
		got, err := narrowest(rows)
		if err != nil || len(got.Secrets) != 1 || got.Secrets[0].ID != owner.ID {
			t.Errorf("%s: %+v, %v; want the owner's", name, got.Secrets, err)
		}
	}

	for name, rows := range map[string][]ledgerdb.ResolveWorkspaceSecretsRow{
		"organisation first": {org, repo},
		"repository first":   {repo, org},
	} {
		got, err := narrowest(rows)
		if err != nil || len(got.Secrets) != 1 || got.Secrets[0].ID != repo.ID {
			t.Errorf("%s: %+v, %v; want the repository's", name, got.Secrets, err)
		}
	}
}

// A WORKSPACE'S UNION PAST ITS BOUND IS REFUSED WHOLE, before any ciphertext is read.
func TestAUnionPastItsBoundIsRefused(t *testing.T) {
	var rows []ledgerdb.ResolveWorkspaceSecretsRow

	for i := range 5 {
		rows = append(rows, ledgerdb.ResolveWorkspaceSecretsRow{ID: strings.Repeat(string(rune('a'+i)), 32),
			ScopeKind: "repository", ScopeID: "7777", TargetKind: "file", Name: "f" + string(rune('a'+i)), Version: 1,
			DataKeyID: strings.Repeat("d", 32), SealedLength: (workspacesecret.MaxFileValue + 28 + 2) / 3 * 4, SealedPadding: 1,
			ValueState: "current", KeyID: strings.Repeat("k", 32), Wrapped: strings.Repeat("w", 80)})
	}

	if _, err := narrowest(rows[:4]); err != nil {
		t.Fatalf("four files at their bound: %v", err)
	}

	if _, err := narrowest(rows); !errors.Is(err, workspacesecret.ErrValueTooLarge) {
		t.Errorf("five files at their bound: %v, want ErrValueTooLarge", err)
	}
}

// A VALUE ITS TARGET CANNOT HOLD IS REFUSED AT THE WRITE.
func TestAValuePastItsBoundIsRefusedAtTheWrite(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})

	big := workspacesecret.NewValue([]byte(strings.Repeat("a", workspacesecret.MaxEnvValue+1)))

	if _, err := a.PutSecretValue(t.Context(), s.ID, big, "test", ring); !errors.Is(err, ErrSecretRefused) ||
		!errors.Is(err, workspacesecret.ErrValueTooLarge) {
		t.Errorf("an environment value past its bound: %v, want ErrSecretRefused and ErrValueTooLarge", err)
	}
}

// AN ORGANISATION'S SECRET FOR SELECTED REPOSITORIES REACHES A WORKSPACE ON ONE IT
// NAMES; and a scope that names no one is refused by the listings, never read as every
// scope.
func TestAnOrganisationsSelectedListReachesItsRepositories(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "org-selected")

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: orgScope, Target: workspacesecret.TargetEnv,
		Name: "ORG_SELECTED", Repositories: []SecretRepository{thisRepository}}), "selected")

	if got := opened(t, a, ring, ws.ID)["env ORG_SELECTED"]; got != "selected" {
		t.Errorf("ORG_SELECTED = %q, want the organisation's value for a repository its list names", got)
	}

	if _, err := a.ListWorkspaceSecrets(t.Context(), &workspacesecret.Scope{}, 10); !errors.Is(err,
		ErrSecretRefused) {
		t.Errorf("listing a scope that names no one: %v, want ErrSecretRefused", err)
	}

	if _, err := a.SecretEvents(t.Context(), &workspacesecret.Scope{}, 10); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("auditing a scope that names no one: %v, want ErrSecretRefused", err)
	}
}

// A NEW VALUE IS THE NEXT VERSION, and a removal erases the sealed value from the
// ledger and reaches nobody.
func TestAValueIsVersionedAndARemovalErasesIt(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "versions")

	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})
	put(t, a, ring, s, "one")
	put(t, a, ring, s, "two")

	if back, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || back.Version != 2 ||
		back.ValueState != SecretCurrent {
		t.Fatalf("after two values: %+v, %v; want version 2, current", back, err)
	}

	if got := opened(t, a, ring, ws.ID)["env API_KEY"]; got != "two" {
		t.Errorf("API_KEY = %q, want the second value", got)
	}

	if err := a.RemoveSecret(t.Context(), s.ID, "test"); err != nil {
		t.Fatalf("RemoveSecret: %v", err)
	}

	if err := a.RemoveSecret(t.Context(), s.ID, "test"); !errors.Is(err, ErrSecretNotFound) {
		t.Errorf("a second removal: %v, want ErrSecretNotFound", err)
	}

	if got := opened(t, a, ring, ws.ID); len(got) != 0 {
		t.Errorf("a removed secret reached the workspace: %v", got)
	}

	var sealed string
	if err := a.db.View(t.Context(), func(q querier) error {
		return q.QueryRowContext(t.Context(), `SELECT sealed FROM workspace_secrets WHERE id = $1`, s.ID).Scan(&sealed)
	}); err != nil || sealed != "" {
		t.Errorf("the removed secret's ciphertext stayed in the ledger (%d bytes, %v)", len(sealed), err)
	}

	// THE NAME MAY BE DECLARED AGAIN once the old declaration is gone.
	declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})
}

// A ROTATION RE-WRAPS EVERY DATA KEY UNDER THE NEW KEY AND EVERY VALUE STILL OPENS; the
// old key is retired only once the ledger proves it wraps nothing, and never while it
// is current.
func TestARotationKeepsEveryValueAndRetirementNeedsProof(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, identity, oldKey := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "rotate")

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "A"}), "a")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv,
		Name: "B", Repositories: []SecretRepository{thisRepository}}), "b")

	if err := a.RetireSecretKey(t.Context(), oldKey, "test"); !errors.Is(err, ErrSecretKeyRefused) {
		t.Errorf("retiring the current key: %v, want ErrSecretKeyRefused", err)
	}

	newKey, n := rotate(t, a, ring, identity, "test")
	if n != 2 {
		t.Fatalf("RotateSecretKey re-wrapped %d data keys, want 2", n)
	}

	if got := opened(t, a, ring, ws.ID); got["env A"] != "a" || got["env B"] != "b" {
		t.Errorf("after the rotation the workspace opened %v", got)
	}

	resolved, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	for _, s := range resolved.Secrets {
		if s.DataKey.KeyID != newKey {
			t.Errorf("%s's data key is still under %s", s.Name, s.DataKey.KeyID)
		}
	}

	keysNow, err := a.SecretKeys(t.Context())
	if err != nil {
		t.Fatalf("SecretKeys: %v", err)
	}

	newFP := keysNow[slices.IndexFunc(keysNow, func(k SecretKey) bool { return k.ID == newKey })].Fingerprint

	if _, err := a.RotateSecretKey(t.Context(), newKey, newKey, newFP, "test", ring); !errors.Is(err,
		ErrSecretKeyRefused) {
		t.Errorf("a rotation to a registered key: %v, want ErrSecretKeyRefused", err)
	}

	if err := a.RetireSecretKey(t.Context(), oldKey, "test"); err != nil {
		t.Fatalf("retiring the replaced key: %v", err)
	}

	keys, err := a.SecretKeys(t.Context())
	if err != nil {
		t.Fatalf("SecretKeys: %v", err)
	}

	states := map[string]SecretKeyState{}
	for _, k := range keys {
		states[k.ID] = k.State
	}

	if states[oldKey] != SecretKeyRetired || states[newKey] != SecretKeyCurrent {
		t.Errorf("the registry holds %v", states)
	}
}

// A KEY THAT STILL WRAPS A DATA KEY IS NOT RETIRED, whatever its state says: a
// previous key a rotation that failed part-way left wrapping one is refused.
func TestAKeyThatStillWrapsADataKeyIsNotRetired(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, oldKey := keyed(t, a)

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "A"}), "a")

	rotate(t, a, ring, identity, "test")

	// STAGED: the data key is put back under the old key, which only a writer outside
	// billet could do, so the state alone would permit the retirement.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE secret_data_keys SET key_id = $1`, oldKey)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if err := a.RetireSecretKey(t.Context(), oldKey, "test"); !errors.Is(err, ErrSecretKeyRefused) {
		t.Errorf("retiring a key that wraps a data key: %v, want ErrSecretKeyRefused", err)
	}
}

// AN OWNER'S ACCESS LIST DECIDES WHICH OF THEIR WORKSPACES RECEIVE IT, and changing
// it changes what the next resolution gives.
func TestAnAccessListChangesWhatTheWorkspaceReceives(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "access")

	s := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv, Name: "DB_USER",
		Repositories: []SecretRepository{otherRepo}})
	put(t, a, ring, s, "octocat")

	if got := opened(t, a, ring, ws.ID); len(got) != 0 {
		t.Fatalf("a secret for another repository reached the workspace: %v", got)
	}

	if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected,
		[]SecretRepository{otherRepo, thisRepository}, "test"); err != nil {
		t.Fatalf("SetSecretRepositories: %v", err)
	}

	if got := opened(t, a, ring, ws.ID)["env DB_USER"]; got != "octocat" {
		t.Errorf("DB_USER = %q after the list named the repository", got)
	}

	repos, err := a.SecretRepositories(t.Context(), s.ID)
	if err != nil || len(repos) != 2 || repos[0] != thisRepository || repos[1] != otherRepo {
		t.Errorf("SecretRepositories = %+v, %v", repos, err)
	}

	if err := a.SetSecretRepositories(t.Context(), s.ID, PolicyAll, nil, "test"); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("an owner's secret for every repository: %v, want ErrSecretRefused", err)
	}
}

// EVERY CHANGE IS IN THE AUDIT RECORD, in its own transaction, with names and never a
// value.
func TestEveryChangeIsAuditedWithoutItsValue(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, _ := keyed(t, a)

	const value = "do-not-record-me-9f2c"

	s := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv, Name: "API_KEY",
		Repositories: []SecretRepository{thisRepository}, By: "operator alice"})
	put(t, a, ring, s, value)

	if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected, []SecretRepository{otherRepo},
		"operator alice"); err != nil {
		t.Fatalf("SetSecretRepositories: %v", err)
	}

	rotate(t, a, ring, identity, "operator bob")

	if err := a.RemoveSecret(t.Context(), s.ID, "operator alice"); err != nil {
		t.Fatalf("RemoveSecret: %v", err)
	}

	if err := a.RecordSecretRefusal(t.Context(), repoScope, workspacesecret.TargetEnv, "NODE_OPTIONS", "mallory",
		"reserved"); err != nil {
		t.Fatalf("RecordSecretRefusal: %v", err)
	}

	events, err := a.SecretEvents(t.Context(), nil, 100)
	if err != nil {
		t.Fatalf("SecretEvents: %v", err)
	}

	var kinds []SecretEventKind

	for _, e := range events {
		kinds = append(kinds, e.Kind)

		if strings.Contains(e.Detail+e.Name+e.Actor, value) {
			t.Errorf("the audit record holds the value: %+v", e)
		}
	}

	slices.Reverse(kinds)

	want := []SecretEventKind{SecretEventKeyMint, SecretEventDeclare, SecretEventValueSet, SecretEventAccess,
		SecretEventKeyRotate, SecretEventRemove, SecretEventRefuse}
	if !slices.Equal(kinds, want) {
		t.Errorf("the audit record is %v, want %v", kinds, want)
	}

	scoped, err := a.SecretEvents(t.Context(), &ownerScope, 100)
	if err != nil {
		t.Fatalf("SecretEvents at a scope: %v", err)
	}

	if len(scoped) != 4 {
		t.Errorf("the owner's scope has %d events, want the declaration, its value, its access and its removal", len(scoped))
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

// THE STATEMENTS DECIDE ELIGIBILITY THEMSELVES, not only the read before them: asked
// directly for a workspace that has ended, or is in a state billet does not write,
// neither the choice nor the ciphertexts' read answers a row.
func TestTheResolutionStatementsRefuseAWorkspaceThatIsNotOpen(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "statements")

	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})
	put(t, a, ring, s, "v")

	resolved, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil || len(resolved.Secrets) != 1 {
		t.Fatalf("the open workspace resolved %+v, %v", resolved.Secrets, err)
	}

	packed := packChosen(resolved.Secrets)

	for _, st := range []string{"destroyed", "failed", "mystery"} {
		setWorkspaceState(t, a, ws.ID, st)

		if err := a.db.View(t.Context(), func(tx querier) error {
			q := state.ReadQueries(tx)

			rows, err := q.ResolveWorkspaceSecrets(t.Context(), ws.ID)
			if err != nil || len(rows) != 0 {
				t.Errorf("a %s workspace: the choice answered %d rows, %v", st, len(rows), err)
			}

			sealed, err := q.ReadSealedWorkspaceSecrets(t.Context(), ledgerdb.ReadSealedWorkspaceSecretsParams{
				WorkspaceID: ws.ID, Packed: packed,
			})
			if err != nil || len(sealed) != 0 {
				t.Errorf("a %s workspace: the ciphertexts' read answered %d rows, %v", st, len(sealed), err)
			}

			return nil
		}); err != nil {
			t.Fatalf("view: %v", err)
		}
	}

	// AND THE CIPHERTEXTS' READ ANSWERS ONLY THE VERSION CHOSEN.
	setWorkspaceState(t, a, ws.ID, string(workspace.StateRunning))
	put(t, a, ring, s, "w")

	if err := a.db.View(t.Context(), func(tx querier) error {
		sealed, err := state.ReadQueries(tx).ReadSealedWorkspaceSecrets(t.Context(),
			ledgerdb.ReadSealedWorkspaceSecretsParams{WorkspaceID: ws.ID, Packed: packed})
		if err != nil || len(sealed) != 0 {
			t.Errorf("a version since replaced: the ciphertexts' read answered %d rows, %v", len(sealed), err)
		}

		return nil
	}); err != nil {
		t.Fatalf("view: %v", err)
	}

	if err := fillSealed(resolved.Secrets, nil); !errors.Is(err, ErrSecretsMoved) {
		t.Errorf("a chosen value the read did not answer: %v, want ErrSecretsMoved", err)
	}
}

func setWorkspaceState(t *testing.T, a *Allocator, id, st string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET state = $1 WHERE id = $2`, st, id)

		return err
	}); err != nil {
		t.Fatalf("set workspace %s %s: %v", id, st, err)
	}
}

// A WORKSPACE'S UNION IS COUNTED EXACTLY, through the resolution itself: four files at
// their bound come to exactly 4 MiB and are delivered, and one byte more refuses the
// union whole.
func TestAUnionIsCountedExactlyAndRefusedPastItsBound(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "union")

	full := strings.Repeat("a", workspacesecret.MaxFileValue)

	for i := range workspacesecret.MaxUnion / workspacesecret.MaxFileValue {
		put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetFile,
			Name: fmt.Sprintf("~/.billet/secrets/f%d", i)}), full)
	}

	resolved, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil || len(resolved.Secrets) != workspacesecret.MaxUnion/workspacesecret.MaxFileValue {
		t.Fatalf("a union of exactly its bound: %d values, %v", len(resolved.Secrets), err)
	}

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "ONE_MORE"}), "x")

	if got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID); !errors.Is(err, workspacesecret.ErrValueTooLarge) ||
		len(got.Secrets) != 0 {
		t.Errorf("a union one byte past its bound: %d values, %v; want ErrValueTooLarge", len(got.Secrets), err)
	}
}

// A NARROWER VALUE THE RULES REFUSE NOW, OR IN A STATE BILLET DOES NOT WRITE, IS
// REFUSED FOR ITS NAME, never replaced by the wider scope's value of the same name.
func TestANarrowerValueBilletCannotDeliverIsNeverReplaced(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "unconfirmed")

	envrc := "checkout/.envrc"

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetFile,
		Name: envrc, Confirmed: true}), "repository's")

	owner := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetFile, Name: envrc,
		Confirmed: true, Repositories: []SecretRepository{thisRepository}})
	put(t, a, ring, owner, "owner's")

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "TOKEN"}), "repository's")

	ownerToken := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv,
		Name: "TOKEN", Repositories: []SecretRepository{thisRepository}})
	put(t, a, ring, ownerToken, "owner's")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET confirmed = 0 WHERE id = $1`,
			owner.ID); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET value_state = 'mystery' WHERE id = $1`,
			ownerToken.ID)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	if len(got.Secrets) != 0 {
		t.Errorf("a wider value stood in for a narrower one billet cannot deliver: %+v", got.Secrets)
	}

	refused := map[string]string{}
	for _, r := range got.Refused {
		refused[r.Name] = r.Scope
	}

	if !strings.HasPrefix(refused[envrc], "owner") || !strings.HasPrefix(refused["TOKEN"], "owner") ||
		len(got.Refused) != 2 {
		t.Errorf("refused %+v; want the owner's %s and TOKEN, each for its name", got.Refused, envrc)
	}
}

// A ROTATION REPLACES ONLY THE KEY ITS CALLER PROVED HELD: one that finds another key
// current is refused, even with no data key whose unwrapping would have noticed.
func TestARotationReplacesOnlyTheKeyItWasProvedAgainst(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, first := keyed(t, a)

	rotate(t, a, ring, identity, "test")

	stale, fp := installKey(t, identity)
	ring.Expect(stale, fp)

	if _, err := a.RotateSecretKey(t.Context(), first, stale, fp, "test", ring); !errors.Is(err,
		ErrSecretKeyRefused) || !strings.Contains(err.Error(), "is current now") {
		t.Errorf("a rotation from a key no longer current: %v, want it refused", err)
	}

	keys, err := a.SecretKeys(t.Context())
	if err != nil || slices.ContainsFunc(keys, func(k SecretKey) bool { return k.ID == stale }) {
		t.Errorf("the refused rotation registered its key: %+v, %v", keys, err)
	}
}

// A FIRST KEY IS NEVER MADE PAST A REGISTRY THAT NAMES KEYS AND NONE CURRENT.
func TestAFirstKeyIsNeverMadePastKeysWithNoneCurrent(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	_, identity, first := keyed(t, a)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE secret_keys SET state = 'previous' WHERE id = $1`, first)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	id, fp := installKey(t, identity)

	if err := a.RegisterSecretKey(t.Context(), id, fp, "test"); !errors.Is(err, ErrSecretKeyRefused) ||
		!strings.Contains(err.Error(), "none is current") {
		t.Errorf("a first key past a registry with no current key: %v, want it refused", err)
	}
}

// A RETIREMENT PROVES THE KEY WRAPS NOTHING EVERY TIME, a key already retired
// included, and refuses a state billet does not write.
func TestARetirementProvesItsKeyWrapsNothingEveryTime(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, old := keyed(t, a)

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "A"}), "a")
	rotate(t, a, ring, identity, "test")

	if err := a.RetireSecretKey(t.Context(), old, "test"); err != nil {
		t.Fatalf("retire: %v", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE secret_data_keys SET key_id = $1`, old)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if err := a.RetireSecretKey(t.Context(), old, "test"); !errors.Is(err, ErrSecretKeyRefused) {
		t.Errorf("a retired key a data key was put back under: %v, want ErrSecretKeyRefused", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE secret_keys SET state = 'mystery' WHERE id = $1`, old)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if err := a.RetireSecretKey(t.Context(), old, "test"); !errors.Is(err, ErrSecretKeyRefused) ||
		!strings.Contains(err.Error(), "does not write") {
		t.Errorf("a key in a state billet does not write: %v, want it refused", err)
	}
}

// A NEW VALUE IS SEALED ONLY UNDER A KEY WHOSE FILE IS HERE NOW: a ring that read the
// key before its only copy went refuses, though it holds the key and the scope's data
// key already exists.
func TestANewValueIsNeverSealedUnderAKeyWhoseFileWent(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, identity, id := keyed(t, a)

	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})
	put(t, a, ring, s, "one")

	// WARM: the ring holds the key, as a control plane that opened a value under it does.
	if _, err := ring.Key(id); err != nil {
		t.Fatalf("warm the ring: %v", err)
	}

	if err := os.Remove(filepath.Join(secretkeys.Dir(identity), secretkeys.FileName(id))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte("two")), "test",
		ring); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a value sealed after its key's file went: %v, want ErrKeyAbsent", err)
	}

	if now, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || now.Version != 1 {
		t.Errorf("the refused write moved the value to version %d (%v), not leaving it at 1", now.Version, err)
	}
}

// A WINNER IN A SHAPE BILLET NEVER WRITES IS REFUSED FOR ITS NAME BEFORE ANYTHING IS
// FETCHED: an id the packed read could not carry, a ciphertext no value of its target
// seals to, a wrapped data key of another length.
func TestAWinnerInAShapeBilletNeverWritesIsRefused(t *testing.T) {
	good := ledgerdb.ResolveWorkspaceSecretsRow{ID: strings.Repeat("1", 32), ScopeKind: "repository", ScopeID: "7777",
		TargetKind: "env", Name: "TOKEN", Version: 1, DataKeyID: strings.Repeat("d", 32), SealedLength: 40,
		ValueState: "current", KeyID: strings.Repeat("k", 32), Wrapped: strings.Repeat("w", 80)}

	if got, err := narrowest([]ledgerdb.ResolveWorkspaceSecretsRow{good}); err != nil || len(got.Secrets) != 1 {
		t.Fatalf("a row in billet's shape: %+v, %v", got, err)
	}

	for name, edit := range map[string]func(r *ledgerdb.ResolveWorkspaceSecretsRow){
		"an id of another length":         func(r *ledgerdb.ResolveWorkspaceSecretsRow) { r.ID = "short" },
		"an id in upper case":             func(r *ledgerdb.ResolveWorkspaceSecretsRow) { r.ID = strings.Repeat("A", 32) },
		"a ciphertext of no whole quanta": func(r *ledgerdb.ResolveWorkspaceSecretsRow) { r.SealedLength = 41 },
		"three characters of padding": func(r *ledgerdb.ResolveWorkspaceSecretsRow) {
			r.SealedLength, r.SealedPadding = 400, 3
		},
		"a ciphertext shorter than its seal":  func(r *ledgerdb.ResolveWorkspaceSecretsRow) { r.SealedLength = 36 },
		"an environment value past its bound": func(r *ledgerdb.ResolveWorkspaceSecretsRow) { r.SealedLength = 1 << 20 },
		"a wrapped data key of another length": func(r *ledgerdb.ResolveWorkspaceSecretsRow) {
			r.Wrapped = strings.Repeat("w", 81)
		},
	} {
		bad := good
		edit(&bad)

		wider := good
		wider.ID, wider.ScopeKind, wider.ScopeID = strings.Repeat("2", 32), "organisation", "9919"

		got, err := narrowest([]ledgerdb.ResolveWorkspaceSecretsRow{wider, bad})
		if err != nil || len(got.Secrets) != 0 || len(got.Refused) != 1 || got.Refused[0].Name != "TOKEN" {
			t.Errorf("%s: delivered %+v, refused %+v, %v; want it refused for its name and the wider value held back",
				name, got.Secrets, got.Refused, err)
		}
	}
}

// AN ACCESS LIST NAMES REPOSITORIES IN GITHUB'S LETTERS ONLY: a name a database counts
// differently from Go would cut the packed list in the wrong place.
func TestAnAccessListRefusesANameOutsideGitHubsLetters(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)

	s := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv, Name: "A",
		Repositories: []SecretRepository{thisRepository}})

	for _, name := range []string{"acme/caf\xc3\xa9", "acme/a\xc3\x80\x80\x80", "acme", "/x", "acme/a b"} {
		if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected,
			[]SecretRepository{{ID: 4242, Name: name}}, "test"); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("repository name %q: %v, want ErrSecretRefused", name, err)
		}
	}
}
