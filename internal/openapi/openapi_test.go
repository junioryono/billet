package openapi

import (
	"encoding/json"
	"strings"
	"testing"
)

type sampleCase struct {
	Name    string `json:"name"`
	Message string `json:"message,omitempty"`
}

type sampleSuite struct {
	Cases []sampleCase `json:"cases"`
}

type sampleAnswer struct {
	ID     string        `json:"id"`
	Count  int64         `json:"count"`
	Secret string        `json:"secret"`
	Child  *sampleSuite  `json:"child"`
	Suites []sampleSuite `json:"suites"`
}

type sampleError struct {
	Code string `json:"code"`
}

func sampleDocument(t *testing.T) []byte {
	t.Helper()

	doc, err := Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Routes: []Route{{Method: "GET", Pattern: "/x", OperationID: "getX", Summary: "x", Response: sampleAnswer{},
			Withheld: []string{"secret", "suites.cases.message"}}}})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	return doc
}

// A WITHHELD MEMBER IS ABSENT FROM WHAT THE ROUTE ANSWERS WITH, at the top and
// through arrays below it, and the full type keeps it for whoever else names it.
func TestAWithheldMemberIsTakenOutOfTheRoutesAnswer(t *testing.T) {
	t.Parallel()

	var d struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(sampleDocument(t), &d); err != nil {
		t.Fatal(err)
	}
	s := d.Components.Schemas

	if _, ok := s["openapi.sampleAnswerForReader"].Properties["secret"]; ok {
		t.Error("the reader's answer names the withheld secret")
	}
	if _, ok := s["openapi.sampleCaseForReader"].Properties["message"]; ok {
		t.Error("the reader's case names the withheld message")
	}
	if _, ok := s["openapi.sampleCase"].Properties["message"]; !ok {
		t.Error("the full case lost its message")
	}
}

// AN ANSWER THE DOCUMENT DOES NOT DESCRIBE IS REFUSED, each for its own reason,
// and one it does is accepted.
func TestAnAnswerTheDocumentDoesNotDescribeIsRefused(t *testing.T) {
	t.Parallel()

	doc := sampleDocument(t)
	for name, tc := range map[string]struct {
		answer string
		ok     bool
	}{
		"described":           {`{"id":"a","count":1,"child":null,"suites":[{"cases":[{"name":"n"}]}]}`, true},
		"a withheld member":   {`{"id":"a","count":1,"secret":"s","child":null,"suites":[]}`, false},
		"a nested withheld":   {`{"id":"a","count":1,"child":null,"suites":[{"cases":[{"name":"n","message":"m"}]}]}`, false},
		"an unknown member":   {`{"id":"a","count":1,"child":null,"suites":[],"extra":1}`, false},
		"a missing member":    {`{"id":"a","child":null,"suites":[]}`, false},
		"a string as integer": {`{"id":"a","count":"1","child":null,"suites":[]}`, false},
		"a fraction":          {`{"id":"a","count":1.5,"child":null,"suites":[]}`, false},
		"null for a string":   {`{"id":null,"count":1,"child":null,"suites":[]}`, false},
		"trailing data":       {`{"id":"a","count":1,"child":null,"suites":[]}{"x":1}`, false},
		"not json":            {`{`, false},
	} {
		err := Validate(doc, "GET", "/x", 200, []byte(tc.answer))
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}

	if err := Validate(doc, "GET", "/x", 418, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "no 418") {
		t.Errorf("a status the document does not describe: %v", err)
	}
	for _, status := range []int{400, 401, 403, 503} {
		if err := Validate(doc, "GET", "/x", status, []byte(`{"code":"c"}`)); err != nil {
			t.Errorf("the edge's own %d is not described: %v", status, err)
		}
	}
}

type sampleMapped struct {
	ByName map[string]sampleCase `json:"by_name"`
}

// A WITHHELD PATH THE SCHEMA CANNOT FOLLOW IS REFUSED, never written as if it
// were withheld: one naming no member, one going on through a map, and one type
// withheld from differently on two routes.
func TestAWithheldPathTheSchemaCannotFollowIsRefused(t *testing.T) {
	t.Parallel()

	route := func(pattern string, response any, withheld ...string) Route {
		return Route{Method: "GET", Pattern: pattern, OperationID: pattern, Summary: "x", Response: response,
			Withheld: withheld}
	}
	for name, c := range map[string]struct {
		routes []Route
		says   string
	}{
		"no such member": {[]Route{route("/x", sampleAnswer{}, "secrets")}, `names "secrets"`},
		"through a map":  {[]Route{route("/x", sampleMapped{}, "by_name.message")}, "not an object"},
		"two spellings": {[]Route{route("/x", sampleAnswer{}, "secret"), route("/y", sampleAnswer{}, "id")},
			"cannot be both"},
	} {
		_, err := Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
			Routes: c.routes})
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}

	same := []Route{route("/x", sampleAnswer{}, "secret"), route("/y", sampleAnswer{}, "secret")}
	if _, err := Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Routes: same}); err != nil {
		t.Errorf("two routes withholding the same members: %v", err)
	}
}
