package ledgertest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/state"
)

// PostgreSQL ledgers, copied from a database migrated once (#1241).
//
// MIGRATING IS WHAT A FRESH POSTGRESQL LEDGER COSTS A TEST, and it grows with
// every migration: 551 to 580 ms an open from empty at 108 migrations, against
// 117 to 212 ms for a copy of a migrated database (CREATE DATABASE ... TEMPLATE),
// one at a time on PostgreSQL 18 (measured 2026-12-02 on the shared Linux host;
// fsync off changed neither, so the cost is the DDL, not the disk). The capacity
// suite opens one for each of its 861 tests, most of them serial, and from
// 2026-11-30 to 2026-12-02 its time on fixed hardware went from 354 s to 653 s.
//
// THE OPEN STAYS REAL. The copy is a database of the test's own, which the
// caller opens with state.OpenPostgres, so the claim, the locks, the checksum of
// every recorded migration and the schema's verification all run; only the
// replay of the migration statements is skipped. The template is migrated by this
// binary's own open, in this run, and dropped when the binary ends
// (DropPostgresTemplate), never kept between runs: a database another run left
// could carry migration records this binary would accept.
//
// A DATABASE PER LEDGER, NOT A SCHEMA, because PostgreSQL copies only a whole
// database. The ledger's schema inside it keeps a name of its own (pgSchema), so
// every catalogue question the backend asks is still scoped to current_schema().

// pgSchema is the schema the template's ledger lives in, and every copy's.
const pgSchema = "billet_ledger"

type pgTemplate struct {
	once  sync.Once
	admin string
	name  string
	err   error
}

var (
	pgTpl pgTemplate
	pgSeq atomic.Int64
)

// PostgresDSN is the DSN of a PostgreSQL ledger of the test's own, a copy of a
// template this binary migrated once, for state.OpenPostgres to open; adminDSN
// names a database on a server where the role may create databases. The copy is
// dropped when the test ends.
func PostgresDSN(tb testing.TB, adminDSN string) state.DSN {
	tb.Helper()

	template, err := pgTpl.get(tb, adminDSN)
	if err != nil {
		tb.Fatalf("ledgertest: build the PostgreSQL template ledger: %v", err)
	}

	name := fmt.Sprintf("billet_t_%d_%d_%s", os.Getpid(), pgSeq.Add(1), token())

	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		tb.Fatalf("ledgertest: open %s: %v", redacted(adminDSN), err)
	}

	defer func() { _ = admin.Close() }()

	// FILE_COPY, whose copies under eight at once kept a tail of 1.5 s against
	// WAL_LOG's 3 to 4 s (measured 2026-12-02); one at a time they cost the same.
	if _, err := admin.ExecContext(tb.Context(), `CREATE DATABASE `+quote(name)+` TEMPLATE `+quote(template)+
		` STRATEGY FILE_COPY`); err != nil {
		tb.Fatalf("ledgertest: copy the PostgreSQL template ledger (the role needs CREATEDB): %v", err)
	}

	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		if err := dropDatabase(ctx, adminDSN, name); err != nil {
			tb.Errorf("ledgertest: drop the test's ledger %s: %v", name, err)
		}
	})

	dsn, err := databaseDSN(adminDSN, name)
	if err != nil {
		tb.Fatalf("ledgertest: %v", err)
	}

	return state.DSN(dsn)
}

// DropPostgresTemplate drops the template PostgresDSN built, if it built one: a
// TestMain calls it once its tests have run.
func DropPostgresTemplate() error {
	if pgTpl.name == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	return dropDatabase(ctx, pgTpl.admin, pgTpl.name)
}

// get builds the template once and hands every caller the same answer.
func (p *pgTemplate) get(tb testing.TB, adminDSN string) (string, error) {
	tb.Helper()

	p.once.Do(func() {
		p.err = errNeverBuilt
		p.name, p.err = buildPostgresTemplate(adminDSN)
		p.admin = adminDSN
	})

	switch {
	case p.err != nil:
		return "", p.err
	case p.admin != adminDSN:
		return "", fmt.Errorf("the template was built on %s, and a test asks for %s", redacted(p.admin),
			redacted(adminDSN))
	}

	return p.name, nil
}

// buildPostgresTemplate creates a database, migrates a ledger in it with this
// binary's state.OpenPostgres, and closes every connection to it, so a copy can
// be taken: PostgreSQL refuses a template anybody is connected to.
func buildPostgresTemplate(adminDSN string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), templateBudget)
	defer cancel()

	name := fmt.Sprintf("billet_tpl_%d_%s", os.Getpid(), token())

	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", redacted(adminDSN), err)
	}

	defer func() { _ = admin.Close() }()

	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+quote(name)); err != nil {
		return "", fmt.Errorf("create the template database (the role needs CREATEDB): %w", err)
	}

	built := false

	defer func() {
		if !built {
			_ = dropDatabase(context.WithoutCancel(ctx), adminDSN, name)
		}
	}()

	dsn, err := databaseDSN(adminDSN, name)
	if err != nil {
		return "", err
	}

	if err := createSchema(ctx, dsn); err != nil {
		return "", err
	}

	stateDir, err := os.MkdirTemp("", "billet-ledgertest-pg-*")
	if err != nil {
		return "", fmt.Errorf("make a state directory for the template's open: %w", err)
	}

	defer func() { _ = os.RemoveAll(stateDir) }()

	// UNDER A BUDGET NO LOADED MACHINE REACHES, as the SQLite template's.
	db, err := state.OpenPostgres(ctx, stateDir, state.DSN(dsn), state.WithStartupBudget(templateBudget))
	if err != nil {
		return "", fmt.Errorf("migrate the template ledger: %w", err)
	}

	if err := db.Close(); err != nil {
		return "", fmt.Errorf("close the template ledger: %w", err)
	}

	built = true

	return name, nil
}

// createSchema makes the ledger's schema in the database dsn names, over a
// connection closed before it returns.
func createSchema(ctx context.Context, dsn string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open the template database: %w", err)
	}

	defer func() { _ = db.Close() }()

	if _, err := db.ExecContext(ctx, `CREATE SCHEMA `+quote(pgSchema)); err != nil {
		return fmt.Errorf("create the template's schema: %w", err)
	}

	return nil
}

// dropDatabase drops a database this package made, ending any session on it.
func dropDatabase(ctx context.Context, adminDSN, name string) error {
	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return err
	}

	defer func() { _ = admin.Close() }()

	_, err = admin.ExecContext(ctx, `DROP DATABASE IF EXISTS `+quote(name)+` WITH (FORCE)`)

	return err
}

// databaseDSN is adminDSN pointed at another database, with the ledger's schema
// first on the search path.
func databaseDSN(adminDSN, name string) (string, error) {
	u, err := url.Parse(adminDSN)
	if err != nil || u.Scheme == "" {
		return "", fmt.Errorf("the PostgreSQL DSN is not a URL this package can point at another database")
	}

	u.Path = "/" + name

	q := u.Query()
	q.Set("search_path", pgSchema)
	u.RawQuery = q.Encode()

	return u.String(), nil
}

// quote is a PostgreSQL identifier, quoted.
func quote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// token is eight random hex digits, so two binaries' names never meet.
func token() string {
	var b [4]byte

	_, _ = rand.Read(b[:])

	return hex.EncodeToString(b[:])
}

// redacted is a DSN without its password, for an error message.
func redacted(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return "(a DSN that is not a URL)"
	}

	return u.Redacted()
}
