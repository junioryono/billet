package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// opReference is a reference in 1Password's grammar as billet writes it, by vault and
// item id, which alloc records without reading.
func opReference(field string) string {
	return "op://abcdefghijklmnopqrstuvwxyz/0123456789abcdefghijklmnop/" + field
}

func newID(t *testing.T) string {
	t.Helper()

	id, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	return id
}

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

	s, err := a.RegisterSource(t.Context(), RegisterSourceRequest{Kind: SourceOnePassword, Name: name,
		Token: sealToken(t, a, ring, scope, newID(t), 0, "ops_token"), By: "operator test"})
	if err != nil {
		t.Fatalf("RegisterSource %s at %s: %v", name, scope, err)
	}

	return s
}

func reference(t *testing.T, a *Allocator, src WorkspaceSecretSource, name string) WorkspaceSecret {
	t.Helper()

	return declare(t, a, DeclareSecretRequest{Scope: src.Scope, Target: workspacesecret.TargetEnv, Name: name,
		Source: SecretFromReference, SourceID: src.ID, Reference: opReference(name)})
}

// A SOURCE IS REGISTERED ONCE BY NAME AT AN OWNER'S OR A REPOSITORY'S SCOPE, under a
// name and a kind billet knows, with its token sealed under the scope's data key; and
// it is listed without its token, as it reads.
func TestASourceIsRegisteredOnceByNameAtItsScope(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	if src.Scope != repoScope || src.Kind != SourceOnePassword || src.SyncState != SourceNeverSynced ||
		src.TokenVersion != 1 || src.Revision != 0 || src.CreatedBy != "operator test" {
		t.Errorf("the source was recorded as %+v", src)
	}

	id := newID(t)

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
		"an organisation's": {Kind: SourceOnePassword, Name: "other",
			Token: sealToken(t, a, ring, orgScope, id, 0, "t"), By: "test"},
		"no ciphertext": {Kind: SourceOnePassword, Name: "other", By: "test",
			Token: func() SealedSourceToken { k := sealToken(t, a, ring, repoScope, id, 0, "t"); k.Sealed = ""; return k }()},
		"no data key": {Kind: SourceOnePassword, Name: "other", By: "test",
			Token: func() SealedSourceToken {
				k := sealToken(t, a, ring, repoScope, id, 0, "t")
				k.DataKeyID = "x"
				return k
			}()},
	} {
		if _, err := a.RegisterSource(t.Context(), req); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}
	}

	other := registerSource(t, a, ring, ownerScope, "vault")

	listed, err := a.ListWorkspaceSecretSources(t.Context(), &repoScope, 10)
	if err != nil || len(listed) != 1 || listed[0].ID != src.ID {
		t.Fatalf("repository's sources: %+v, %v; want only %s", listed, err, src.ID)
	}

	// LISTED AS IT READS, so a rotation from a listing is against the version there.
	if err := a.ReplaceSourceToken(t.Context(), sealToken(t, a, ring, repoScope, src.ID, 1, "t2"), "test"); err != nil {
		t.Fatal(err)
	}

	one, err := a.WorkspaceSecretSource(t.Context(), src.ID)
	if err != nil {
		t.Fatal(err)
	}

	listed, err = a.ListWorkspaceSecretSources(t.Context(), &repoScope, 10)
	if err != nil || len(listed) != 1 || listed[0] != one || one.TokenVersion != 2 || one.Revision != 1 {
		t.Errorf("listed %+v, read %+v, %v; want the same, at token 2 and revision 1", listed, one, err)
	}

	all, err := a.ListWorkspaceSecretSources(t.Context(), nil, 10)
	if err != nil || len(all) != 2 {
		t.Errorf("every source: %+v, %v; want %s and %s", all, err, src.ID, other.ID)
	}

	// A SCOPE THAT NAMES NO ONE IS REFUSED, never read as every scope.
	if none, err := a.ListWorkspaceSecretSources(t.Context(), &workspacesecret.Scope{}, 10); !errors.Is(err,
		ErrSecretRefused) {
		t.Errorf("a scope naming no one listed %+v, %v; want ErrSecretRefused", none, err)
	}
}

