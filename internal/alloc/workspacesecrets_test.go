package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// keyed is a ring with one key installed and registered as the ledger's current one,
// as `billet workspaces secrets` makes the first.
func keyed(t *testing.T, a *Allocator) (*secretkeys.Ring, string, string) {
	t.Helper()

	identity := t.TempDir()
	ring := secretkeys.NewRing(identity, wsDeployment)
	id := installKey(t, identity)

	if err := a.RegisterSecretKey(t.Context(), id, "operator test"); err != nil {
		t.Fatalf("RegisterSecretKey: %v", err)
	}

	return ring, identity, id
}

func installKey(t *testing.T, identity string) string {
	t.Helper()

	id, err := secretkeys.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	k, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	if err := secretkeys.Install(durablefile.Installer{}, secretkeys.Dir(identity), wsDeployment, id, k); err != nil {
		t.Fatalf("Install: %v", err)
	}

	return id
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

func put(t *testing.T, a *Allocator, ring *secretkeys.Ring, s WorkspaceSecret, value string) {
	t.Helper()

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte(value)), "operator test",
		ring); err != nil {
		t.Fatalf("PutSecretValue %s: %v", s.Name, err)
	}
}

// opened is what a workspace receives, each value opened through the ring, keyed by
// target and name.
func opened(t *testing.T, a *Allocator, ring *secretkeys.Ring, workspaceID string) map[string]string {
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

		out[string(s.Target)+" "+s.Name] = string(v.Reveal())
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
	ring := secretkeys.NewRing(identity, wsDeployment)
	s := declare(t, a, DeclareSecretRequest{Scope: repoScope, Target: workspacesecret.TargetEnv, Name: "API_KEY"})

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte("v")), "test", ring); !errors.Is(
		err, ErrNoSecretKey) {
		t.Fatalf("a value with no key registered: %v, want ErrNoSecretKey", err)
	}

	if _, err := a.CurrentSecretKey(t.Context()); !errors.Is(err, ErrNoSecretKey) {
		t.Errorf("CurrentSecretKey with none: %v, want ErrNoSecretKey", err)
	}

	first, second := installKey(t, identity), installKey(t, identity)

	if err := a.RegisterSecretKey(t.Context(), first, "test"); err != nil {
		t.Fatalf("the first registration: %v", err)
	}

	if err := a.RegisterSecretKey(t.Context(), second, "test"); !errors.Is(err, ErrSecretKeyRefused) {
		t.Errorf("a second current key: %v, want ErrSecretKeyRefused", err)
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

	for _, s := range got.Secrets {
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

	newKey := installKey(t, identity)

	n, err := a.RotateSecretKey(t.Context(), newKey, "test", ring)
	if err != nil || n != 2 {
		t.Fatalf("RotateSecretKey = %d, %v; want 2 data keys re-wrapped", n, err)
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

	if _, err := a.RotateSecretKey(t.Context(), newKey, "test", ring); !errors.Is(err, ErrSecretKeyRefused) {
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

	newKey := installKey(t, identity)
	if _, err := a.RotateSecretKey(t.Context(), newKey, "test", ring); err != nil {
		t.Fatalf("RotateSecretKey: %v", err)
	}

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

	if _, err := a.RotateSecretKey(t.Context(), installKey(t, identity), "operator bob", ring); err != nil {
		t.Fatalf("RotateSecretKey: %v", err)
	}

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
