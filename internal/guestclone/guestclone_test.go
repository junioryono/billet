package guestclone

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckRefTakesWhatGitTakesAndNothingElse(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("a1", 20)

	for _, ref := range []string{"", "main", "feature/x", "v1.2.3", "release-2026.12", "a/b/c", "x.y", commit,
		strings.Repeat("0f", 32), strings.Repeat("r", 255)} {
		if err := CheckRef(ref); err != nil {
			t.Errorf("CheckRef(%q) = %v, want it taken", ref, err)
		}
	}

	for _, ref := range []string{"-x", "--upload-pack=x", "a..b", "a//b", "a/", "/a", "a.", "a.lock", "a/b.lock",
		".a", "a/.b", "a b", "a\tb", "a~1", "a^", "a:b", "a?", "a*", "a[b", `a\b`, "@", "a@{1}", "é",
		"a\x7f", strings.Repeat("r", 256)} {
		if err := CheckRef(ref); err == nil {
			t.Errorf("CheckRef(%q) took it, want it refused", ref)
		}
	}
}

func TestCheckRepositoryTakesOwnerSlashNameAlone(t *testing.T) {
	t.Parallel()

	for _, repo := range []string{"acme/api", "acme/.github", "a-b/c_d.e"} {
		if err := CheckRepository(repo); err != nil {
			t.Errorf("CheckRepository(%q) = %v", repo, err)
		}
	}

	for _, repo := range []string{"", "acme", "acme/", "/api", "acme/api/x", "acme/..", "../api", "acme/api.git?x",
		"acme/a pi", "acme/" + strings.Repeat("a", 101), "user:pass@acme/api"} {
		if err := CheckRepository(repo); err == nil {
			t.Errorf("CheckRepository(%q) took it", repo)
		}
	}
}

func TestARequestIsReadStrictly(t *testing.T) {
	t.Parallel()

	got, err := ParseRequest([]byte(`{"repository":"acme/api","ref":"main"}`))
	if err != nil || got != (Request{Repository: "acme/api", Ref: "main"}) {
		t.Fatalf("ParseRequest = %+v, %v", got, err)
	}

	enc, err := Request{Repository: "acme/api", Ref: ""}.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if back, err := ParseRequest([]byte(enc)); err != nil || back.Ref != "" || back.Repository != "acme/api" {
		t.Fatalf("an encoded request read back as %+v, %v", back, err)
	}

	for _, raw := range []string{
		`{"repository":"acme/api"}`,
		`{"ref":"main"}`,
		`{"repository":"acme/api","ref":"main","url":"https://x"}`,
		`{"repository":"acme/api","ref":"main"} {}`,
		`{"repository":"acme/other","ref":"main","repository":"acme/api"}`,
		`{"repository":"acme/api","ref":"main","Ref":"other"}`,
		`{"Repository":"acme/api","ref":"main"}`,
		`{"repository":"acme/api","ref":"-x"}`,
		`{"repository":"acme","ref":"main"}`,
		`[]`,
		`{"repository":"acme/api","ref":"` + strings.Repeat("a", maxRequest) + `"}`,
	} {
		if _, err := ParseRequest([]byte(raw)); err == nil {
			t.Errorf("ParseRequest(%.60s) took it", raw)
		}
	}

	if _, err := (Request{Repository: "acme/api", Ref: "a..b"}).Encode(); err == nil {
		t.Error("a request whose ref is refused was encoded")
	}
}

func TestAnOutcomeIsOneOfTheThreeStatesWhole(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("ab", 20)

	for _, o := range []Outcome{{State: Pending}, {State: Cloned, Commit: commit},
		{State: Refused, Reason: RefNotFound}, {State: Refused, Reason: Failed}, {State: Cloned}} {
		if err := o.Check(); err != nil {
			t.Errorf("%+v: %v", o, err)
		}
	}

	for _, o := range []Outcome{{}, {State: "done"}, {State: Pending, Reason: Failed}, {State: Pending, Commit: commit},
		{State: Cloned, Commit: "HEAD"}, {State: Cloned, Commit: strings.ToUpper(commit)}, {State: Cloned, Commit: commit, Reason: Failed},
		{State: Refused}, {State: Refused, Reason: "git said no"}, {State: Refused, Reason: Failed, Commit: commit}} {
		if err := o.Check(); err == nil {
			t.Errorf("%+v was taken", o)
		}
	}
}

