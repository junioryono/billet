package ledgertest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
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
	// strategy is the copy's STRATEGY clause, or "" on a server that has none.
	strategy string
	err      error
}

var (
	pgTpl pgTemplate
	pgSeq atomic.Int64
)

// PostgresDSN is the DSN of a PostgreSQL ledger of the test's own, a copy of a
// template this binary migrated once, for state.OpenPostgres to open; adminDSN
// is a postgres:// URL naming a database on a server where the role may create
// databases. The copy is dropped when the test ends.
func PostgresDSN(tb testing.TB, adminDSN string) state.DSN {
	tb.Helper()

	// REFUSED BEFORE ANYTHING IS CREATED: a DSN this package cannot point at
	// another database would otherwise leave a database behind it.
	if _, err := databaseDSN(adminDSN, "billet_check"); err != nil {
		tb.Fatalf("ledgertest: %v", err)
	}

	template, strategy, err := pgTpl.get(tb.Context(), adminDSN)
	if err != nil {
		tb.Fatalf("ledgertest: build the PostgreSQL template ledger: %v", err)
	}

	name := fmt.Sprintf("billet_t_%d_%d_%s", os.Getpid(), pgSeq.Add(1), token())

	// THE COPY IS THE TEST'S FROM THE MOMENT IT IS ASKED FOR: a create whose answer
	// was lost may still have made it, so the drop is registered first and drops
	// it if it exists, unless the server said the name was another's.
	theirs := false

	tb.Cleanup(func() {
		if theirs {
			return
		}

		ctx, cancel := context.WithTimeout(context.WithoutCancel(tb.Context()), dropBudget)
		defer cancel()

		if err := dropDatabase(ctx, adminDSN, name); err != nil {
			tb.Errorf("ledgertest: drop the test's ledger %s: %v", name, err)
		}
	})

	err = adminExec(tb.Context(), adminDSN, `CREATE DATABASE `+quote(name)+` TEMPLATE `+quote(template)+strategy)
	if err != nil {
		theirs = errors.Is(err, errNameTaken)

		tb.Fatalf("ledgertest: copy the PostgreSQL template ledger (a copy needs CREATEDB): %v", err)
	}

	dsn, err := databaseDSN(adminDSN, name)
	if err != nil {
		tb.Fatalf("ledgertest: %v", err)
	}

	return state.DSN(dsn)
}

// DropPostgresTemplate drops the template PostgresDSN built, if it built one: a
// TestMain calls it once its tests have run.
func DropPostgresTemplate(ctx context.Context) error {
	if pgTpl.name == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, dropBudget)
	defer cancel()

	return dropDatabase(ctx, pgTpl.admin, pgTpl.name)
}

// dropBudget bounds one drop, which ends every session on its database first.
const dropBudget = time.Minute

// get builds the template once and hands every caller the same answer; ctx is the
// first caller's, which waits for the build.
func (p *pgTemplate) get(ctx context.Context, adminDSN string) (string, string, error) {
	p.once.Do(func() {
		p.err = errNeverBuilt
		p.admin = adminDSN
		p.name, p.strategy, p.err = buildPostgresTemplate(ctx, adminDSN)
	})

	switch {
	case p.err != nil:
		return "", "", p.err
	case p.admin != adminDSN:
		return "", "", errors.New("the template was built on one admin DSN and a test asks for another")
	}

	return p.name, p.strategy, nil
}

