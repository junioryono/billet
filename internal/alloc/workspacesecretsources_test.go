package alloc

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// sealToken seals token as source id's next token after prior under scope's data key,
// made when the scope has none, before any transaction, as internal/app does.
func sealToken(t *testing.T, a *Allocator, ring sealing.Ring, scope workspacesecret.Scope, id string, prior int64,
	token string,
) SealedSourceToken {
	t.Helper()

	dk, err := dataKeyFor(t, a, ring, secretsDomain, scope.SealingOwner())
	if err != nil {
		t.Fatalf("dataKeyFor %s: %v", scope, err)
	}

	place := sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: scope.SealingOwner(), DataKeyID: dk.ID}
	for _, f := range workspacesecret.SourceTokenFields(id, prior+1) {
		place.Fields = append(place.Fields, sealing.Field{Name: f.Name, Value: f.Value})
	}

	sealed, err := ring.SealValue(t.Context(), placeOf(dk), dk.Wrapped, place, sealing.NewValue([]byte(token)))
	if err != nil {
		t.Fatalf("seal the token: %v", err)
	}

	return SealedSourceToken{SourceID: id, Scope: scope, PriorVersion: prior, Version: prior + 1, DataKeyID: dk.ID,
		Sealed: sealed}
}

func registerSource(t *testing.T, a *Allocator, ring sealing.Ring, scope workspacesecret.Scope,
	name string,
) WorkspaceSecretSource {
	t.Helper()

	id, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	s, err := a.RegisterSource(t.Context(), RegisterSourceRequest{Kind: SourceOnePassword, Name: name,
		Token: sealToken(t, a, ring, scope, id, 0, "ops_token"), By: "operator test"})
	if err != nil {
		t.Fatalf("RegisterSource %s at %s: %v", name, scope, err)
	}

	return s
}

func reference(t *testing.T, a *Allocator, src WorkspaceSecretSource, name string) WorkspaceSecret {
	t.Helper()

	return declare(t, a, DeclareSecretRequest{Scope: src.Scope, Target: workspacesecret.TargetEnv, Name: name,
		Source: SecretFromReference, SourceID: src.ID, Reference: "op://vault/item/" + name})
}

// A SOURCE IS REGISTERED ONCE BY NAME AT ITS SCOPE, under a name and a kind billet
// knows, with its token sealed under the scope's data key; and it is listed without
// its token.
func TestASourceIsRegisteredOnceByNameAtItsScope(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	if src.Scope != repoScope || src.Kind != SourceOnePassword || src.SyncState != SourceNeverSynced ||
		src.TokenVersion != 1 || src.CreatedBy != "operator test" {
		t.Errorf("the source was recorded as %+v", src)
	}

	id, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	for name, req := range map[string]RegisterSourceRequest{
		"the same name again": {Kind: SourceOnePassword, Name: "vault",
			Token: sealToken(t, a, ring, repoScope, id, 0, "t"), By: "test"},
		"an unknown kind": {Kind: "vault9000", Name: "other",
			Token: sealToken(t, a, ring, repoScope, id, 0, "t"), By: "test"},
		"a name with capitals": {Kind: SourceOnePassword, Name: "Vault",
			Token: sealToken(t, a, ring, repoScope, id, 0, "t"), By: "test"},
		"a name with a leading hyphen": {Kind: SourceOnePassword, Name: "-v",
			Token: sealToken(t, a, ring, repoScope, id, 0, "t"), By: "test"},
		"no one": {Kind: SourceOnePassword, Name: "other", Token: sealToken(t, a, ring, repoScope, id, 0, "t")},
		"a later token": {Kind: SourceOnePassword, Name: "other",
			Token: sealToken(t, a, ring, repoScope, id, 1, "t"), By: "test"},
		"no id": {Kind: SourceOnePassword, Name: "other",
			Token: sealToken(t, a, ring, repoScope, "not-an-id", 0, "t"), By: "test"},
	} {
		if _, err := a.RegisterSource(t.Context(), req); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}
	}

	other := registerSource(t, a, ring, ownerScope, "vault")

	listed, err := a.ListWorkspaceSecretSources(t.Context(), &repoScope, 10)
	if err != nil || len(listed) != 1 || listed[0].ID != src.ID {
		t.Errorf("repository's sources: %+v, %v; want only %s", listed, err, src.ID)
	}

	all, err := a.ListWorkspaceSecretSources(t.Context(), nil, 10)
	if err != nil || len(all) != 2 {
		t.Errorf("every source: %+v, %v; want %s and %s", all, err, src.ID, other.ID)
	}
}