// A TOKEN SEALED UNDER A DATA KEY THAT IS NO LONGER THE SCOPE'S IS NOT RECORDED: it
// would never open.
func TestATokenSealedUnderAnotherDataKeyIsNotRecorded(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	tok := sealToken(t, a, ring, repoScope, newID(t), 0, "t")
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
// unknown one or a removed one, and one source is named by at most as many
// declarations as one sync records.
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
			Reference: opReference("credential"), By: "test"}); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
		}
	}

	if s := reference(t, a, mine, "API_KEY"); s.SourceID != mine.ID || s.ValueState != SecretUnset {
		t.Errorf("a reference to its own scope's source: %+v", s)
	}

	for i := 1; i < MaxSourceDeclarations; i++ {
		reference(t, a, mine, "V"+strings.Repeat("X", i))
	}

	if _, err := a.DeclareSecret(t.Context(), DeclareSecretRequest{Scope: repoScope, ScopeName: "acme/test",
		Target: workspacesecret.TargetEnv, Name: "ONE_TOO_MANY", Source: SecretFromReference, SourceID: mine.ID,
		Reference: opReference("credential"), By: "test"}); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("a reference past a source's bound: %v, want ErrSecretRefused", err)
	}

	if snap := snapshot(t, a, mine.ID); len(snap.Declarations) != MaxSourceDeclarations {
		t.Errorf("the source's snapshot holds %d declarations, want %d", len(snap.Declarations), MaxSourceDeclarations)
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

// synced is a sync of everything snap holds as it was read: each name in changed
// sealed as the next value after the version the snapshot holds, every other one
// unchanged at it.
func synced(t *testing.T, a *Allocator, ring sealing.Ring, snap SourceSnapshot, changed map[string]string) SyncedSource {
	t.Helper()

	dk, err := dataKeyFor(t, a, ring, secretsDomain, snap.Source.Scope.SealingOwner())
	if err != nil {
		t.Fatal(err)
	}

	out := SyncedSource{SourceID: snap.Source.ID, Revision: snap.Source.Revision, DataKeyID: snap.Token.DataKeyID,
		By: "operator test"}

	for i := range snap.Declarations {
		d := &snap.Declarations[i]

		v, ok := changed[d.Name]
		if !ok {
			out.Unchanged = append(out.Unchanged, UnchangedValue{SecretID: d.SecretID, Version: d.Version})

			continue
		}

		sealed, err := ring.SealValue(t.Context(), placeOf(dk), dk.Wrapped, secretPlace(d.SecretID, d.Scope, d.Target,
			d.Name, d.Version+1, dk.ID), sealing.NewValue([]byte(v)))
		if err != nil {
			t.Fatal(err)
		}

		out.Changed = append(out.Changed, SealedValue{SecretID: d.SecretID, Scope: d.Scope, Target: d.Target,
			Name: d.Name, PriorVersion: d.Version, Version: d.Version + 1, DataKeyID: dk.ID, Sealed: sealed})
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

func failed(snap SourceSnapshot) FailedSync {
	return FailedSync{SourceID: snap.Source.ID, Revision: snap.Source.Revision, Failure: SyncUnread,
		SecretID: snap.Declarations[0].SecretID, DataKeyID: snap.Token.DataKeyID}
}

// recordFailure records f, answering only the error: the words are asserted where a
// test reads them back.
func recordFailure(t *testing.T, a *Allocator, f FailedSync, by string) error {
	t.Helper()

	words, err := a.RecordSyncFailure(t.Context(), f, by)
	if err == nil && words == "" {
		t.Errorf("a recorded failure answered no words")
	}

	return err
}

// A SYNC IS RECORDED WHOLE OR NOT AT ALL: every declaration of its source once, at the
// version it has, over the revision it read; and what it records is delivered and
// opens.
func TestASyncIsRecordedWholeOrNotAtAll(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "sync")

	src := registerSource(t, a, ring, repoScope, "vault")
	first := reference(t, a, src, "FIRST")
	second := reference(t, a, src, "SECOND")

	snap := snapshot(t, a, src.ID)
	if len(snap.Declarations) != 2 || snap.Token.Version != 1 || snap.Token.Sealed == "" || snap.Source.Revision != 2 {
		t.Fatalf("the snapshot is %+v, want two declarations at revision 2", snap)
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

	stale := whole
	stale.Revision--

	for name, s := range map[string]SyncedSource{"one declaration short": partial, "one declaration twice": twice,
		"another revision": stale} {
		if err := a.RecordSync(t.Context(), s); !errors.Is(err, ErrSourceMoved) {
			t.Errorf("%s: %v, want ErrSourceMoved", name, err)
		}
	}

	// A VALUE IS THE NEXT VERSION OF THE DECLARATION IT WAS SEALED FOR, under the key
	// the token opened under.
	for name, change := range map[string]func(v *SealedValue){
		"a skipped version":   func(v *SealedValue) { v.Version++ },
		"another name":        func(v *SealedValue) { v.Name = "OTHER" },
		"no ciphertext":       func(v *SealedValue) { v.Sealed = "" },
		"another key's value": func(v *SealedValue) { v.DataKeyID = "0123456789abcdef0123456789abcdef" },
	} {
		bad := whole
		bad.Changed = append([]SealedValue(nil), whole.Changed...)
		change(&bad.Changed[0])

		if err := a.RecordSync(t.Context(), bad); !errors.Is(err, ErrSecretRefused) {
			t.Errorf("%s: %v, want ErrSecretRefused", name, err)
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

	// THE SAME SYNC AGAIN IS OVER A REVISION ITS OWN RECORD MOVED.
	if err := a.RecordSync(t.Context(), whole); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a sync recorded twice: %v, want ErrSourceMoved", err)
	}

	// A DECLARATION ADDED, OR REMOVED, WHILE A SYNC READ IS ONE IT DID NOT READ.
	snap = snapshot(t, a, src.ID)
	next := synced(t, a, ring, snap, map[string]string{"SECOND": "second's, rotated"})
	third := reference(t, a, src, "THIRD")

	if err := a.RecordSync(t.Context(), next); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a sync that missed a new declaration: %v, want ErrSourceMoved", err)
	}

	if err := a.RemoveSecret(t.Context(), third.ID, "test"); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordSync(t.Context(), next); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a sync over a set that moved and moved back: %v, want ErrSourceMoved", err)
	}

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID),
		map[string]string{"SECOND": "second's, rotated"})); err != nil {
		t.Fatalf("RecordSync of one change: %v", err)
	}

	if got := versions(t, a, first.ID, second.ID); got[0] != 1 || got[1] != 2 {
		t.Errorf("after one change the versions are %v, want [1 2]", got)
	}

	if got := opened(t, a, ring, ws.ID); got["env FIRST"] != "first's" || got["env SECOND"] != "second's, rotated" {
		t.Errorf("the workspace received %v", got)
	}
}