// buildPostgresTemplate creates a database from template0, migrates a ledger in
// it with this binary's state.OpenPostgres, closes every connection to it and
// then refuses any more, so nothing can hold it while a copy is taken:
// PostgreSQL refuses to copy a template anybody is connected to.
//
// UNDER THE PRODUCTION STARTUP BUDGET, unlike the SQLite template: the migration
// takes 551 to 580 ms on a quiet server (2026-12-02) against a budget of 30 s,
// and is run once, before the copies begin.
//
// THE COPY'S STRATEGY IS FILE_COPY where the server has one: copies under eight at
// once kept a tail of 1.5 s against WAL_LOG's 3 to 4 s (measured 2026-12-02),
// and one at a time they cost the same. A server before 15 has no STRATEGY and
// copies files whatever it is told, and billet supports PostgreSQL from 13.
//
// THE BUILD HAS A DEADLINE OF ITS OWN, templateBudget, so a server that stops
// answering fails every test waiting on the template rather than the binary's
// whole timeout.
func buildPostgresTemplate(ctx context.Context, adminDSN string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, templateBudget)
	defer cancel()

	version, err := serverVersion(ctx, adminDSN)
	if err != nil {
		return "", "", fmt.Errorf("ask the server its version: %w", err)
	}

	strategy := ""
	if version >= 150000 {
		strategy = ` STRATEGY FILE_COPY`
	}

	name := fmt.Sprintf("billet_tpl_%d_%s", os.Getpid(), token())

	err = adminExec(ctx, adminDSN, `CREATE DATABASE `+quote(name)+` TEMPLATE template0`)
	if err == nil {
		err = migrateTemplate(ctx, adminDSN, name)
	} else {
		err = fmt.Errorf("create the template database (a database needs CREATEDB): %w", err)
	}

	// A CREATE WHOSE ANSWER WAS LOST MAY HAVE MADE THE DATABASE, so the name is
	// dropped if it exists unless the server said it was another's.
	if err != nil {
		if errors.Is(err, errNameTaken) {
			return "", "", err
		}

		dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dropBudget)
		defer cancel()

		if dropErr := dropDatabase(dropCtx, adminDSN, name); dropErr != nil {
			return "", "", fmt.Errorf("%w; and the half-built template %s was not dropped: %w", err, name,
				dropErr)
		}

		return "", "", err
	}

	return name, strategy, nil
}

// serverVersion is the server's server_version_num, as 180001 for 18.1.
func serverVersion(ctx context.Context, adminDSN string) (int, error) {
	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return 0, scrub(err, adminDSN)
	}

	defer func() { _ = admin.Close() }()

	var version int
	//billet:ignore rawsql // SHOW reads a server setting; sqlc has no catalogue entry for one
	if err := admin.QueryRowContext(ctx, `SHOW server_version_num`).Scan(&version); err != nil {
		return 0, scrub(err, adminDSN)
	}

	return version, nil
}

// migrateTemplate makes the ledger's schema in the database name, migrates it,
// and closes the database to connections.
func migrateTemplate(ctx context.Context, adminDSN, name string) error {
	dsn, err := databaseDSN(adminDSN, name)
	if err != nil {
		return err
	}

	if err := createSchema(ctx, dsn, name, adminDSN); err != nil {
		return err
	}

	stateDir, err := os.MkdirTemp("", "billet-ledgertest-pg-*")
	if err != nil {
		return fmt.Errorf("make a state directory for the template's open: %w", err)
	}

	defer func() { _ = os.RemoveAll(stateDir) }()

	db, err := state.OpenPostgres(ctx, stateDir, state.DSN(dsn))
	if err != nil {
		return fmt.Errorf("migrate the template ledger: %w", scrub(err, adminDSN))
	}

	if err := db.Close(); err != nil {
		return fmt.Errorf("close the template ledger: %w", scrub(err, adminDSN))
	}

	if err := adminExec(ctx, adminDSN, `ALTER DATABASE `+quote(name)+` WITH ALLOW_CONNECTIONS false`); err != nil {
		return fmt.Errorf("close the template database to connections: %w", err)
	}

	return nil
}

