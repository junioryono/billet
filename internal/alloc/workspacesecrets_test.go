package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// secretPlace is what a declaration's value is sealed for, built from the leaf's one
// list of sealed fields as internal/app builds it.
func secretPlace(id string, scope workspacesecret.Scope, target workspacesecret.TargetKind, name string,
	version int64, dataKeyID string,
) sealing.ValuePlace {
	place := sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: scope.SealingOwner(),
		DataKeyID: dataKeyID}

	for _, f := range workspacesecret.SealedFields(id, target, name, version) {
		place.Fields = append(place.Fields, sealing.Field{Name: f.Name, Value: f.Value})
	}

	return place
}

func declare(t *testing.T, a *Allocator, req DeclareSecretRequest) WorkspaceSecret {
	t.Helper()

	if req.By == "" {
		req.By = "operator test"
	}

	if req.Scope.Kind == workspacesecret.ScopeRepository && req.ScopeName == "" {
		req.ScopeName = "acme/test"
	}

	s, err := a.DeclareSecret(t.Context(), req)
	if err != nil {
		t.Fatalf("DeclareSecret %s %s: %v", req.Scope, req.Name, err)
	}

	return s
}

// sealNext seals value as the next version of s under its scope's data key, made
// when the scope has none, before any transaction, as internal/app does.
func sealNext(t *testing.T, a *Allocator, ring sealing.Ring, s WorkspaceSecret, value string) SealedValue {
	t.Helper()

	back, err := a.WorkspaceSecret(t.Context(), s.ID)
	if err != nil {
		t.Fatalf("WorkspaceSecret: %v", err)
	}

	dk, err := dataKeyFor(t, a, ring, string(sealing.DomainWorkspaceSecrets), s.Scope.SealingOwner())
	if err != nil {
		t.Fatalf("dataKeyFor %s: %v", s.Scope, err)
	}

	sealed, err := ring.SealValue(t.Context(), placeOf(dk), dk.Wrapped, secretPlace(back.ID, back.Scope,
		back.Target, back.Name, back.Version+1, dk.ID), sealing.NewValue([]byte(value)))
	if err != nil {
		t.Fatalf("seal %s: %v", s.Name, err)
	}

	return SealedValue{SecretID: back.ID, Scope: back.Scope, Target: back.Target, Name: back.Name,
		PriorVersion: back.Version, Version: back.Version + 1, DataKeyID: dk.ID, Sealed: sealed}
}

func put(t *testing.T, a *Allocator, ring sealing.Ring, s WorkspaceSecret, value string) {
	t.Helper()

	if err := a.PutSecretValue(t.Context(), sealNext(t, a, ring, s, value), "operator test"); err != nil {
		t.Fatalf("PutSecretValue %s: %v", s.Name, err)
	}
}

// openSecret opens one resolved value through the ring.
func openSecret(t *testing.T, ring sealing.Ring, s *SealedSecret) (string, error) {
	t.Helper()

	v, err := ring.OpenValue(t.Context(), sealing.DataKeyPlace{Domain: sealing.DomainWorkspaceSecrets,
		Owner: s.Scope.SealingOwner(), DataKeyID: s.DataKeyID, KeyID: s.KeyID}, s.Wrapped,
		secretPlace(s.ID, s.Scope, s.Target, s.Name, s.Version, s.DataKeyID), s.Sealed)

	return string(v.Reveal()), err
}