// A TOKEN SEALED UNDER A DATA KEY THAT IS NO LONGER THE SCOPE'S IS NOT RECORDED: it
// would never open.
func TestATokenSealedUnderAnotherDataKeyIsNotRecorded(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	id, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	tok := sealToken(t, a, ring, repoScope, id, 0, "t")
	tok.DataKeyID = "0123456789abcdef0123456789abcdef"

	if _, err := a.RegisterSource(t.Context(), RegisterSourceRequest{Kind: SourceOnePassword, Name: "vault",
		Token: tok, By: "test"}); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("a token under another data key: %v, want ErrSecretValueMoved", err)
	}

	if listed, err := a.ListWorkspaceSecretSources(t.Context(), nil, 10); err != nil || len(listed) != 0 {
		t.Errorf("a refused source was recorded: %+v, %v", listed, err)
	}
}

// A REFERENCE NAMES A STANDING SOURCE OF ITS OWN SCOPE, never another scope's, an
// unknown one or a removed one.
func TestAReferenceNamesAStandingSourceOfItsOwnScope(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	mine := registerSource(t, a, ring, repoScope, "vault")
	owners := registerSource(t, a, ring, ownerScope, "vault")
	gone := registerSource(t, a, ring, repoScope, "gone")

	if err := a.RemoveSource(t.Context(), gone.ID, "test"); err != nil {
		t.Fatalf("RemoveSource: %v", err)
	}

	for name, id := range map[string]string{
		"another scope's source": owners.ID,
		"an unknown source":      "0123456789abcdef0123456789abcdef",
		"a removed source":       gone.ID,
	} {
		if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: repoScope, ScopeName: "acme/test",
			Target: workspacesecret.TargetEnv, Name: "API_KEY", Source: SecretFromReference, SourceID: id,
			Reference: "op://vault/item/credential", By: "test"}); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}
	}

	if s := reference(t, a, mine, "API_KEY"); s.SourceID != mine.ID || s.ValueState != SecretUnset {
		t.Errorf("a reference to its own scope's source: %+v", s)
	}
}

// A SOURCE A DECLARATION NAMES IS NOT REMOVED; once none does, its removal erases its
// token from the ledger, and no sync reads it again.
func TestASourceIsRemovedOnlyOnceNothingNamesIt(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")

	if err := a.RemoveSource(t.Context(), src.ID, "test"); !errors.Is(err, ErrSecretRefused) {
		t.Fatalf("removing a source a declaration names: %v, want ErrSecretRefused", err)
	}

	if err := a.RemoveSecret(t.Context(), s.ID, "test"); err != nil {
		t.Fatalf("RemoveSecret: %v", err)
	}

	if err := a.RemoveSource(t.Context(), src.ID, "test"); err != nil {
		t.Fatalf("RemoveSource: %v", err)
	}

	var sealed string
	if err := a.db.View(t.Context(), func(tx querier) error {
		return tx.QueryRowContext(t.Context(), `SELECT sealed_token FROM workspace_secret_sources WHERE id = $1`,
			src.ID).Scan(&sealed)
	}); err != nil || sealed != "" {
		t.Errorf("a removed source's token is %q, %v; want erased", sealed, err)
	}

	if _, err := a.ReadSourceForSync(t.Context(), src.ID); !errors.Is(err, ErrSourceNotFound) {
		t.Errorf("a sync of a removed source: %v, want ErrSourceNotFound", err)
	}

	if err := a.RemoveSource(t.Context(), src.ID, "test"); !errors.Is(err, ErrSourceNotFound) {
		t.Errorf("a second removal: %v, want ErrSourceNotFound", err)
	}
}

// synced is a sync of everything snap holds, each name in changed sealed as its next
// value and every other one unchanged.
func synced(t *testing.T, a *Allocator, ring sealing.Ring, snap SourceSnapshot, changed map[string]string) SyncedSource {
	t.Helper()

	out := SyncedSource{SourceID: snap.Source.ID, TokenVersion: snap.Token.Version, By: "operator test"}

	for i := range snap.Declarations {
		d := &snap.Declarations[i]

		v, ok := changed[d.Name]
		if !ok {
			out.Unchanged = append(out.Unchanged, UnchangedValue{SecretID: d.SecretID, Version: d.Version})

			continue
		}

		s, err := a.WorkspaceSecret(t.Context(), d.SecretID)
		if err != nil {
			t.Fatal(err)
		}

		out.Changed = append(out.Changed, sealNext(t, a, ring, s, v))
	}

	return out
}

