package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// A LISTING NAMES A REPOSITORY'S SECRETS BY THE NAME IT RESOLVED AND PROVED, never the
// one a row was declared under, which may since have been another's.
func TestAListingNamesTheRepositoryAsItResolved(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.admins[me] = map[int64]bool{apiRepo: true}
	a := secretsAPI(t, f)
	g := seesAcme(t)

	seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(apiRepo), ScopeName: "Formerly/private",
		Target: "env", Name: "REPOS"})

	code, resp := send(t, a, g, http.MethodGet, "/api/v1/secrets", "/api/v1/secrets?repository=acme/api", "")
	if code != http.StatusOK || strings.Contains(string(resp), "Formerly") || !strings.Contains(string(resp), "Acme/API") {
		t.Errorf("a listing: %d %s, want the repository as resolved", code, resp)
	}
}

// A DECLARATION ANSWERS ITS REACH IN THE LEDGER'S ORDER, by id, as every read of it
// does, whatever order the request named it in.
func TestADeclarationAnswersItsReachInTheLedgersOrder(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	f.writers[me] = map[int64]bool{apiRepo: true, webRepo: true}
	a := secretsAPI(t, f)

	code, resp := send(t, a, seesAcme(t), http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"owner","repositories":["acme/web","acme/api"],"env":"ORDERED"}`)
	if d := declared(t, resp); code != http.StatusCreated || len(d.Repositories) != 2 ||
		d.Repositories[0].ID != apiRepo || d.Repositories[1].ID != webRepo {
		t.Errorf("a declaration: %d %s, want its reach by id", code, resp)
	}
}

// A REPOSITORY'S QUESTION IS RESERVED WHOLE, AND WHAT IT DID NOT ASK IS GIVEN BACK: a
// repository that resolves to nothing costs one read, not four, and a question the
// hour cannot finish asks GitHub nothing.
func TestARepositorysQuestionIsReservedWholeAndRefunded(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPIAt(t, f, &stepClock{t: now})
	g := seesAcme(t)

	declare := func(repository string) int {
		code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
			`{"scope":"repository","repository":"`+repository+`","env":"API_KEY"}`)

		return code
	}

	// 48 REFUSED DECLARATIONS cost 4 each: 192 of the hour's 200.
	for range 48 {
		if code := declare("acme/api"); code != http.StatusForbidden {
			t.Fatalf("a refused declaration: %d", code)
		}
	}

	// ONE OF A REPOSITORY NOTHING REACHES costs 1, given 3 back: 193; and ONE READ OF
	// A SECRET WHOSE REPOSITORY NOW ANSWERS UNDER ANOTHER ID the same: 194.
	if code := declare("acme/nobody"); code != http.StatusNotFound {
		t.Fatalf("a repository nothing reaches: %d", code)
	}

	moved := seed(f, alloc.WorkspaceSecret{Scope: workspacesecret.Repository(elseRepo + 100), ScopeName: "Acme/else",
		Target: "env", Name: "MOVED"})

	if code, _ := send(t, a, g, http.MethodGet, "/api/v1/secrets/{id}", "/api/v1/secrets/"+moved, ""); code !=
		http.StatusServiceUnavailable {
		t.Fatalf("a repository answered under another id: %d", code)
	}

	// SIX LEFT: one more question of 4 is asked (198) ...
	if code := declare("acme/api"); code != http.StatusForbidden {
		t.Errorf("a question within the hour: %d, want 403", code)
	}

	// ... and one past it asks GitHub nothing.
	before := len(f.saw("resolve"))

	code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"repository","repository":"acme/api","env":"API_KEY"}`)
	if code != http.StatusTooManyRequests || len(f.saw("resolve")) != before ||
		!strings.Contains(errorBody(t, resp).Message, "this hour") {
		t.Errorf("a question past the hour: %d %s, asked %d times", code, resp, len(f.saw("resolve"))-before)
	}
}

// AN OWNER'S DECLARATION THAT ENDS EARLY GIVES BACK WHAT IT DID NOT ASK, and one whose
// repository the person does not see is refused before anything is reserved.
func TestAnOwnersDeclarationGivesBackWhatItDidNotAsk(t *testing.T) {
	t.Parallel()

	f := newFakeSecrets()
	a := secretsAPIAt(t, f, &stepClock{t: now})
	g := sixteen(t, f, me)

	for _, name := range []string{"ONE", "TWO"} {
		if code := declareSixteen(t, a, g, name); code != http.StatusCreated {
			t.Fatalf("declaration %s: %d", name, code)
		}
	}

	// NINE THAT END AT THEIR SECOND REPOSITORY: 5 asked of 8 reserved, each.
	for range 9 {
		if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
			`{"scope":"owner","repositories":["acme/r0","acme/nobody"],"env":"X"}`); code != http.StatusNotFound {
			t.Fatalf("a declaration ending early: %d %s", code, resp)
		}
	}

	// ONE THE PERSON DOES NOT SEE: refused, asking GitHub nothing and reserving nothing.
	asked := len(f.saw("resolve")) + len(f.saw("writer"))

	if code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"owner","repositories":["acme/r0","globex/hidden"],"env":"Y"}`); code != http.StatusNotFound {
		t.Errorf("a repository the person does not see: %d, want 404", code)
	}

	if after := len(f.saw("resolve")) + len(f.saw("writer")); after != asked {
		t.Errorf("a request naming an unseen repository asked GitHub %d times", after-asked)
	}

	// 128 + 9 x 5 = 173 OF 200: exactly six questions of 4 still fit, and no seventh.
	for i := range 6 {
		if code, resp := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
			fmt.Sprintf(`{"scope":"owner","repositories":["acme/r%d"],"env":"Z%d"}`, i+1, i)); code != http.StatusCreated {
			t.Errorf("question %d within what was given back: %d %s", i+1, code, resp)
		}
	}

	if code, _ := send(t, a, g, http.MethodPost, "/api/v1/secrets", "/api/v1/secrets",
		`{"scope":"owner","repositories":["acme/r9"],"env":"PAST"}`); code != http.StatusTooManyRequests {
		t.Errorf("a seventh question: %d, want 429", code)
	}
}