// opened is what a workspace receives, each value opened through the ring, keyed by
// target and name; a name delivered twice fails the test.
func opened(t *testing.T, a *Allocator, ring sealing.Ring, workspaceID string) map[string]string {
	t.Helper()

	got, err := a.ResolveWorkspaceSecrets(t.Context(), workspaceID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	out := map[string]string{}

	for i := range got.Secrets {
		s := &got.Secrets[i]

		v, err := openSecret(t, ring, s)
		if err != nil {
			t.Fatalf("open %s %s: %v", s.Target, s.Name, err)
		}

		key := string(s.Target) + " " + s.Name
		if _, twice := out[key]; twice {
			t.Fatalf("%s was delivered twice", key)
		}

		out[key] = v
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

	// A NARROWER DECLARATION WITH NO VALUE YET COMPETES FOR NOTHING: the repository's
	// value of its name is delivered, and nothing is refused for it.
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: env, Name: "SHADOWED"}),
		"the repository's, unshadowed")
	declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: env, Name: "SHADOWED",
		Repositories: []SecretRepository{thisRepository}})

	if resolved, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID); err != nil || len(resolved.Refused) != 0 {
		t.Errorf("the union refused %+v, %v; want nothing refused", resolved.Refused, err)
	}

	got := opened(t, a, ring, ws.ID)
	want := map[string]string{
		"env API_KEY": "owner's", "file api/.env": "JWT_SECRET_KEY=x\n", "env ORG_WIDE": "everyone's",
		"env SHADOWED": "the repository's, unshadowed",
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
		if err := a.FinishDestroy(t.Context(), ws.ID, now.Epoch, workspace.DestroyDiscarded); err != nil {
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
		"a policy billet does not write": {Scope: orgScope, Target: env, Name: "X", Policy: "some"},
		"a repository's everything":      {Scope: repoScope, Target: env, Name: "X", Policy: PolicyAll},
		"a list past its bound":          {Scope: orgScope, Target: env, Name: "X", Repositories: manyRepositories(257)},
		"a reference naming nothing": {Scope: repoScope, Target: env, Name: "X", Source: SecretFromReference,
			SourceID: "source-1"},
		"a reference past its bound": {Scope: repoScope, Target: env, Name: "X", Source: SecretFromReference,
			SourceID: "source-1", Reference: "op://" + strings.Repeat("a", 1025)},
		"a reference over two lines": {Scope: repoScope, Target: env, Name: "X", Source: SecretFromReference,
			SourceID: "source-1", Reference: "op://v/i/f\nop://v/i/g"},
		"a source billet does not know": {Scope: repoScope, Target: env, Name: "X", Source: "vault",
			SourceID: "source-1", Reference: "op://v/i/f"},
	} {
		if req.By == "" {
			req.By = "test"
		}

		// NAMED AS GITHUB WRITES IT, so each is refused by the rule it is about.
		if req.Scope.Kind == workspacesecret.ScopeRepository && req.ScopeName == "" {
			req.ScopeName = "acme/test"
		}

		_, err := a.DeclareSecret(t.Context(), req)
		if !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}

		if err != nil && strings.Contains(err.Error(), "names its repository as owner/name") {
			t.Errorf("%s: refused for its repository's name, not its own rule: %v", name, err)
		}
	}

	if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: repoScope, ScopeName: "acme/test",
		Target: env, Name: "NOBODY"}); !errors.Is(err, ErrSecretRefused) || !strings.Contains(err.Error(), "who made it") {
		t.Errorf("a declaration naming nobody: %v, want ErrSecretRefused", err)
	}

	// A LIST AT ITS BOUND IS DECLARED.
	declare(t, a, DeclareSecretRequest{Scope: orgScope, Target: env, Name: "AT_BOUND",
		Repositories: manyRepositories(256)})

	// EVERY WRITE NAMES WHO MADE IT.
	if err := a.PutSecretValue(t.Context(), SealedValue{SecretID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PriorVersion: 0, Version: 1,
		DataKeyID: strings.Repeat("d", 32), Sealed: "x"}, " "); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("a value naming nobody: %v, want ErrSecretRefused", err)
	}

	if err := a.RemoveSecret(t.Context(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("a removal naming nobody: %v, want ErrSecretRefused", err)
	}

	if err := a.SetSecretRepositories(t.Context(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", PolicySelected, nil,
		""); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("an access change naming nobody: %v, want ErrSecretRefused", err)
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

	if err := a.PutSecretValue(t.Context(), sealNext(t, a, ring, s, "v"), "test"); !errors.Is(err,
		ErrSecretRefused) {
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

		_, err := openSecret(t, ring, s)

		switch s.Name {
		case "FIRST":
			if err != nil {
				t.Errorf("the untouched row does not open: %v", err)
			}
		case "SECOND":
			if !errors.Is(err, sealing.ErrWrongKey) {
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
		_, err := tx.ExecContext(t.Context(), `DELETE FROM sealing_data_keys WHERE domain = 'workspace-secrets' AND owner LIKE 'owner:%'`)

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

	// A REMOVED DECLARATION IS GONE FOR EVERY WRITE, said as removed.
	if err := a.PutSecretValue(t.Context(), SealedValue{SecretID: s.ID, Scope: s.Scope, Target: s.Target, Name: s.Name,
		PriorVersion: 0, Version: 1,
		DataKeyID: strings.Repeat("d", 32), Sealed: "x"}, "test"); !errors.Is(err, ErrSecretNotFound) ||
		!strings.Contains(err.Error(), "was removed at") {
		t.Errorf("a value for a removed declaration: %v, want ErrSecretNotFound, said as removed", err)
	}

	if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected, nil, "test"); !errors.Is(err,
		ErrSecretNotFound) || !strings.Contains(err.Error(), "was removed at") {
		t.Errorf("an access change for a removed declaration: %v, want ErrSecretNotFound, said as removed", err)
	}

	// AND ITS ACCESS LIST GOES WITH IT.
	listed := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv,
		Name: "LISTED", Repositories: []SecretRepository{thisRepository}})
	if err := a.RemoveSecret(t.Context(), listed.ID, "test"); err != nil {
		t.Fatalf("RemoveSecret: %v", err)
	}

	if repos, err := a.SecretRepositories(t.Context(), listed.ID); err != nil || len(repos) != 0 {
		t.Errorf("a removed declaration's list: %+v, %v; want none", repos, err)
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

// A ROTATION RE-WRAPS EVERY DATA KEY UNDER THE NEW KEY AND EVERY VALUE STILL OPENS.
func TestARotationKeepsEveryValue(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, identity, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "rotate")

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "A"}), "a")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv,
		Name: "B", Repositories: []SecretRepository{thisRepository}}), "b")

	newKey, n := rotate(t, a, ring, identity, "test")
	if n != 2 {
		t.Fatalf("the rotation re-wrapped %d data keys, want 2", n)
	}

	if got := opened(t, a, ring, ws.ID); got["env A"] != "a" || got["env B"] != "b" {
		t.Errorf("after the rotation the workspace opened %v", got)
	}

	resolved, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	for i := range resolved.Secrets {
		if s := &resolved.Secrets[i]; s.KeyID != newKey {
			t.Errorf("%s's data key is still under %s", s.Name, s.KeyID)
		}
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

	// AN ORGANISATION'S POLICY IS WRITTEN: selected for another repository, then all.
	org := declare(t, a, DeclareSecretRequest{Scope: orgScope, Target: workspacesecret.TargetEnv, Name: "ORG",
		Repositories: []SecretRepository{otherRepo}})
	put(t, a, ring, org, "the organisation's")

	if got := opened(t, a, ring, ws.ID)["env ORG"]; got != "" {
		t.Fatalf("an organisation's secret for another repository reached the workspace: %q", got)
	}

	if err := a.SetSecretRepositories(t.Context(), org.ID, PolicyAll, nil, "test"); err != nil {
		t.Fatalf("SetSecretRepositories all: %v", err)
	}

	if got := opened(t, a, ring, ws.ID)["env ORG"]; got != "the organisation's" {
		t.Errorf("ORG = %q after its policy became all", got)
	}
}