// createSchema makes the ledger's schema in the database dsn names, once the
// server says that is the database name, over a connection closed before it
// returns.
func createSchema(ctx context.Context, dsn, name, adminDSN string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open the template database: %w", scrub(err, adminDSN))
	}

	defer func() { _ = db.Close() }()

	var current string
	//billet:ignore rawsql // asks the server which database a DSN reached, not a query over billet's tables
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&current); err != nil {
		return fmt.Errorf("ask the template database its name: %w", scrub(err, adminDSN))
	}

	if current != name {
		return fmt.Errorf("the template's DSN reached the database %q, not %q", current, name)
	}

	//billet:ignore rawsql // schema for a test's ledger, made before the migrations sqlc is told about
	if _, err := db.ExecContext(ctx, `CREATE SCHEMA `+quote(pgSchema)); err != nil {
		return fmt.Errorf("create the template's schema: %w", scrub(err, adminDSN))
	}

	return nil
}

// dropDatabase drops a database this package made, ending any session on it.
func dropDatabase(ctx context.Context, adminDSN, name string) error {
	return adminExec(ctx, adminDSN, `DROP DATABASE IF EXISTS `+quote(name)+` WITH (FORCE)`)
}

// adminExec runs one statement on the admin DSN's database, over a connection
// closed before it returns, with the DSN's password kept out of its error. A
// server that says the database's name is taken answers errNameTaken, read
// from the server's own words before anything is scrubbed from them.
func adminExec(ctx context.Context, adminDSN, stmt string) error {
	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return scrub(err, adminDSN)
	}

	defer func() { _ = admin.Close() }()

	//billet:ignore rawsql // creates, closes or drops a test's database, a server operation and not a query over billet's tables
	if _, err := admin.ExecContext(ctx, stmt); err != nil {
		// 42P04 a database by the name exists; 23505 another create of the name
		// committed first.
		if raw := err.Error(); strings.Contains(raw, "(SQLSTATE 42P04)") || strings.Contains(raw, "(SQLSTATE 23505)") {
			return fmt.Errorf("%w: %w", errNameTaken, scrub(err, adminDSN))
		}

		return scrub(err, adminDSN)
	}

	return nil
}

// errNameTaken is a create the server refused because the name is another
// database's, which is then not this package's to drop.
var errNameTaken = errors.New("the database's name is taken")

// databaseDSN is adminDSN pointed at another database, with the ledger's schema
// first on the search path. The database is the URL's path alone: a dbname or
// database parameter, which the driver reads after the path, is removed.
func databaseDSN(adminDSN, name string) (string, error) {
	u, err := url.Parse(adminDSN)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Opaque != "" {
		return "", errors.New("the PostgreSQL DSN is not a postgres:// URL this package can point at " +
			"another database (its text is not shown, since it may hold a password)")
	}

	u.Path = "/" + name
	u.RawPath = ""

	q := u.Query()
	q.Del("dbname")
	q.Del("database")
	q.Set("search_path", pgSchema)
	u.RawQuery = q.Encode()

	return u.String(), nil
}

// scrub is err with the DSN's password replaced wherever its text carries it:
// the DSN whole, its user part and its query as written, the password decoded
// and in either escaping, and any password= parameter, since the driver quotes
// a DSN it cannot parse as it was given.
func scrub(err error, dsn string) error {
	u, parseErr := url.Parse(dsn)
	if parseErr != nil {
		return errors.New("a PostgreSQL error, not shown, since the DSN it may quote is not a URL")
	}

	secrets := []string{dsn, u.RawQuery}
	if u.User != nil {
		secrets = append(secrets, u.User.String())
	}

	for _, pw := range []string{userPassword(u), u.Query().Get("password")} {
		if pw != "" {
			secrets = append(secrets, pw, url.QueryEscape(pw), url.PathEscape(pw))
		}
	}

	text := err.Error()

	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "xxxxx")
		}
	}

	text = passwordParam.ReplaceAllString(text, "${1}xxxxx")

	if text == err.Error() {
		return err
	}

	return errors.New(text)
}

// passwordParam is a password parameter in a DSN's text, in either form.
var passwordParam = regexp.MustCompile(`(?i)(password\s*=\s*)[^&\s"']*`)

// userPassword is the password in a URL's user part, or "".
func userPassword(u *url.URL) string {
	if u.User == nil {
		return ""
	}

	pw, _ := u.User.Password()

	return pw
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