// A SYNC READ WITH A TOKEN SINCE REPLACED IS NOT RECORDED, whole or failed: its
// values, its outcome and the audit stay as the newer token left them.
func TestASyncReadWithAReplacedTokenIsNotRecorded(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")

	old := snapshot(t, a, src.ID)
	oldSync := synced(t, a, ring, old, map[string]string{"API_KEY": "read with the old token"})

	if err := a.ReplaceSourceToken(t.Context(), sealToken(t, a, ring, repoScope, src.ID, 1, "ops_new"), "test"); err != nil {
		t.Fatal(err)
	}

	before, err := a.SecretEvents(t.Context(), &repoScope, 100)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.RecordSync(t.Context(), oldSync); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a sync read with the old token: %v, want ErrSourceMoved", err)
	}

	if err := recordFailure(t, a, failed(old), "test"); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a failure read with the old token: %v, want ErrSourceMoved", err)
	}

	if got := versions(t, a, s.ID); got[0] != 0 {
		t.Errorf("a late sync wrote version %d", got[0])
	}

	after, err := a.SecretEvents(t.Context(), &repoScope, 100)
	if err != nil || len(after) != len(before) {
		t.Errorf("a late sync recorded %d events, %v", len(after)-len(before), err)
	}
}

// A LATE FAILURE NEVER MARKS STALE WHAT A NEWER SYNC RECORDED, and a late whole sync
// never clears a newer failure.
func TestALateOutcomeNeverOverwritesANewerOne(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID),
		map[string]string{"API_KEY": "v1"})); err != nil {
		t.Fatal(err)
	}

	// TWO SYNCS READ THE SAME SOURCE; THE SECOND TO FINISH IS RECORDED FIRST.
	read := snapshot(t, a, src.ID)

	if err := a.RecordSync(t.Context(), synced(t, a, ring, read, nil)); err != nil {
		t.Fatal(err)
	}

	if err := recordFailure(t, a, failed(read), "test"); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a late failure: %v, want ErrSourceMoved", err)
	}

	if back, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || back.ValueState != SecretCurrent {
		t.Errorf("a late failure staled a newer sync's value: %+v, %v", back, err)
	}

	read = snapshot(t, a, src.ID)

	if err := recordFailure(t, a, failed(read), "test"); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordSync(t.Context(), synced(t, a, ring, read, nil)); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a late whole sync: %v, want ErrSourceMoved", err)
	}

	if back, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || back.SyncState != SourceStale {
		t.Errorf("a late whole sync cleared a newer failure: %+v, %v", back, err)
	}

	// A FAILURE READ OVER A DECLARATION SINCE REMOVED IS OVER A SET THAT IS GONE.
	extra := reference(t, a, src, "EXTRA")
	read = snapshot(t, a, src.ID)

	if err := a.RemoveSecret(t.Context(), extra.ID, "test"); err != nil {
		t.Fatal(err)
	}

	if err := recordFailure(t, a, failed(read), "test"); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a failure over a removed declaration: %v, want ErrSourceMoved", err)
	}
}