// EVERY CHANGE IS IN THE AUDIT RECORD, in its own transaction, with names and never a
// value.
func TestEveryChangeIsAuditedWithoutItsValue(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	const value = "do-not-record-me-9f2c"

	s := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv, Name: "API_KEY",
		Repositories: []SecretRepository{thisRepository}, By: "operator alice"})
	put(t, a, ring, s, value)

	if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected, []SecretRepository{otherRepo},
		"operator alice"); err != nil {
		t.Fatalf("SetSecretRepositories: %v", err)
	}

	if err := a.RemoveSecret(t.Context(), s.ID, "operator alice"); err != nil {
		t.Fatalf("RemoveSecret: %v", err)
	}

	if err := a.RecordSecretRefusal(t.Context(), repoScope, workspacesecret.TargetEnv, "NODE_OPTIONS", "mallory",
		"reserved"); err != nil {
		t.Fatalf("RecordSecretRefusal: %v", err)
	}

	// ANOTHER OWNER'S EVENT, which that owner's scope does not list.
	declare(t, a, DeclareSecretRequest{Scope: workspacesecret.Owner(9919, 1), Target: workspacesecret.TargetEnv,
		Name: "ELSEWHERE", Repositories: []SecretRepository{thisRepository}, By: "operator carol"})

	events, err := a.SecretEvents(t.Context(), nil, 100)
	if err != nil {
		t.Fatalf("SecretEvents: %v", err)
	}

	var kinds []SecretEventKind

	for _, e := range events {
		if e.Name == "ELSEWHERE" {
			continue
		}

		kinds = append(kinds, e.Kind)

		if strings.Contains(e.Detail+e.Name+e.Actor, value) {
			t.Errorf("the audit record holds the value: %+v", e)
		}

		// EACH EVENT NAMES WHO, WHAT AND WHERE.
		switch e.Kind {
		case SecretEventRefuse:
			if e.Actor != "mallory" || e.Name != "NODE_OPTIONS" || e.Scope != repoScope.String() {
				t.Errorf("the refusal's event is %+v", e)
			}
		case SecretEventValueSet:
			if e.Actor != "operator test" || e.Name != "API_KEY" || e.SecretID != s.ID || e.Scope != ownerScope.String() {
				t.Errorf("the %s event is %+v", e.Kind, e)
			}
		default:
			if e.Actor != "operator alice" || e.Name != "API_KEY" || e.SecretID != s.ID || e.Scope != ownerScope.String() {
				t.Errorf("the %s event is %+v", e.Kind, e)
			}
		}
	}

	slices.Reverse(kinds)

	// THE KEYS' OWN EVENTS ARE SEALING'S (sealing_events), never this record's.
	want := []SecretEventKind{SecretEventDeclare, SecretEventValueSet, SecretEventAccess, SecretEventRemove,
		SecretEventRefuse}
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

	// THE STATEMENT'S OWN BOUND, whatever the caller then counts: two values, one row.
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "SECOND"}), "w")

	if err := a.db.View(t.Context(), func(tx querier) error {
		rows, err := state.ReadQueries(tx).ResolveWorkspaceSecrets(t.Context(),
			ledgerdb.ResolveWorkspaceSecretsParams{WorkspaceID: ws.ID, MaxRows: 1})
		if err != nil || len(rows) != 1 {
			t.Errorf("the statement bounded to one row answered %d, %v", len(rows), err)
		}

		return nil
	}); err != nil {
		t.Fatalf("View: %v", err)
	}

	for _, st := range []string{"destroyed", "failed", "mystery"} {
		setWorkspaceState(t, a, ws.ID, st)

		if err := a.db.View(t.Context(), func(tx querier) error {
			q := state.ReadQueries(tx)

			rows, err := q.ResolveWorkspaceSecrets(t.Context(), ledgerdb.ResolveWorkspaceSecretsParams{WorkspaceID: ws.ID, MaxRows: 100})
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

// A WINNER IN A SHAPE BILLET NEVER WRITES IS REFUSED FOR ITS NAME BEFORE ANYTHING IS
// FETCHED: an id the packed read could not carry, or a ciphertext no value of its
// target seals to. A wrapped data key's length is not held: a key in KMS wraps it in a
// blob of KMS's own length.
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

	// A NAME PAST GITHUB'S LONGEST, ENDING IN A DIGIT, would spill into the next
	// record's id; a name at the bound, GitHub's longest owner and repository, is
	// read back exactly beside the next.
	long := strings.Repeat("o", 39) + "/" + strings.Repeat("r", 99) + "7"
	if len(long) != secretRepositoryWidth {
		t.Fatalf("the name at the bound is %d characters, not %d", len(long), secretRepositoryWidth)
	}

	if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected,
		[]SecretRepository{{ID: 4242, Name: long + "1"}, {ID: 4343, Name: "acme/next"}}, "test"); !errors.Is(err,
		ErrSecretRefused) {
		t.Errorf("a repository name past %d characters: %v, want ErrSecretRefused", secretRepositoryWidth, err)
	}

	atBound := []SecretRepository{{ID: 4242, Name: long}, {ID: 4343, Name: "acme/next"}}
	if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected, atBound, "test"); err != nil {
		t.Fatalf("a repository name at the bound: %v", err)
	}

	if repos, err := a.SecretRepositories(t.Context(), s.ID); err != nil || !slices.Equal(repos, atBound) {
		t.Errorf("the list at the bound read back %+v, %v; want %+v", repos, err, atBound)
	}

	for _, name := range []string{"acme/caf\xc3\xa9", "acme/a\xc3\x80\x80\x80", "acme", "/x", "acme/a b", "acme/",
		"acme/" + strings.Repeat("r", 101), "acme/..", "ac_me/x"} {
		if err := a.SetSecretRepositories(t.Context(), s.ID, PolicySelected,
			[]SecretRepository{{ID: 4242, Name: name}}, "test"); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("repository name %q: %v, want ErrSecretRefused", name, err)
		}
	}
}