func snapshot(t *testing.T, a *Allocator, id string) SourceSnapshot {
	t.Helper()

	snap, err := a.ReadSourceForSync(t.Context(), id)
	if err != nil {
		t.Fatalf("ReadSourceForSync: %v", err)
	}

	return snap
}

func versions(t *testing.T, a *Allocator, ids ...string) []int64 {
	t.Helper()

	out := make([]int64, 0, len(ids))

	for _, id := range ids {
		s, err := a.WorkspaceSecret(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}

		out = append(out, s.Version)
	}

	return out
}

// A SYNC IS RECORDED WHOLE OR NOT AT ALL: every declaration of its source once, at the
// version it has, with the token it was read with; and what it records is delivered
// and opens.
func TestASyncIsRecordedWholeOrNotAtAll(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "sync")

	src := registerSource(t, a, ring, repoScope, "vault")
	first := reference(t, a, src, "FIRST")
	second := reference(t, a, src, "SECOND")

	snap := snapshot(t, a, src.ID)
	if len(snap.Declarations) != 2 || snap.Token.Version != 1 || snap.Token.Sealed == "" {
		t.Fatalf("the snapshot is %+v", snap)
	}

	// AN UNSET VALUE IS NEVER UNCHANGED: it has no value to keep.
	if err := a.RecordSync(t.Context(), synced(t, a, ring, snap, map[string]string{"FIRST": "1"})); !errors.Is(err,
		ErrSourceMoved) {
		t.Errorf("a sync calling an unset value unchanged: %v, want ErrSourceMoved", err)
	}

	whole := synced(t, a, ring, snap, map[string]string{"FIRST": "first's", "SECOND": "second's"})

	partial := whole
	partial.Changed = whole.Changed[:1]

	twice := whole
	twice.Changed = append([]SealedValue{whole.Changed[0]}, whole.Changed...)

	oldToken := whole
	oldToken.TokenVersion = 2

	for name, s := range map[string]SyncedSource{"one declaration short": partial, "one declaration twice": twice,
		"another token": oldToken} {
		if err := a.RecordSync(t.Context(), s); !errors.Is(err, ErrSourceMoved) {
			t.Errorf("%s: %v, want ErrSourceMoved", name, err)
		}
	}

	if got := versions(t, a, first.ID, second.ID); got[0] != 0 || got[1] != 0 {
		t.Fatalf("a refused sync wrote versions %v", got)
	}

	if err := a.RecordSync(t.Context(), whole); err != nil {
		t.Fatalf("RecordSync: %v", err)
	}

	if got := opened(t, a, ring, ws.ID); got["env FIRST"] != "first's" || got["env SECOND"] != "second's" {
		t.Errorf("the workspace received %v", got)
	}

	if s, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || s.SyncState != SourceSynced {
		t.Errorf("the source after a sync: %+v, %v", s, err)
	}

	// THE SAME SYNC AGAIN IS AGAINST VERSIONS THAT MOVED.
	if err := a.RecordSync(t.Context(), whole); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a sync recorded twice: %v, want ErrSourceMoved", err)
	}

	// A DECLARATION ADDED WHILE A SYNC READ IS ONE IT DID NOT READ.
	snap = snapshot(t, a, src.ID)
	next := synced(t, a, ring, snap, map[string]string{"SECOND": "second's, rotated"})
	third := reference(t, a, src, "THIRD")

	if err := a.RecordSync(t.Context(), next); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a sync that missed a new declaration: %v, want ErrSourceMoved", err)
	}

	if err := a.RemoveSecret(t.Context(), third.ID, "test"); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordSync(t.Context(), next); err != nil {
		t.Fatalf("RecordSync of one change: %v", err)
	}

	if got := versions(t, a, first.ID, second.ID); got[0] != 1 || got[1] != 2 {
		t.Errorf("after one change the versions are %v, want [1 2]", got)
	}

	if got := opened(t, a, ring, ws.ID); got["env FIRST"] != "first's" || got["env SECOND"] != "second's, rotated" {
		t.Errorf("the workspace received %v", got)
	}
}