// A SYNC WHOSE SCOPE'S DATA KEY WAS SHREDDED WHILE IT READ IS NOT RECORDED, not even
// one that changed nothing.
func TestASyncOverAShreddedDataKeyIsNotRecorded(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	reference(t, a, src, "API_KEY")

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID),
		map[string]string{"API_KEY": "v1"})); err != nil {
		t.Fatal(err)
	}

	read := snapshot(t, a, src.ID)
	unchanged := synced(t, a, ring, read, nil)

	if err := a.ShredDataKey(t.Context(), secretsDomain, repoScope.SealingOwner(), "operator test"); err != nil {
		t.Fatalf("ShredDataKey: %v", err)
	}

	if err := a.RecordSync(t.Context(), unchanged); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("an unchanged sync over a shredded key: %v, want ErrSecretValueMoved", err)
	}

	// A NEW DATA KEY MADE SINCE IS NOT THE ONE THE TOKEN OPENED UNDER.
	if _, err := dataKeyFor(t, a, ring, secretsDomain, repoScope.SealingOwner()); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordSync(t.Context(), unchanged); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("an unchanged sync under a newer key: %v, want ErrSecretValueMoved", err)
	}

	if back, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || back.Revision != read.Source.Revision {
		t.Errorf("a refused sync moved the source: %+v, %v", back, err)
	}
}