// A VALUE IS RECORDED ONLY AGAINST WHAT IT WAS SEALED FOR: the version it was sealed
// against, and the scope's data key it was sealed under. Anything else moved, so
// nothing is written and the caller seals again.
func TestAValueIsRecordedOnlyAgainstWhatItWasSealedFor(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})

	stale := sealNext(t, a, ring, s, "one")
	put(t, a, ring, s, "two")

	if err := a.PutSecretValue(t.Context(), stale, "test"); !errors.Is(err, ErrSecretValueMoved) ||
		!strings.Contains(err.Error(), "was sealed against") {
		t.Errorf("a value sealed against an older version: %v, want ErrSecretValueMoved by the version", err)
	}

	next := sealNext(t, a, ring, s, "three")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM sealing_data_keys`)

		return err
	}); err != nil {
		t.Fatalf("shred: %v", err)
	}

	if err := a.PutSecretValue(t.Context(), next, "test"); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("a value sealed under a data key since shredded: %v, want ErrSecretValueMoved", err)
	}

	// AND ANOTHER DATA KEY MADE FOR THE SCOPE SINCE: the value names the shredded one.
	if fresh := sealNext(t, a, ring, s, "four"); fresh.DataKeyID == next.DataKeyID {
		t.Fatal("the scope's new data key has the shredded one's id: the case proves nothing")
	}

	if err := a.PutSecretValue(t.Context(), next, "test"); !errors.Is(err, ErrSecretValueMoved) ||
		!strings.Contains(err.Error(), "was sealed under") {
		t.Errorf("a value sealed under a data key the scope no longer holds: %v, want ErrSecretValueMoved", err)
	}

	for name, v := range map[string]SealedValue{
		"a skipped version": withValue(next, func(v *SealedValue) { v.Version++ }),
		"no ciphertext":     withValue(next, func(v *SealedValue) { v.Sealed = "" }),
		"no data key":       withValue(next, func(v *SealedValue) { v.DataKeyID = "" }),
	} {
		if err := a.PutSecretValue(t.Context(), v, "test"); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}
	}

	// THE ONE VALUE RECORDED IS STILL THE ONE: version 1, every later write refused.
	if back, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || back.Version != 1 {
		t.Errorf("after the refused writes: %+v, %v; want version 1", back, err)
	}
}

// ALLOC'S COPY OF WHAT SEALING DEFINES IS SEALING'S: the domain it reads a scope's
// data key under, and what a seal adds to a value, which the union's bound counts.
// alloc may not import sealing, so a drift would show only as every value moved or
// every union miscounted; here it fails naming its cause.
func TestAllocsCopyOfSealingsWordsIsSealings(t *testing.T) {
	t.Parallel()

	if sealingDomainWorkspaceSecrets != string(sealing.DomainWorkspaceSecrets) {
		t.Errorf("alloc reads data keys under %q and sealing makes them under %q", sealingDomainWorkspaceSecrets,
			sealing.DomainWorkspaceSecrets)
	}

	dek, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	const n = 100

	place := sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: repoScope.SealingOwner(),
		DataKeyID: strings.Repeat("d", 32)}

	sealed, err := sealing.SealValue(dek, "0123456789abcdef0123456789abcdef", place, sealing.NewValue(make([]byte, n)))
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}

	padding := int64(len(sealed) - len(strings.TrimRight(sealed, "=")))
	if got := sealedPlaintext(int64(len(sealed)), padding); got != n {
		t.Errorf("a %d-byte value sealed to %d characters reads as %d bytes: alloc's seal overhead is not sealing's", n,
			len(sealed), got)
	}
}

// manyRepositories is n repositories of acme, each by its own id.
func manyRepositories(n int) []SecretRepository {
	out := make([]SecretRepository, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, SecretRepository{ID: int64(100000 + i), Name: fmt.Sprintf("acme/r%d", i)})
	}

	return out
}

// A WORKSPACE BILLET CANNOT RESOLVE FOR IS REFUSED, never answered as one receiving
// nothing: one in a state billet does not write, one whose owner was never recorded by
// GitHub's ids, and one that does not exist.
func TestAResolutionRefusesAWorkspaceItCannotResolveFor(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	g := publishedGolden(t, a, epoch)

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "API_KEY"}), "v")

	mystery, _ := createWorkspace(t, a, g, "mystery")
	setWorkspaceState(t, a, mystery.ID, "mystery")

	if _, err := a.ResolveWorkspaceSecrets(t.Context(), mystery.ID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a workspace in a state billet does not write: %v, want ErrWorkspaceRefused", err)
	}

	anonymous, _ := createWorkspace(t, a, g, "anonymous")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET owner_id = 0 WHERE id = $1`, anonymous.ID)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	if _, err := a.ResolveWorkspaceSecrets(t.Context(), anonymous.ID); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a workspace whose owner's id was never recorded: %v, want ErrWorkspaceRefused", err)
	}

	if _, err := a.ResolveWorkspaceSecrets(t.Context(), "ffffffffffffffffffffffffffffffff"); !errors.Is(err,
		ErrWorkspaceNotFound) {
		t.Errorf("a workspace that does not exist: %v, want ErrWorkspaceNotFound", err)
	}
}

