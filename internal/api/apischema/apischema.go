// Package apischema is the API's OpenAPI document as internal/openapi writes it
// from internal/api's routes and types: what scripts/openapigen commits and what
// the API's tests check every answer against. A package of its own because
// internal/api must not import the generator, which only the build and the
// tests use.
package apischema

import (
	"path/filepath"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/openapi"
)

// Committed is where the document is committed, relative to the repository.
const Committed = "internal/api/openapi.json"

// sources are the packages whose types the answers carry, relative to the
// repository: their doc comments are the document's descriptions.
var sources = map[string]string{
	"github.com/junioryono/billet/internal/api":         "internal/api",
	"github.com/junioryono/billet/internal/api/apiwire": "internal/api/apiwire",
	"github.com/junioryono/billet/internal/jobrecord":   "internal/jobrecord",
	"github.com/junioryono/billet/internal/lease":       "internal/lease",
	"github.com/junioryono/billet/internal/guestreport": "internal/guestreport",
}

// Generate is the document, reading the doc comments from the repository at
// root.
func Generate(root string) ([]byte, error) {
	dirs := make(map[string]string, len(sources))
	for path, dir := range sources {
		dirs[path] = filepath.Join(root, dir)
	}

	routes := api.Routes()
	out := make([]openapi.Route, 0, len(routes))
	for i := range routes {
		r := &routes[i]
		params := make([]openapi.Parameter, 0, len(r.Parameters))
		for _, p := range r.Parameters {
			params = append(params, openapi.Parameter(p))
		}
		out = append(out, openapi.Route{Method: r.Method, Pattern: r.Pattern, OperationID: r.OperationID,
			Summary: r.Summary, Response: r.Response, Withheld: r.Withheld, Parameters: params,
			PathParameter: r.PathParameter, Refusals: r.Refusals, Status: r.Status, Request: r.Request, RequestOptional: r.RequestOptional,
			ApplicationKey: r.ApplicationKey})
	}

	return openapi.Generate(openapi.Document{
		Title:   "billet control plane API",
		Version: "1",
		Description: "What the app, and programs acting for a person, read from a billet control plane (ADR-035). " +
			"Every route answers only for the repositories the caller may see; a job in another is answered as " +
			"one that does not exist.",
		Routes:        out,
		Error:         api.ErrorResponse{},
		Sources:       dirs,
		SessionCookie: "__Host-billet-session",
	})
}