// A SYNC THAT COULD NOT READ KEEPS EVERY VALUE, STALE, in billet's own words and
// removing nothing; and the next whole sync makes them current again.
func TestASyncThatCouldNotReadKeepsEveryValueStale(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	ws, _ := createWorkspace(t, a, publishedGolden(t, a, epoch), "stale")

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID),
		map[string]string{"API_KEY": "v1"})); err != nil {
		t.Fatalf("RecordSync: %v", err)
	}

	read := snapshot(t, a, src.ID)

	for name, f := range map[string]FailedSync{
		"an unknown failure": {SourceID: src.ID, Revision: read.Source.Revision, Failure: "op said: s3cret",
			SecretID: s.ID, DataKeyID: read.Token.DataKeyID},
		"no declaration's id": {SourceID: src.ID, Revision: read.Source.Revision, Failure: SyncUnread,
			SecretID: "s3cret", DataKeyID: read.Token.DataKeyID},
		"no data key": {SourceID: src.ID, Revision: read.Source.Revision, Failure: SyncUnread,
			SecretID: s.ID},
		"no declaration": {SourceID: src.ID, Revision: read.Source.Revision, Failure: SyncUnread,
			DataKeyID: read.Token.DataKeyID},
		"a token's naming one": {SourceID: src.ID, Revision: read.Source.Revision, Failure: SyncTokenUnopened,
			SecretID: s.ID},
	} {
		if err := recordFailure(t, a, f, "test"); !errors.Is(err, ErrSecretRefused) ||
			strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v, want ErrSecretRefused quoting nothing it was given", name, err)
		}
	}

	if err := recordFailure(t, a, failed(read), "operator test"); err != nil {
		t.Fatalf("RecordSyncFailure: %v", err)
	}

	const words = "the source's CLI read no value (secret "

	back, err := a.WorkspaceSecret(t.Context(), s.ID)
	if err != nil || back.ValueState != SecretStale || !strings.HasPrefix(back.StaleReason, words) || back.Version != 1 {
		t.Errorf("a value a sync could not read: %+v, %v; want version 1, stale in billet's words", back, err)
	}

	if got := opened(t, a, ring, ws.ID); got["env API_KEY"] != "v1" {
		t.Errorf("a stale value is kept and delivered: %v", got)
	}

	if s, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || s.SyncState != SourceStale ||
		!strings.HasPrefix(s.SyncReason, words) {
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

// A VALUE IN NO STATE BILLET WRITES IS NEVER MADE CURRENT BY A SYNC: its source is
// refused until it is removed.
func TestAValueInAnUnknownStateIsNeverMadeCurrent(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID),
		map[string]string{"API_KEY": "v1"})); err != nil {
		t.Fatal(err)
	}

	read := snapshot(t, a, src.ID)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET value_state = 'restored' WHERE id = $1`, s.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.ReadSourceForSync(t.Context(), src.ID); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("a snapshot over an unknown state: %v, want ErrSecretRefused", err)
	}

	if err := a.RecordSync(t.Context(), synced(t, a, ring, read, nil)); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("an unchanged sync over an unknown state: %v, want ErrSecretRefused", err)
	}

	if back, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || back.ValueState != "restored" {
		t.Errorf("the value after a refused sync: %+v, %v", back, err)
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

	underAnother := sealToken(t, a, ring, repoScope, src.ID, 1, "ops_rotated")
	underAnother.DataKeyID = "0123456789abcdef0123456789abcdef"

	if err := a.ReplaceSourceToken(t.Context(), underAnother, "test"); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("a token under a key that is not the scope's: %v, want ErrSecretValueMoved", err)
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

	words, err := a.RecordSyncFailure(t.Context(), FailedSync{SourceID: src.ID, Revision: src.Revision,
		Failure: SyncTokenUnopened}, "operator test")
	if err != nil || words != "the source's token does not open under its scope's data key" {
		t.Fatalf("RecordSyncFailure = %q, %v", words, err)
	}

	if back, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || back.SyncReason != words {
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

// A FAILURE IS RECORDED ONLY UNDER THE KEY ITS TOKEN OPENED UNDER, AND ONLY FOR ONE OF
// ITS SOURCE'S DECLARATIONS; a token that never opened is recorded whatever the key.
func TestAFailureIsRecordedOnlyOverWhatItRead(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	reference(t, a, src, "API_KEY")
	other := registerSource(t, a, ring, repoScope, "other")
	elsewhere := reference(t, a, other, "ELSEWHERE")

	read := snapshot(t, a, src.ID)

	notMine := failed(read)
	notMine.SecretID = elsewhere.ID

	if err := recordFailure(t, a, notMine, "test"); !errors.Is(err, ErrSourceMoved) {
		t.Errorf("a failure naming another source's declaration: %v, want ErrSourceMoved", err)
	}

	if err := a.ShredDataKey(t.Context(), secretsDomain, repoScope.SealingOwner(), "operator test"); err != nil {
		t.Fatalf("ShredDataKey: %v", err)
	}

	if err := recordFailure(t, a, failed(read), "test"); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("a failure read under a shredded key: %v, want ErrSecretValueMoved", err)
	}

	if back, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || back.Revision != read.Source.Revision ||
		back.SyncState != SourceNeverSynced {
		t.Errorf("a refused failure moved the source: %+v, %v", back, err)
	}

	if err := recordFailure(t, a, FailedSync{SourceID: src.ID, Revision: read.Source.Revision,
		Failure: SyncTokenUnopened}, "test"); err != nil {
		t.Errorf("a token that does not open, after a shred: %v", err)
	}
}

// EVERY VALUE OF A SYNC IS UNDER THE KEY ITS TOKEN OPENED UNDER: a changed value
// sealed under another, a sync naming another, and an unchanged value held under
// another are each refused, and nothing moves.
func TestASyncsValuesAreAllUnderTheKeyItsTokenOpenedUnder(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	first := reference(t, a, src, "FIRST")
	reference(t, a, src, "SECOND")

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID),
		map[string]string{"FIRST": "1", "SECOND": "2"})); err != nil {
		t.Fatal(err)
	}

	read := snapshot(t, a, src.ID)

	const other = "0123456789abcdef0123456789abcdef"

	changedElsewhere := synced(t, a, ring, read, map[string]string{"FIRST": "1, again"})
	changedElsewhere.Changed[0].DataKeyID = other

	if err := a.RecordSync(t.Context(), changedElsewhere); !errors.Is(err, ErrSecretRefused) {
		t.Errorf("a changed value under another key: %v, want ErrSecretRefused", err)
	}

	namedElsewhere := synced(t, a, ring, read, nil)
	namedElsewhere.DataKeyID = other

	if err := a.RecordSync(t.Context(), namedElsewhere); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("a sync naming another key: %v, want ErrSecretValueMoved", err)
	}

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET data_key_id = $1 WHERE id = $2`, other,
			first.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.RecordSync(t.Context(), synced(t, a, ring, read, nil)); !errors.Is(err, ErrSecretValueMoved) {
		t.Errorf("an unchanged value under another key: %v, want ErrSecretValueMoved", err)
	}

	if back, err := a.WorkspaceSecretSource(t.Context(), src.ID); err != nil || back.Revision != read.Source.Revision {
		t.Errorf("a refused sync moved the source: %+v, %v", back, err)
	}

	if got := versions(t, a, first.ID); got[0] != 1 {
		t.Errorf("a refused sync wrote version %d", got[0])
	}
}