func withValue(v SealedValue, change func(*SealedValue)) SealedValue {
	change(&v)

	return v
}

// A VALUE SEALED FOR ONE DECLARATION IS NEVER RECORDED IN ANOTHER'S ROW, of the same
// scope and version: the row would hold a value that never opens there.
func TestAValueIsNeverRecordedInAnotherDeclarationsRow(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	first := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "FIRST"})
	second := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "SECOND"})

	put(t, a, ring, second, "second's")

	forFirst := sealNext(t, a, ring, first, "first's")
	forFirst.SecretID = second.ID
	forFirst.PriorVersion, forFirst.Version = 1, 2

	if err := a.PutSecretValue(t.Context(), forFirst, "test"); !errors.Is(err, ErrSecretRefused) ||
		!strings.Contains(err.Error(), "was sealed for") {
		t.Errorf("a value sealed for FIRST recorded as SECOND's: %v, want it refused", err)
	}

	if back, err := a.WorkspaceSecret(t.Context(), second.ID); err != nil || back.Version != 1 {
		t.Errorf("SECOND after the refused write: %+v, %v; want version 1", back, err)
	}
}

// TWO FILES WHERE ONE WOULD BE THE OTHER'S DIRECTORY ARE BOTH REFUSED, whichever scope
// declared each, never delivered as a file and a directory of one name.
func TestFilesThatWouldBeEachOthersDirectoryAreRefused(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "nested")

	file := workspacesecret.TargetFile

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: file, Name: "config"}), "a file")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: file, Name: "config/token",
		Repositories: []SecretRepository{thisRepository}}), "inside it")
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: file, Name: "api/.env"}), "apart")

	got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	refused := map[string]bool{}
	for _, r := range got.Refused {
		refused[r.Name] = true
	}

	if !refused["config"] || !refused["config/token"] || len(got.Secrets) != 1 || got.Secrets[0].Name != "api/.env" {
		t.Errorf("delivered %+v and refused %+v; want only api/.env delivered and the nested pair refused",
			got.Secrets, got.Refused)
	}
}