func TestTheOutcomeIsRecordedWholeAndAbsentIsPending(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "clone")

	got, err := ReadOutcome(dir)
	if err != nil || got.State != Pending {
		t.Fatalf("no record read as %+v, %v; want pending", got, err)
	}

	want := Outcome{State: Refused, Reason: Network}
	if err := WriteOutcome(dir, want); err != nil {
		t.Fatal(err)
	}

	if got, err := ReadOutcome(dir); err != nil || got != want {
		t.Fatalf("read back %+v, %v; want %+v", got, err, want)
	}

	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the outcome's directory is %v, %v; want 0700", info.Mode(), err)
	}

	if err := WriteOutcome(dir, Outcome{State: Refused, Reason: "made up"}); err == nil {
		t.Fatal("an outcome of no reason in the set was recorded")
	}

	if got, err := ReadOutcome(dir); err != nil || got != want {
		t.Fatalf("a refused write changed the record to %+v", got)
	}

	if err := os.WriteFile(filepath.Join(dir, outcomeFile), []byte(`{"state":"cloned","commit":"main"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadOutcome(dir); err == nil {
		t.Fatal("a record no guest writes was read as an outcome")
	}
}

// exchangeOver runs one status exchange over a pipe, the service answering with read.
func exchangeOver(t *testing.T, request string, read func() (Outcome, error)) (Outcome, error, error) {
	t.Helper()

	node, guest := net.Pipe()
	t.Cleanup(func() { _ = node.Close() })

	served := make(chan error, 1)

	go func() {
		defer guest.Close()

		served <- Answer(guest, read)
	}()

	if request == requestStatus {
		got, err := Status(t.Context(), node)

		return got, err, <-served
	}

	if _, err := io.WriteString(node, request+"\n"); err != nil {
		t.Fatal(err)
	}

	rest, err := io.ReadAll(node)
	if err != nil || len(rest) != 0 {
		t.Fatalf("the service answered %q to a request it does not take", rest)
	}

	return Outcome{}, nil, <-served
}

func TestTheStatusExchangeCarriesTheOutcomeAndNothingElse(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("cd", 20)

	got, err, served := exchangeOver(t, requestStatus, func() (Outcome, error) {
		return Outcome{State: Cloned, Commit: commit}, nil
	})
	if err != nil || served != nil || got != (Outcome{State: Cloned, Commit: commit}) {
		t.Fatalf("Status = %+v, %v (served %v)", got, err, served)
	}

	// AN OUTCOME THE SERVICE CANNOT READ IS ANSWERED WITH NOTHING, which is could-not-tell.
	_, err, served = exchangeOver(t, requestStatus, func() (Outcome, error) {
		return Outcome{}, errors.New("unreadable")
	})
	if !errors.Is(err, ErrUnanswered) || served == nil {
		t.Fatalf("an unreadable outcome answered %v (served %v); want ErrUnanswered", err, served)
	}

	if _, err, served := exchangeOver(t, "freeze", func() (Outcome, error) {
		t.Error("a request that is not status read the outcome")

		return Outcome{State: Pending}, nil
	}); err != nil || served == nil {
		t.Fatalf("a request that is not status was answered (%v)", err)
	}
}

func TestAnAnswerNoGuestOfThisPackageWritesIsUnanswered(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		`{"state":"refused","reason":"git: fatal: Authentication failed"}`,
		`{"state":"cloned","commit":"HEAD"}`,
		`{"state":"done"}`,
		`{"state":"pending","extra":1}`,
		`{"state":"pending","state":"refused","reason":"failed"}`,
		`refused unreachable`,
		strings.Repeat("x", maxLine+10),
	} {
		node, guest := net.Pipe()

		go func() {
			defer guest.Close()

			buf := make([]byte, 64)
			if _, err := guest.Read(buf); err != nil {
				return
			}

			if _, err := io.WriteString(guest, line+"\n"); err != nil {
				return
			}
		}()

		if got, err := Status(t.Context(), node); !errors.Is(err, ErrUnanswered) {
			t.Errorf("%.40s: Status = %+v, %v; want ErrUnanswered", line, got, err)
		}

		_ = node.Close()
	}
}

// AN OUTCOME NAMING A FIELD BUT BY ITS EXACT NAME IS UNREADABLE: encoding/json matches a key
// to a field whatever its case, so "State" beside "state" would say two things.
func TestAnOutcomeNamesItsFieldsExactly(t *testing.T) {
	t.Parallel()

	if _, err := decodeOutcome([]byte(`{"state":"cloned"}`)); err != nil {
		t.Fatalf("an outcome named exactly was refused: %v", err)
	}

	for _, raw := range []string{
		`{"state":"refused","reason":"failed","State":"cloned"}`,
		`{"State":"cloned"}`,
		`{"state":"refused","Reason":"failed"}`,
		`{"state":"cloned","commit":null}`,
		`{"state":null}`,
	} {
		if o, err := decodeOutcome([]byte(raw)); err == nil {
			t.Errorf("decodeOutcome(%s) = %+v, want it refused", raw, o)
		}
	}
}
