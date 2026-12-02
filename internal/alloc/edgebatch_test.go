package alloc

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// A BATCH OF GRANTS AND KEYS IS READ IN ONE STATEMENT (#1114): every id that names
// one is answered, with what its single read answers, and an id that names none is
// absent, as is an id that is no edge id; a batch past EdgeReadBatch is refused
// before the ledger is asked.
func TestAGrantsAndKeysAreReadInOneBatch(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()
	signedInAt(t, a, now)

	if err := a.CreateEdgeToken(ctx, tokenFor(sessionA, now), 100); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateEdgeToken(ctx, tokenFor(sessionB, now), 100); err != nil {
		t.Fatal(err)
	}
	if _, err := a.EndEdgeToken(ctx, sessionB, EdgeTokenRevoked, "operator ops"); err != nil {
		t.Fatal(err)
	}
	unknown := strings.Repeat("c", 32)

	tokens := mustRead[[]EdgeToken](t)(a.EdgeTokensByID(ctx, []string{sessionA, unknown, sessionB}))
	ids := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		ids = append(ids, tok.ID)
		single := mustRead[EdgeToken](t)(a.EdgeToken(ctx, tok.ID))
		if tok.StandsAt(now) != single.StandsAt(now) || !tok.EndedAt.Equal(single.EndedAt) {
			t.Errorf("token %s read in a batch as %+v, alone as %+v", tok.ID, tok, single)
		}
	}
	slices.Sort(ids)
	if strings.Join(ids, " ") != sessionA+" "+sessionB {
		t.Errorf("a batch of two grants and an unknown id answered %v", ids)
	}

	app := newApp(t, a)
	one, err := a.CreateApplicationKey(ctx, keyFor(app, "one"))
	if err != nil {
		t.Fatal(err)
	}
	keys := mustRead[[]ApplicationKey](t)(a.ApplicationKeysByID(ctx, []string{unknown, one.ID}))
	if len(keys) != 1 || keys[0].ID != one.ID || keys[0].ApplicationName != "backend" {
		t.Errorf("a batch of a key and an unknown id answered %+v", keys)
	}

	tooMany := make([]string, EdgeReadBatch+1)
	for i := range tooMany {
		tooMany[i] = unknown
	}
	if _, err := a.ApplicationKeysByID(ctx, tooMany); err == nil {
		t.Error("a batch past EdgeReadBatch was read")
	}
	if got, err := a.EdgeTokensByID(ctx, []string{"not-an-id", sessionA}); err != nil || len(got) != 1 ||
		got[0].ID != sessionA {
		t.Errorf("a batch holding something not an edge id answered %+v, %v; want the grant it names", got, err)
	}
}
