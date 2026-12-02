package alloc

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A POSTGRESQL LEDGER HERE IS A COPY OF ITS OWN (#1241): before anything opens
// it, it already holds the record of every migration this binary carries, so the
// suite opens a migrated ledger rather than migrating one; and two tests' ledgers
// are two databases.
func TestAPostgresLedgerIsACopyOfItsOwn(t *testing.T) {
	t.Parallel()

	if !testingPostgres() {
		t.Skip("the SQLite ledger's template is ledgertest's own tests'")
	}

	files, err := filepath.Glob(filepath.Join("..", "state", "pgmigrations", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("read the PostgreSQL migrations this binary carries: %d files, %v", len(files), err)
	}

	names := map[string]bool{}

	for range 2 {
		db, err := sql.Open("pgx", string(requireTestSchema(t)))
		if err != nil {
			t.Fatalf("open the test's ledger: %v", err)
		}

		t.Cleanup(func() { _ = db.Close() })

		var name string
		if err := db.QueryRowContext(t.Context(), `SELECT current_database()`).Scan(&name); err != nil {
			t.Fatalf("ask the test's ledger its database: %v", err)
		}

		var recorded int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM schema_migrations`).Scan(&recorded); err != nil {
			t.Fatalf("read the migrations recorded in a ledger nothing has opened (an empty database "+
				"has none): %v", err)
		}

		if recorded != len(files) || !strings.HasPrefix(name, "billet_t_"+strconv.Itoa(os.Getpid())+"_") {
			t.Fatalf("the test's ledger is %q with %d migrations recorded, want a copy of this binary's "+
				"own with all %d", name, recorded, len(files))
		}

		names[name] = true
	}

	if len(names) != 2 {
		t.Fatalf("two tests' ledgers are the databases %v, want two", names)
	}
}
