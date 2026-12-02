package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
)

// appQuotas and appCeilings are the quotas the tests register with and hold them
// to.
var (
	appQuotas   = application.Quotas{Contexts: 1000, ConcurrentSessions: 5, SessionsPerMinute: 30}
	appCeilings = application.Quotas{Contexts: 100_000, ConcurrentSessions: 1000, SessionsPerMinute: 600}
)

// mustRead is a read's answer, the test failing at once on a read that failed: an
// empty answer from a failed read would otherwise pass for one that found nothing.
func mustRead[T any](t *testing.T) func(T, error) T {
	t.Helper()

	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatalf("read: %v", err)
		}

		return v
	}
}

// newApp registers an application named backend for the organisation acme.
func newApp(t *testing.T, a *Allocator) Application {
	t.Helper()

	app, err := a.CreateApplication(t.Context(), NewApplication{Name: "backend",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	return app
}

// keyFor is a key of app whose secret is "key-"+n.
func keyFor(app Application, n string, scopes ...string) NewApplicationKey {
	if len(scopes) == 0 {
		scopes = []string{"browser:sessions"}
	}

	return NewApplicationKey{ApplicationID: app.ID, Hash: hashOf("key-" + n), Prefix: prefixOf(n),
		Label: "key " + n, Scopes: scopes, By: "operator ops"}
}

// prefixOf is the listed prefix keyFor gives n: its first eight characters, padded
// with x.
func prefixOf(n string) string {
	return "bak_" + strings.ReplaceAll(fmt.Sprintf("%-8s", n)[:8], " ", "x")
}

// AN APPLICATION IS REGISTERED ONCE BY ITS NAME, read back by id or name, and
// recorded; removing it ends it for good, revokes every key in the same write and
// frees its name, and nothing more is written to it.
func TestAnApplicationIsRegisteredOnceAndRemovedForGood(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()

	app := newApp(t, a)
	if _, err := a.CreateApplication(ctx, NewApplication{Name: "backend",
		Owner:  ApplicationOwner{ID: 7, Login: "other", Type: "User"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"}); !errors.Is(err, ErrApplicationNameTaken) {
		t.Fatalf("a second application named backend: %v", err)
	}

	got, err := a.Application(ctx, app.ID)
	if err != nil || got.Name != "backend" || got.Owner.ID != 4242 || got.Quotas != appQuotas || !got.Stands() ||
		!got.CreatedAt.Equal(now) {
		t.Fatalf("read back as %+v, %v", got, err)
	}
	if named, err := a.ApplicationNamed(ctx, "backend"); err != nil || named.ID != app.ID {
		t.Errorf("named backend: %+v, %v", named, err)
	}
	if _, err := a.Application(ctx, strings.Repeat("0", 32)); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("an unknown application: %v", err)
	}

	k1 := keyFor(app, "one")
	k1.Prefix = prefixOf("one")
	k2 := keyFor(app, "two")
	k2.Prefix = prefixOf("two")
	// EACH WRITE A SECOND APART, so the events' order is the writes' order.
	for _, k := range []NewApplicationKey{k1, k2} {
		now = now.Add(time.Second)
		if _, err := a.CreateApplicationKey(ctx, k); err != nil {
			t.Fatalf("CreateApplicationKey: %v", err)
		}
	}

	now = now.Add(time.Minute)
	revoked, err := a.RemoveApplication(ctx, app.ID, "operator ops")
	if err != nil || revoked != 2 {
		t.Fatalf("RemoveApplication revoked %d, %v; want both keys", revoked, err)
	}
	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.Stands() || !got.RemovedAt.Equal(now) || got.RemovedBy != "operator ops" {
		t.Errorf("a removed application reads as %+v", got)
	}
	keys, err := a.ApplicationKeys(ctx, app.ID, 10)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys after removal: %v, %v", keys, err)
	}
	for _, k := range keys {
		if k.StandsAt(now) || k.RevokedReason != ApplicationKeyApplicationRemoved || k.ApplicationRemovedAt.IsZero() {
			t.Errorf("a key outlived its application: %+v", k)
		}
	}

	if _, err := a.RemoveApplication(ctx, app.ID, "operator ops"); !errors.Is(err, ErrApplicationRemoved) {
		t.Errorf("a second removal: %v", err)
	}
	five := 5
	if _, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{Contexts: &five}, appCeilings,
		"operator ops"); !errors.Is(err, ErrApplicationRemoved) {
		t.Errorf("quotas of a removed application: %v", err)
	}
	k3 := keyFor(app, "three")
	k3.Prefix = prefixOf("three")
	if _, err := a.CreateApplicationKey(ctx, k3); !errors.Is(err, ErrApplicationRemoved) {
		t.Errorf("a key of a removed application: %v", err)
	}
	if _, err := a.ApplicationNamed(ctx, "backend"); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a removed application is still named: %v", err)
	}
	again := newApp(t, a)
	if again.ID == app.ID {
		t.Error("the name's second application is the first")
	}

	events, err := a.ApplicationEvents(ctx, app.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		if e.Actor != "operator ops" {
			t.Errorf("event %s by %q", e.Kind, e.Actor)
		}
	}
	want := []string{application.EventRemoved, application.EventKeyCreated, application.EventKeyCreated,
		application.EventCreated}
	if !slices.Equal(kinds, want) {
		t.Errorf("events %v; want %v", kinds, want)
	}
}