// A SYNC THAT COULD NOT READ KEEPS EVERY VALUE, STALE, removing nothing; and the next
// whole sync makes them current again.
func TestASyncThatCouldNotReadKeepsEveryValueStale(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "stale")

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")
	unset := reference(t, a, src, "NEVER_READ")

	if err := a.RecordSyncFailure(t.Context(), src.ID, "op could not read", "operator test"); err != nil {
		t.Fatalf("RecordSyncFailure: %v", err)
	}

	snap := snapshot(t, a, src.ID)
	if err := a.RecordSync(t.Context(), synced(t, a, ring, snap, map[string]string{"API_KEY": "v1",
		"NEVER_READ": "n"})); err != nil {
		t.Fatalf("RecordSync: %v", err)
	}

	if err := a.RemoveSecret(t.Context(), unset.ID, "test"); err != nil {
		t.Fatal(err)
	}

	for name, reason := range map[string]string{"no reason": "", "two lines": "a\nb",
		"past its bound": string(make([]byte, maxSyncReason+1))} {
		if err := a.RecordSyncFailure(t.Context(), src.ID, reason, "test"); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}
	}

	if err := a.RecordSyncFailure(t.Context(), src.ID, "op could not read", "operator test"); err != nil {
		t.Fatalf("RecordSyncFailure: %v", err)
	}

	back, err := a.WorkspaceSecret(t.Context(), s.ID)
	if err != nil || back.ValueState != SecretStale || back.StaleReason != "op could not read" || back.Version != 1 {
		t.Errorf("a value a sync could not read: %+v, %v; want version 1, stale with the reason", back, err)
	}

	if got := opened(t, a, ring, ws.ID); got["env API_KEY"] != "v1" {
		t.Errorf("a stale value is kept and delivered: %v", got)
	}

	if s, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || s.SyncState != SourceStale ||
		s.SyncReason != "op could not read" {
		t.Errorf("the source after a failed sync: %+v, %v", s, err)
	}

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID), nil)); err != nil {
		t.Fatalf("RecordSync unchanged: %v", err)
	}

	if back, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || back.ValueState != SecretCurrent ||
		back.StaleReason != "" || back.Version != 1 {
		t.Errorf("an unchanged value read again: %+v, %v; want current at version 1", back, err)
	}
}

// A REPLACED TOKEN IS ITS SOURCE'S NEXT VERSION, of its own scope, once.
func TestAReplacedTokenIsItsSourcesNextVersion(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	next := sealToken(t, a, ring, repoScope, src.ID, 1, "ops_rotated")

	elsewhere := sealToken(t, a, ring, ownerScope, src.ID, 1, "ops_rotated")
	if err := a.ReplaceSourceToken(t.Context(), elsewhere, "test"); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("a token sealed for another scope: %v, want ErrSecretRefused", err)
	}

	if err := a.ReplaceSourceToken(t.Context(), next, "test"); err != nil {
		t.Fatalf("ReplaceSourceToken: %v", err)
	}

	if err := a.ReplaceSourceToken(t.Context(), next, "test"); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("the same replacement twice: %v, want ErrSourceMoved", err)
	}

	if snap := snapshot(t, a, src.ID); snap.Token.Version != 2 || snap.Token.Sealed != next.Sealed {
		t.Errorf("the token after a replacement is version %d", snap.Token.Version)
	}
}

// THE AUDIT RECORDS A SOURCE'S REGISTRATION, ITS SYNCS AND ITS REMOVAL, by name and
// never a token.
func TestTheAuditRecordsASourcesLife(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")

	if err := a.RecordSyncFailure(t.Context(), src.ID, "op could not read", "operator test"); err != nil {
		t.Fatal(err)
	}

	if err := a.RemoveSource(t.Context(), src.ID, "operator test"); err != nil {
		t.Fatal(err)
	}

	events, err := a.SecretEvents(t.Context(), &repoScope, 10)
	if err != nil {
		t.Fatal(err)
	}

	var kinds []SecretEventKind

	for _, e := range events {
		if e.Name != "vault" {
			t.Errorf("an event names %q, not the source", e.Name)
		}

		kinds = append(kinds, e.Kind)
	}

	want := []SecretEventKind{SecretEventSource, SecretEventSync, SecretEventSource}
	if len(kinds) != len(want) {
		t.Fatalf("the audit holds %v, want %v newest first", kinds, want)
	}

	for i := range want {
		if kinds[len(kinds)-1-i] != want[i] {
			t.Errorf("the audit holds %v, want %v oldest first", kinds, want)
		}
	}

	var n int
	if err := a.db.View(t.Context(), func(tx querier) error {
		return tx.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_secret_events WHERE detail LIKE '%ops_%'`).
			Scan(&n)
	}); err != nil || n != 0 {
		t.Errorf("%d events quote a token, %v", n, err)
	}
}
