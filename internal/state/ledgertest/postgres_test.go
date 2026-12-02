package ledgertest

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// A COPY'S DSN NAMES THE COPY AND NOTHING ELSE: the database is the URL's path,
// since the driver reads a dbname or database parameter after it, and would send
// every write of a test to the admin database.
func TestACopysDSNNamesTheCopyAlone(t *testing.T) {
	t.Parallel()

	got, err := databaseDSN("postgres://billet:s3cret@db.example:5432/admin?sslmode=disable&dbname=admin&"+
		"database=admin", "billet_t_1")
	if err != nil {
		t.Fatalf("databaseDSN: %v", err)
	}

	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("the copy's DSN %q is not a URL: %v", got, err)
	}

	q := u.Query()
	if u.Path != "/billet_t_1" || q.Has("dbname") || q.Has("database") || q.Get("search_path") != pgSchema ||
		q.Get("sslmode") != "disable" {
		t.Fatalf("the copy's DSN is %q, want the copy's path, no other database named, the ledger's "+
			"schema first and the admin DSN's other parameters kept", got)
	}

	// A KEYWORD/VALUE DSN, OR ANY OTHER SCHEME, IS REFUSED, and its text is not
	// quoted, since it may hold a password.
	for _, dsn := range []string{"host=db user=billet password=s3cret dbname=admin", "mysql://u:s3cret@db/x",
		"postgres:admin?password=s3cret", "postgres:/admin"} {
		if _, err := databaseDSN(dsn, "billet_t_1"); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("databaseDSN(%q) = %v, want a refusal that does not quote the DSN", dsn, err)
		}
	}

	// A SOCKET'S URL HAS NO HOST, and keeps the directory its query names.
	got, err = databaseDSN("postgres:///admin?host=/var/run/postgresql", "billet_t_1")
	if err != nil {
		t.Fatalf("a socket's URL was refused: %v", err)
	}

	if u, err := url.Parse(got); err != nil || u.Path != "/billet_t_1" || u.Query().Get("host") != "/var/run/postgresql" {
		t.Errorf("a socket's URL became %q", got)
	}
}

// serverSaid is an error the server answered, with its SQLSTATE.
type serverSaid struct{ code string }

func (e serverSaid) Error() string    { return "ERROR: database exists (SQLSTATE " + e.code + ")" }
func (e serverSaid) SQLState() string { return e.code }

// AN ERROR CARRIES NO PASSWORD: the server's own answer is kept, since it never
// quotes the DSN, and anything else the driver says is a fixed diagnostic,
// whatever escaping the driver gave the DSN it quotes.
func TestAnErrorCarriesNoPassword(t *testing.T) {
	t.Parallel()

	if err := safe(fmt.Errorf("create: %w", serverSaid{"42P04"})); !strings.Contains(err.Error(), "SQLSTATE 42P04") {
		t.Errorf("the server's answer was not kept: %v", err)
	}

	if err := safe(errors.New("cannot parse `postgres://runner-a+b%3Ac:a+b:c@db`")); !errors.Is(err,
		errPostgresUnreached) || strings.Contains(err.Error(), "a+b") {
		t.Errorf("the driver's text was kept: %v", err)
	}

	// THE DRIVER'S OWN WORDS, from a DSN it refuses to parse before it dials
	// anything: a password that is also in the user name, in two escapings.
	dsn := "postgres://runner-a%2Bb%3Ac:a%2Bb%3Ac@127.0.0.1:1/admin?connect_timeout=invalid&password=c%2Fd"

	err := adminExec(t.Context(), dsn, "SELECT 1")
	if !errors.Is(err, errPostgresUnreached) {
		t.Fatalf("a DSN the driver cannot parse answered %v, want the fixed diagnostic", err)
	}

	for _, secret := range []string{"a+b", "a%2Bb", "c/d", "c%2Fd"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the driver's error carries %q: %v", secret, err)
		}
	}

	// A NAME THE SERVER SAYS IS TAKEN is read from its code, never its text.
	if got := sqlState(fmt.Errorf("x: %w", serverSaid{"23505"})); got != "23505" {
		t.Errorf("sqlState read %q through a wrap, want the server's 23505", got)
	}
}