// A CORRUPT ROW STILL COMPETES FOR ITS NAME, and a policy billet does not write grants
// nothing: an unset row carrying a ciphertext is refused rather than letting the
// repository's value stand in, and an owner's list with another policy reaches nothing.
func TestARowBilletNeverWritesNeitherHidesNorGrants(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "corrupt")

	env := workspacesecret.TargetEnv

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: env, Name: "API_KEY"}),
		"the repository's")

	owners := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: env, Name: "API_KEY",
		Repositories: []SecretRepository{thisRepository}})
	put(t, a, ring, owners, "the owner's")

	granted := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: env, Name: "GRANTED",
		Repositories: []SecretRepository{thisRepository}})
	put(t, a, ring, granted, "granted")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET value_state = 'unset' WHERE id = $1`,
			owners.ID); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET repository_policy = 'some' WHERE id = $1`,
			granted.ID)

		return err
	}); err != nil {
		t.Fatalf("stage: %v", err)
	}

	got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	for _, s := range got.Secrets {
		switch s.Name {
		case "API_KEY":
			t.Errorf("the repository's API_KEY stood in for the owner's corrupt row")
		case "GRANTED":
			t.Errorf("a list under a policy billet does not write granted %s", s.Name)
		}
	}

	if len(got.Refused) != 1 || got.Refused[0].Name != "API_KEY" {
		t.Errorf("refused %+v; want the owner's API_KEY", got.Refused)
	}
}