// A FAILED SYNC LEAVES A DECLARATION WITH NO VALUE YET UNSET, never stale: a stale
// value is one a sync may call unchanged, and it has none.
func TestAFailedSyncLeavesAnUnsetValueUnset(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")

	if err := recordFailure(t, a, failed(snapshot(t, a, src.ID)), "test"); err != nil {
		t.Fatal(err)
	}

	if back, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || back.ValueState != SecretUnset {
		t.Errorf("an unset value after a failed sync: %+v, %v; want unset", back, err)
	}

	if err := a.RecordSync(t.Context(), synced(t, a, ring, snapshot(t, a, src.ID), nil)); !errors.Is(err,
		ErrSourceMoved) {
		t.Errorf("an unset value called unchanged after a failure: %v, want ErrSourceMoved", err)
	}
}

// A REFERENCE WHOSE SOURCE IS NOT STANDING IS STILL REMOVED: removal is an explicit
// act nothing refuses, whatever its source became.
func TestAReferenceWhoseSourceIsGoneIsStillRemoved(t *testing.T) {
	a, _ := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)

	src := registerSource(t, a, ring, repoScope, "vault")
	s := reference(t, a, src, "API_KEY")

	// A ROW NAMING A SOURCE NO LONGER THERE, as a ledger writer could leave one.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_secrets SET source_id = $1 WHERE id = $2`,
			"0123456789abcdef0123456789abcdef", s.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := a.RemoveSecret(t.Context(), s.ID, "test"); err != nil {
		t.Errorf("removing a reference whose source is gone: %v", err)
	}

	if back, err := a.WorkspaceSecret(t.Context(), s.ID); err != nil || back.RemovedAt == "" {
		t.Errorf("the reference after its removal: %+v, %v", back, err)
	}
}
