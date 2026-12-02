package alloc

import (
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// THIS PACKAGE'S TESTS ARE THE CAPACITY CONFORMANCE SUITE, AND THEY RUN AGAINST
// EITHER BACKEND.
//
// internal/alloc holds the rules a second engine could break without failing to
// compile: escrow before advertising, the fencing epoch, capacity charged on
// COALESCE(node, target_node), custody staying charged until evidence, and the
// quiescence answer `billet local down` stops services on. Every one of them is
// a property of a TRANSACTION, and the transaction is exactly what differs
// between a file with a write lock and a server with an advisory one.
//
// ONE CHOKE POINT rather than a parallel suite: `BILLET_TEST_LEDGER=postgres go
// test ./internal/alloc` is the SAME tests, so a rule added here is covered on
// both engines without anybody having to remember to add it twice. A second
// suite is the two-pins problem wearing a test's clothes.
const (
	ledgerEnv      = "BILLET_TEST_LEDGER"
	postgresDSNEnv = "BILLET_TEST_POSTGRES_DSN"
)

// testingPostgres reports whether this run was asked for the PostgreSQL backend.
func testingPostgres() bool {
	return strings.EqualFold(os.Getenv(ledgerEnv), "postgres")
}

// openTestLedger opens the ledger this run is exercising.
//
// SQLite unless asked otherwise, so an ordinary `go test ./...` is unchanged and
// needs nothing installed. Asked for PostgreSQL with no server, it FAILS rather
// than skipping: the variable is an explicit request, and answering it with a
// quiet SQLite run would report a conformance pass for an engine nothing
// touched.
func openTestLedger(tb testing.TB) *state.DB {
	tb.Helper()

	db, _ := openTestLedgerPair(tb, false)

	return db
}

// openTestLedgerPair opens the ledger, and optionally a SECOND handle on the
// same one — which is what an operator command against a running control plane
// is.
//
// THE TWO BACKENDS DISAGREE ABOUT WHAT "THE SAME LEDGER" MEANS, which is why
// this is here rather than at the call sites: on SQLite it is the same DIRECTORY
// opened without the exclusive lock, and on PostgreSQL it is the same DSN, from
// a different directory, potentially from a different machine.
func openTestLedgerPair(tb testing.TB, wantSecond bool) (*state.DB, *state.DB) {
	tb.Helper()

	if !testingPostgres() {
		dir := ledgertest.Dir(tb)

		first := mustOpen(tb, func() (*state.DB, error) { return state.Open(tb.Context(), dir) })
		if !wantSecond {
			return first, nil
		}

		second := mustOpen(tb, func() (*state.DB, error) { return state.OpenAdmin(tb.Context(), dir) })

		return first, second
	}

	dsn := requireTestSchema(tb)

	first := mustOpen(tb, func() (*state.DB, error) {
		return state.OpenPostgres(tb.Context(), tb.TempDir(), dsn)
	})

	if !wantSecond {
		return first, nil
	}

	// A DIFFERENT STATE DIRECTORY, because the two handles stand for two
	// processes: the directory lock is per host and is not what is under test.
	second := mustOpen(tb, func() (*state.DB, error) {
		return state.OpenPostgresAdmin(tb.Context(), tb.TempDir(), dsn)
	})

	return first, second
}

func mustOpen(tb testing.TB, open func() (*state.DB, error)) *state.DB {
	tb.Helper()

	db, err := open()
	if err != nil {
		tb.Fatalf("open the test ledger: %v", err)
	}

	tb.Cleanup(func() { _ = db.Close() })

	return db
}

// requireTestSchema hands back a DSN naming a ledger of its own: a database copied
// from a template this binary migrated once (ledgertest.PostgresDSN, #1241).
//
// ONE PER CALL, because these tests assume a ledger nobody else is writing to,
// which is what a deployment gets, and a test that opens the ledger more than
// once is opening more than one DEPLOYMENT, each with its own fleet and its own
// leases; on PostgreSQL two of them on one ledger would be two control planes,
// which the controller exclusion refuses. The copy keeps the ledger in a schema
// of its own, so every catalogue question the backend asks is still scoped to
// current_schema().
func requireTestSchema(tb testing.TB) state.DSN {
	tb.Helper()

	dsn := os.Getenv(postgresDSNEnv)
	if dsn == "" {
		tb.Fatalf("%s asks for the PostgreSQL backend and %s is unset, so this run would have "+
			"quietly exercised SQLite and reported a PostgreSQL pass", ledgerEnv, postgresDSNEnv)
	}

	return ledgertest.PostgresDSN(tb, dsn)
}

// skipOnPostgres skips a test that asserts something about SQLITE ITSELF.
//
// A SKIP THAT PASSES QUIETLY IS THE FAILURE MODE THIS PACKAGE CARES ABOUT, so
// this exists for exactly one situation and takes the reason as an argument: a
// test whose SUBJECT is one engine's own behaviour rather than billet's rule.
// Those cannot be translated, only written again for the other engine, and
// pretending otherwise would either fail the conformance run over no defect or
// weaken the assertion until it says nothing on either.
//
// Everything else in this package runs on both. Two tests use this.
func skipOnPostgres(t *testing.T, why string) {
	t.Helper()

	if testingPostgres() {
		t.Skip("this asserts SQLite's own behaviour: " + why)
	}
}