// A UNION PAST ITS COUNT IS REFUSED WHOLE, though every value is empty.
func TestAUnionPastItsCountIsRefused(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "many")

	for i := range maxUnionDeclarations {
		put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
			Name: fmt.Sprintf("V%d", i)}), "")
	}

	// AN OWNER'S OVERRIDE OF ONE NAME IS STILL 1,024 NAMES: the count is after precedence.
	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: workspacesecret.TargetEnv,
		Name: "V0", Repositories: []SecretRepository{thisRepository}}), "the owner's")

	if got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID); err != nil || len(got.Secrets) != maxUnionDeclarations {
		t.Fatalf("%d names, one overridden: %d delivered, %v", maxUnionDeclarations, len(got.Secrets), err)
	}

	put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv,
		Name: "ONE_MORE"}), "")

	if _, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID); !errors.Is(err, ErrSecretRefused) ||
		!strings.Contains(err.Error(), "declarations") {
		t.Errorf("a union of %d empty values: %v, want it refused by its count", maxUnionDeclarations+1, err)
	}
}

// AN UNSET ROW CARRYING ANYTHING, A VALUE AT VERSION ZERO, AND A REPOSITORY'S SECRET
// UNDER A POLICY BILLET DOES NOT WRITE each neither hides a wider value nor is delivered.
func TestARowCarryingWhatBilletNeverWritesIsRefused(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "partial")

	env := workspacesecret.TargetEnv

	stage := func(query string, args ...any) {
		t.Helper()

		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), query, args...)

			return err
		}); err != nil {
			t.Fatalf("stage: %v", err)
		}
	}

	for name, query := range map[string]string{
		"VALUE_AT":     `UPDATE workspace_secrets SET value_at = '2026-12-01T00:00:00Z' WHERE id = $1`,
		"STALE_REASON": `UPDATE workspace_secrets SET stale_reason = 'x' WHERE id = $1`,
		// A REAL VALUE, ITS DATA KEY HELD, AT A VERSION BILLET NEVER WRITES.
		"VERSION_ZERO": `UPDATE workspace_secrets SET version = 0 WHERE id = $1`,
	} {
		put(t, a, ring, declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: env, Name: name}),
			"the repository's")

		owners := declare(t, a, DeclareSecretRequest{Scope: ownerScope, Target: env, Name: name,
			Repositories: []SecretRepository{thisRepository}})

		if name == "VERSION_ZERO" {
			put(t, a, ring, owners, "the owner's")
		}

		stage(query, owners.ID)
	}

	repos := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: env, Name: "POLICY"})
	put(t, a, ring, repos, "under a policy billet does not write")
	stage(`UPDATE workspace_secrets SET repository_policy = 'some' WHERE id = $1`, repos.ID)

	got, err := a.ResolveWorkspaceSecrets(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("ResolveWorkspaceSecrets: %v", err)
	}

	if len(got.Secrets) != 0 {
		t.Errorf("delivered %+v; want nothing", got.Secrets)
	}

	refused := map[string]bool{}
	for _, r := range got.Refused {
		refused[r.Name] = true
	}

	for _, name := range []string{"VALUE_AT", "STALE_REASON", "VERSION_ZERO"} {
		if !refused[name] {
			t.Errorf("%s: the owner's row was not refused for its name: refused %+v", name, got.Refused)
		}
	}
}