// A KEY IS KEPT AS ITS HASH, READ WITH ITS APPLICATION, AND REVOKED ONCE: the
// watch reads it revoked, its use is recorded only ever later and never after its
// revocation, an expired key stands no more, and the sweep forgets only what ended
// before its bound.
func TestAKeyIsKeptAsItsHashAndRevokedOnce(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	n := keyFor(app, "one", "browser:sessions", "events:read")
	n.Prefix = prefixOf("one")
	n.ExpiresAt = now.Add(48 * time.Hour)
	made, err := a.CreateApplicationKey(ctx, n)
	if err != nil {
		t.Fatal(err)
	}

	k, err := a.ApplicationKeyByHash(ctx, hashOf("key-one"))
	switch {
	case err != nil:
		t.Fatal(err)
	case k.ID != made.ID || k.ApplicationID != app.ID || k.ApplicationName != "backend" || k.Prefix != prefixOf("one"),
		strings.Join(k.Scopes, " ") != "browser:sessions events:read", !k.ExpiresAt.Equal(n.ExpiresAt),
		!k.StandsAt(now), k.StandsAt(n.ExpiresAt):
		t.Fatalf("the key reads as %+v", k)
	}
	if _, err := a.ApplicationKeyByHash(ctx, hashOf("key-none")); !errors.Is(err, ErrApplicationKeyNotFound) {
		t.Errorf("an unknown key: %v", err)
	}

	used := now.Add(time.Minute)
	if err := a.TouchApplicationKey(ctx, made.ID, used); err != nil {
		t.Fatal(err)
	}
	if err := a.TouchApplicationKey(ctx, made.ID, now); err != nil {
		t.Fatal(err)
	}
	if k := mustRead[ApplicationKey](t)(a.ApplicationKey(ctx, made.ID)); !k.LastUsedAt.Equal(used) {
		t.Errorf("last used %v after a later and an earlier touch; want the later", k.LastUsedAt)
	}

	now = now.Add(2 * time.Minute)
	if ok, err := a.RevokeApplicationKey(ctx, made.ID, ApplicationKeyRevoked, "operator ops"); !ok || err != nil {
		t.Fatalf("the first revocation: %v, %v", ok, err)
	}
	if ok, err := a.RevokeApplicationKey(ctx, made.ID, ApplicationKeyRevoked, "someone else"); ok || err != nil {
		t.Errorf("a second revocation: %v, %v", ok, err)
	}
	k = mustRead[ApplicationKey](t)(a.ApplicationKey(ctx, made.ID))
	if k.StandsAt(now) || !k.RevokedAt.Equal(now) || k.RevokedBy != "operator ops" {
		t.Errorf("a revoked key reads as %+v", k)
	}
	if err := a.TouchApplicationKey(ctx, made.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if k := mustRead[ApplicationKey](t)(a.ApplicationKey(ctx, made.ID)); !k.LastUsedAt.Equal(used) {
		t.Errorf("a revoked key's use was recorded: %v", k.LastUsedAt)
	}

	ended, err := a.ApplicationKeysEndedSince(ctx, now.Add(-time.Second), "", 10)
	if err != nil || len(ended) != 1 || ended[0].ID != made.ID || !ended[0].RevokedAt.Equal(now) {
		t.Errorf("ended since: %+v, %v", ended, err)
	}
	if ended := mustRead[[]EndedApplicationKey](t)(a.ApplicationKeysEndedSince(ctx, now, made.ID, 10)); len(ended) != 0 {
		t.Errorf("past the cursor: %+v", ended)
	}

	// THE SWEEP: a key revoked before the bound goes, one standing stays, and an
	// expired one goes once its expiry is before the bound.
	standing := keyFor(app, "two")
	standing.Prefix = prefixOf("two")
	expiring := keyFor(app, "three")
	expiring.Prefix = prefixOf("three")
	expiring.ExpiresAt = now.Add(time.Hour)
	for _, k := range []NewApplicationKey{standing, expiring} {
		if _, err := a.CreateApplicationKey(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := a.ForgetApplicationKeysBefore(ctx, now); err != nil || n != 0 {
		t.Errorf("a sweep before anything ended forgot %d, %v", n, err)
	}
	if n, err := a.ForgetApplicationKeysBefore(ctx, now.Add(2*time.Hour)); err != nil || n != 2 {
		t.Errorf("a sweep past the revocation and the expiry forgot %d, %v; want 2", n, err)
	}
	if keys := mustRead[[]ApplicationKey](t)(a.ApplicationKeys(ctx, app.ID, 10)); len(keys) != 1 || keys[0].Prefix != prefixOf("two") {
		t.Errorf("after the sweep: %+v", keys)
	}
}

// AN APPLICATION HOLDS AT MOST application.MaxStandingKeys, counted in the write:
// keys made at once never pass it, and a revoked or expired key frees its place.
func TestAnApplicationHoldsABoundedNumberOfKeys(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	const tries = application.MaxStandingKeys + 6
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		made    []string
		refused int
	)
	for i := range tries {
		wg.Add(1)
		go func() {
			defer wg.Done()

			n := keyFor(app, fmt.Sprintf("k%07d", i))
			k, err := a.CreateApplicationKey(ctx, n)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				made = append(made, k.ID)
			case errors.Is(err, ErrTooManyApplicationKeys):
				refused++
			default:
				t.Errorf("key %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if len(made) != application.MaxStandingKeys || refused != tries-application.MaxStandingKeys {
		t.Fatalf("%d made, %d refused; want %d and %d", len(made), refused, application.MaxStandingKeys,
			tries-application.MaxStandingKeys)
	}

	if _, err := a.RevokeApplicationKey(ctx, made[0], ApplicationKeyRevoked, "operator ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateApplicationKey(ctx, keyFor(app, "freed000")); err != nil {
		t.Errorf("a key once one was revoked: %v", err)
	}
	if _, err := a.CreateApplicationKey(ctx, keyFor(app, "full0000")); !errors.Is(err, ErrTooManyApplicationKeys) {
		t.Errorf("a key past the bound again: %v", err)
	}

	// AN EXPIRED KEY FREES ITS PLACE TOO, once its expiry has passed and not before.
	if _, err := a.RevokeApplicationKey(ctx, made[1], ApplicationKeyRevoked, "operator ops"); err != nil {
		t.Fatal(err)
	}
	expiring := keyFor(app, "expiring")
	expiring.ExpiresAt = now.Add(time.Minute)
	if _, err := a.CreateApplicationKey(ctx, expiring); err != nil {
		t.Fatalf("a key that expires: %v", err)
	}
	if _, err := a.CreateApplicationKey(ctx, keyFor(app, "early000")); !errors.Is(err, ErrTooManyApplicationKeys) {
		t.Errorf("a key before the other's expiry: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := a.CreateApplicationKey(ctx, keyFor(app, "after000")); err != nil {
		t.Errorf("a key once the other expired: %v", err)
	}
}

// A STANDING KEY IS LISTED BEFORE THE HISTORY OF ROTATIONS, however many newer
// keys were made and revoked since.
func TestAStandingKeyIsListedFirst(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	old, err := a.CreateApplicationKey(ctx, keyFor(app, "oldkey00"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		now = now.Add(time.Minute)
		k, err := a.CreateApplicationKey(ctx, keyFor(app, fmt.Sprintf("rot%05d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.RevokeApplicationKey(ctx, k.ID, ApplicationKeyRevoked, "operator ops"); err != nil {
			t.Fatal(err)
		}
	}

	// AND A NEWER KEY THAT EXPIRED, never revoked, is history too.
	expiring := keyFor(app, "expired0")
	expiring.ExpiresAt = now.Add(time.Minute)
	if _, err := a.CreateApplicationKey(ctx, expiring); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)

	if keys := mustRead[[]ApplicationKey](t)(a.ApplicationKeys(ctx, app.ID, 1)); len(keys) != 1 ||
		keys[0].ID != old.ID {
		t.Errorf("a list of one holds %+v; want the standing key", keys)
	}
}

// QUOTAS ARE HELD TO THEIR CEILING, a change leaves the quotas it does not name as
// they stand in the ledger when it writes, so two operators' changes of different
// quotas both land, and each change is recorded.
func TestAnApplicationsQuotasAreHeldToTheirCeiling(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	// TWO CHANGES OF DIFFERENT QUOTAS, each made from what its operator read before
	// the other's landed: neither undoes the other.
	now = now.Add(time.Second)
	sessions, perMinute := 50, 120
	if _, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{ConcurrentSessions: &sessions}, appCeilings,
		"operator one"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	got, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{SessionsPerMinute: &perMinute}, appCeilings,
		"operator two")
	raised := application.Quotas{Contexts: appQuotas.Contexts, ConcurrentSessions: 50, SessionsPerMinute: 120}
	if err != nil || got != raised {
		t.Fatalf("the second change answered %+v, %v; want %+v", got, err, raised)
	}
	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.Quotas != raised {
		t.Errorf("quotas read as %+v; want both changes", got.Quotas)
	}

	past := appCeilings.ConcurrentSessions + 1
	if _, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{ConcurrentSessions: &past}, appCeilings,
		"operator ops"); err == nil {
		t.Error("quotas past the ceiling were written")
	}
	if _, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{}, appCeilings, "operator ops"); err == nil {
		t.Error("a change naming no quota was taken")
	}
	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.Quotas != raised {
		t.Errorf("a refused change wrote %+v", got.Quotas)
	}
	if _, err := a.CreateApplication(ctx, NewApplication{Name: "greedy",
		Owner:  ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"},
		Quotas: application.Quotas{Contexts: 1, ConcurrentSessions: past, SessionsPerMinute: 1}, Ceilings: appCeilings,
		By: "operator ops"}); err == nil {
		t.Error("an application past the ceiling was registered")
	}

	events := mustRead[[]ApplicationEvent](t)(a.ApplicationEvents(ctx, app.ID, 1))
	if len(events) != 1 || events[0].Kind != application.EventQuotasChanged ||
		!strings.Contains(events[0].Detail, "concurrent sessions 50") {
		t.Errorf("the change recorded %+v", events)
	}
}

// A KEY IS REVOKED BY ITS ID'S START OR ITS LISTED PREFIX, resolved among those not
// revoked in the write that revokes it: a name two keys answer to revokes neither,
// one none answers to revokes nothing, and a revoked key answers to no name.
func TestAKeyIsRevokedByItsIDOrItsPrefix(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	made := func(n string) ApplicationKey {
		t.Helper()
		k, err := a.CreateApplicationKey(ctx, keyFor(app, n))
		if err != nil {
			t.Fatal(err)
		}

		return k
	}
	standing := func(k ApplicationKey) bool {
		t.Helper()

		return mustRead[ApplicationKey](t)(a.ApplicationKey(ctx, k.ID)).RevokedAt.IsZero()
	}

	byPrefix, byID, whole := made("one"), made("two"), made("three")
	for _, c := range []struct {
		name string
		k    ApplicationKey
	}{{prefixOf("one"), byPrefix}, {byID.ID[:8], byID}, {whole.ID, whole}} {
		id, err := a.RevokeApplicationKeyNamed(ctx, c.name, ApplicationKeyRevoked, "operator ops")
		if err != nil || id != c.k.ID || standing(c.k) {
			t.Errorf("%s revoked %s, %v; want %s revoked", c.name, id, err, c.k.ID)
		}
	}

	if _, err := a.RevokeApplicationKeyNamed(ctx, "bak_nothing0", ApplicationKeyRevoked, "operator ops"); !errors.Is(
		err, ErrApplicationKeyNotFound) {
		t.Errorf("an unknown prefix: %v", err)
	}
	if _, err := a.RevokeApplicationKeyNamed(ctx, whole.ID, ApplicationKeyRevoked, "operator ops"); !errors.Is(err,
		ErrApplicationKeyNotFound) {
		t.Errorf("a revoked key's id: %v", err)
	}

	// TWO KEYS ANSWERING TO ONE LISTED PREFIX: neither is revoked.
	twin1, twin2 := keyFor(app, "twin1"), keyFor(app, "twin2")
	twin1.Prefix, twin2.Prefix = "bak_samesame", "bak_samesame"
	k1, err := a.CreateApplicationKey(ctx, twin1)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := a.CreateApplicationKey(ctx, twin2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.RevokeApplicationKeyNamed(ctx, "bak_samesame", ApplicationKeyRevoked, "operator ops"); !errors.Is(
		err, ErrApplicationKeyAmbiguous) || !standing(k1) || !standing(k2) {
		t.Errorf("an ambiguous prefix: %v; both must still stand", err)
	}
}

// WHAT IS NOT THE SHAPE THE LEDGER KEEPS IS REFUSED BEFORE ANYTHING IS WRITTEN.
func TestAnApplicationsWritesRefuseWhatTheyCannotKeep(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	// EACH REFUSAL IN ITS OWN WORDS, so the migration's CHECKs, which refuse a zero
	// owner id or quota too, can never stand in for the rule they back.
	owner := ApplicationOwner{ID: 1, Login: "acme", Type: "Organization"}
	for name, c := range map[string]struct {
		n    NewApplication
		want string
	}{
		"no name": {NewApplication{Owner: owner, Quotas: appQuotas, Ceilings: appCeilings, By: "x"},
			"a name is required"},
		"a control name": {NewApplication{Name: "a\nb", Owner: owner, Quotas: appQuotas, Ceilings: appCeilings,
			By: "x"}, "printable"},
		"no owner id": {NewApplication{Name: "n", Owner: ApplicationOwner{Login: "acme", Type: "User"},
			Quotas: appQuotas, Ceilings: appCeilings, By: "x"}, "owner is a GitHub account by its numeric id"},
		"an owner type": {NewApplication{Name: "n", Owner: ApplicationOwner{ID: 1, Login: "acme", Type: "Bot"},
			Quotas: appQuotas, Ceilings: appCeilings, By: "x"}, "owner is a GitHub account by its numeric id"},
		"no actor": {NewApplication{Name: "n", Owner: owner, Quotas: appQuotas, Ceilings: appCeilings},
			"names who made it"},
		"a zero quota": {NewApplication{Name: "n", Owner: owner, Quotas: application.Quotas{Contexts: 1},
			Ceilings: appCeilings, By: "x"}, "quota is 0; it is at least 1"},
		"an id for a name": {NewApplication{Name: strings.Repeat("ab", 16), Owner: owner, Quotas: appQuotas,
			Ceilings: appCeilings, By: "x"}, "not 32 hexadecimal digits"},
		"an id in capitals": {NewApplication{Name: strings.Repeat("AB", 16), Owner: owner, Quotas: appQuotas,
			Ceilings: appCeilings, By: "x"}, "not 32 hexadecimal digits"},
	} {
		if _, err := a.CreateApplication(ctx, c.n); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want a refusal saying %q", name, err, c.want)
		}
	}

	good := keyFor(app, "good0000")
	for name, c := range map[string]struct {
		mutate func(*NewApplicationKey)
		want   string
		is     error
	}{
		"no hash":         {func(k *NewApplicationKey) { k.Hash = "" }, "kept as its SHA-256", nil},
		"a prefix":        {func(k *NewApplicationKey) { k.Prefix = "bat_abcdefgh" }, "listed by bak_", nil},
		"no scope":        {func(k *NewApplicationKey) { k.Scopes = nil }, "between one and sixteen scopes", nil},
		"unsorted scopes": {func(k *NewApplicationKey) { k.Scopes = []string{"events:read", "browser:sessions"} }, "sorted, each once", nil},
		"a scope twice":   {func(k *NewApplicationKey) { k.Scopes = []string{"browser:sessions", "browser:sessions"} }, "sorted, each once", nil},
		"a spaced scope":  {func(k *NewApplicationKey) { k.Scopes = []string{"browser:sessions events:read"} }, "not spelled as a scope", nil},
		"a control label": {func(k *NewApplicationKey) { k.Label = "a\tb" }, "a key's label", nil},
		"an expiry past":  {func(k *NewApplicationKey) { k.ExpiresAt = now }, "expires after it is made", nil},
		"an unknown app":  {func(k *NewApplicationKey) { k.ApplicationID = strings.Repeat("1", 32) }, "", ErrApplicationNotFound},
	} {
		k := good
		c.mutate(&k)
		_, err := a.CreateApplicationKey(ctx, k)
		switch {
		case c.is != nil && !errors.Is(err, c.is):
			t.Errorf("%s: %v; want %v", name, err, c.is)
		case c.is == nil && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v; want a refusal saying %q", name, err, c.want)
		}
	}
	if keys := mustRead[[]ApplicationKey](t)(a.ApplicationKeys(ctx, app.ID, 10)); len(keys) != 0 {
		t.Errorf("refused keys were written: %+v", keys)
	}
	if _, err := a.CreateApplicationKey(ctx, good); err != nil {
		t.Errorf("the good key: %v", err)
	}
}

// A KEY'S SCOPES ARE READ ON THE ONE SEPARATOR THEIR WRITER USES: a row whose
// scopes another writer joined with a tab reads as one element, which the edge
// then refuses, never as two scopes it grants.
func TestAKeysScopesAreReadOnTheirWritersSeparator(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	made, err := a.CreateApplicationKey(ctx, keyFor(app, "tab", "browser:sessions"))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE application_keys SET scopes = $1 WHERE key_id = $2`,
			"browser:contexts\tevents:read", made.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	k, err := a.ApplicationKey(ctx, made.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(k.Scopes) != 1 || k.Scopes[0] != "browser:contexts\tevents:read" {
		t.Errorf("a tab-joined row read as %q", k.Scopes)
	}
}

// A STANDING APPLICATION IS LISTED BEFORE EVERY REMOVED ONE, however many newer
// ones were registered and removed since, so a bounded list never hides one that
// still holds keys.
func TestAStandingApplicationIsListedFirst(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	old := newApp(t, a)

	for i := range 3 {
		now = now.Add(time.Minute)
		app, err := a.CreateApplication(ctx, NewApplication{Name: fmt.Sprintf("short-lived-%d", i),
			Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
			Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.RemoveApplication(ctx, app.ID, "operator ops"); err != nil {
			t.Fatal(err)
		}
	}

	if apps := mustRead[[]Application](t)(a.Applications(ctx, 1)); len(apps) != 1 || apps[0].ID != old.ID {
		t.Errorf("a list of one holds %+v; want the standing application", apps)
	}
}

// A LOWERED CEILING NEVER LOWERS A QUOTA NOBODY NAMED (#1117): an application raised
// to 900 concurrent sessions, after the ceiling came down to 100, still takes a
// change of its rate, and keeps its 900; a change naming the sessions is held to
// the 100.
func TestALoweredCeilingNeverLowersAQuotaNobodyNamed(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	app := newApp(t, a)

	raised := 900
	if _, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{ConcurrentSessions: &raised}, appCeilings,
		"operator ops"); err != nil {
		t.Fatal(err)
	}

	lowered := appCeilings
	lowered.ConcurrentSessions = 100
	perMinute := 60
	got, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{SessionsPerMinute: &perMinute}, lowered,
		"operator ops")
	if err != nil || got.ConcurrentSessions != 900 || got.SessionsPerMinute != 60 {
		t.Fatalf("a change of the rate under a lowered ceiling answered %+v, %v; want sessions kept at 900", got, err)
	}
	if got := mustRead[Application](t)(a.Application(ctx, app.ID)); got.Quotas.ConcurrentSessions != 900 {
		t.Errorf("the quota nobody named read as %d", got.Quotas.ConcurrentSessions)
	}

	named := 500
	if _, err := a.SetApplicationQuotas(ctx, app.ID, QuotaChange{ConcurrentSessions: &named}, lowered,
		"operator ops"); err == nil {
		t.Error("a named quota past today's ceiling was written")
	}
}

// EVERY APPLICATION IS LISTED BY PAGES (#1113): a page of two at a time, each after
// the last of the one before, reaches every application exactly once, standing
// ones first and each set newest first, however many there are.
func TestEveryApplicationIsListedByPages(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()

	// TIES ON THE SECOND: each pair is made at one instant, so a page boundary
	// falling between them is ordered by id alone.
	type made struct {
		id      string
		at      time.Time
		removed bool
	}
	var all []made
	for i := range 7 {
		if i%2 == 0 {
			now = now.Add(time.Minute)
		}
		app, err := a.CreateApplication(ctx, NewApplication{Name: fmt.Sprintf("app-%d", i),
			Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
			Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
		if err != nil {
			t.Fatal(err)
		}
		gone := i%3 == 1
		if gone {
			if _, err := a.RemoveApplication(ctx, app.ID, "operator ops"); err != nil {
				t.Fatal(err)
			}
		}
		all = append(all, made{id: app.ID, at: now, removed: gone})
	}
	slices.SortFunc(all, func(x, y made) int {
		switch {
		case x.removed != y.removed:
			if x.removed {
				return 1
			}

			return -1
		case !x.at.Equal(y.at):
			return y.at.Compare(x.at)
		}

		return strings.Compare(y.id, x.id)
	})
	want := make([]string, 0, len(all))
	for _, m := range all {
		want = append(want, m.id)
	}

	// PAGES OF ONE AND OF TWO: a page of one splits every same-instant pair across a
	// page boundary, so the id's place in the order is what continues it.
	for _, size := range []int{1, 2} {
		var got []string
		var after *ApplicationCursor
		for range 20 {
			page := mustRead[[]Application](t)(a.ApplicationsAfter(ctx, after, size))
			for _, ap := range page {
				got = append(got, ap.ID)
			}
			if len(page) < size {
				break
			}
			at := CursorAfter(&page[len(page)-1])
			after = &at
		}

		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("pages of %d listed %v; want %v, standing first and each newest first", size, got, want)
		}
	}
}

// A PAGE CONTINUES WHERE THE LAST ENDED EVEN WHEN ITS LAST APPLICATION WAS REMOVED
// SINCE: the cursor is the place the page read, so the standing applications after
// it are listed next, never skipped for the removed ones.
func TestAPageContinuesPastAnApplicationRemovedSince(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()

	for i := range 3 {
		now = now.Add(time.Minute)
		if _, err := a.CreateApplication(ctx, NewApplication{Name: fmt.Sprintf("app-%d", i),
			Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
			Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"}); err != nil {
			t.Fatal(err)
		}
	}

	first := mustRead[[]Application](t)(a.ApplicationsAfter(ctx, nil, 2))
	if len(first) != 2 {
		t.Fatalf("the first page read %d", len(first))
	}
	at := CursorAfter(&first[1])
	if _, err := a.RemoveApplication(ctx, first[1].ID, "operator ops"); err != nil {
		t.Fatal(err)
	}

	// THE WHOLE NEXT PAGE: the standing one after the cursor, then the application
	// removed since among the removed ones. A live listing lists it twice, which a
	// reader counting applications answers by their ids; it never skips one.
	next := mustRead[[]Application](t)(a.ApplicationsAfter(ctx, &at, 2))
	if len(next) != 2 || !next[0].RemovedAt.IsZero() || next[1].ID != first[1].ID || next[1].RemovedAt.IsZero() {
		t.Errorf("the page after an application removed since read %+v; want the standing one after it, then "+
			"the removed one", next)
	}
}
