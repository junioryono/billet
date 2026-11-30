package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apischema"
)

// root is the repository, from this directory.
const root = "../.."

// THE COMMITTED DOCUMENT IS WHAT THE TYPES GENERATE, and the binary serves the
// committed one: a field added to an answer's type, a route added, or a comment
// changed without `go run ./scripts/openapigen` fails here.
func TestTheCommittedSchemaIsWhatTheTypesGenerate(t *testing.T) {
	t.Parallel()

	want, err := apischema.Generate(root)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(root, apischema.Committed))
	if err != nil {
		t.Fatalf("read the committed document: %v", err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("%s is not what the API's types generate; run `go run ./scripts/openapigen` from the "+
			"repository's root and commit the result", apischema.Committed)
	}

	if !bytes.Equal(api.Schema, got) {
		t.Fatal("the schema the binary embeds is not the committed document")
	}
}

// EVERY ROUTE IS IN THE DOCUMENT, WITH ITS REFUSALS, and a withheld member is
// absent from what a route answers with.
func TestEveryRouteIsDescribed(t *testing.T) {
	t.Parallel()

	doc, err := apischema.Generate(root)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	for _, r := range api.Routes() {
		if !bytes.Contains(doc, []byte(`"`+r.Pattern+`"`)) || !bytes.Contains(doc, []byte(`"`+r.OperationID+`"`)) {
			t.Errorf("%s %s is not in the document", r.Method, r.Pattern)
		}
	}
	if !bytes.Contains(doc, []byte(`"jobrecord.RecordForReader"`)) {
		t.Fatal("the job route's withheld record is not in the document")
	}
}
