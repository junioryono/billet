package ledgertest

import (
	"errors"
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
		"postgres:admin?password=s3cret"} {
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

// AN ERROR CARRIES NO PASSWORD, from the URL's user part or its query.
func TestAnErrorCarriesNoPassword(t *testing.T) {
	t.Parallel()

	for _, dsn := range []string{"postgres://billet:s3cret@db/admin", "postgres://billet@db/admin?password=s3cret"} {
		err := scrub(errors.New("cannot connect with s3cret to db"), dsn)
		if strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "cannot connect with xxxxx") {
			t.Errorf("scrub over %s = %q, want the password replaced", dsn, err)
		}
	}

	if err := scrub(errors.New("s3cret"), "::not a url"); strings.Contains(err.Error(), "s3cret") {
		t.Errorf("scrub over a DSN that is not a URL kept the error's text: %v", err)
	}

	// THE DRIVER'S OWN WORDS: a DSN it cannot parse is quoted as it was given, so
	// an escaped password is in its error as written, not decoded. No server is
	// asked: the parse fails first.
	dsn := "postgres://billet:a%2Fb@127.0.0.1:1/admin?sslmode=not-a-mode&password=c%2Fd"

	err := adminExec(t.Context(), dsn, "SELECT 1")
	if err == nil {
		t.Fatal("a DSN the driver cannot parse was taken")
	}

	for _, secret := range []string{"a/b", "a%2Fb", "c/d", "c%2Fd"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the driver's error carries %q: %v", secret, err)
		}
	}
}
