// Package openapi writes the control plane API's OpenAPI document from the Go
// types the API answers with (ADR-035), and checks a JSON answer against it.
//
// THE TYPES ARE THE SCHEMA, AND THE DOCUMENT IS GENERATED FROM THEM: a document
// written by hand would be a second copy of every field. scripts/openapigen
// writes internal/api/openapi.json with Generate, its test fails when the
// committed file differs, and the API's own tests check every answer they get
// against the document with Validate, so a field added to a type and not to the
// document, or the reverse, fails a test either way.
//
// It is the build's and the tests' alone: nothing in the binary imports it, so
// go/parser never ships.
package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
)

// Route is one route of the API, as the document describes it.
type Route struct {
	Method, Pattern, OperationID, Summary string
	// Response is a value of the type a success answers with, and Withheld the
	// members of it the route never answers with.
	Response any
	Withheld []string
	// Status is the success's status, 200 when zero; a request the control plane
	// records and carries out later is 202.
	Status int
	// Request, when set, is a value of the type the route's JSON body is, and RequestOptional
	// says the route also takes none at all.
	Request         any
	RequestOptional bool
	// Parameters are the query parameters; PathParameter the one {name}.
	Parameters    []Parameter
	PathParameter string
	// Refusals are the error statuses the route answers with besides the edge's
	// own, which every route can (edgeRefusals).
	Refusals []int
	// ApplicationKey says the route is an application's, reached only with its key,
	// and the operation offers only the applicationKey scheme (#1124).
	ApplicationKey bool
}

// edgeRefusals are what the edge answers any route with before the route sees
// the request: two credentials (400), none or one it does not accept (401), a
// person who sees nothing served or a mutation without its Origin and CSRF token
// (403), and could-not-tell (503).
var edgeRefusals = []int{400, 401, 403, 503}

// refusalsOf is the edge's refusals and a route's own, each once, in order.
func refusalsOf(own []int) []int {
	out := slices.Concat(edgeRefusals, own)
	slices.Sort(out)

	return slices.Compact(out)
}

// Parameter is one query parameter: its name, its words, an OpenAPI format for a
// string that is a date-time or an integer, and whether a request must give it.
type Parameter struct {
	Name, Description, Format string
	Required                  bool
}

// Document describes the API being written.
type Document struct {
	Title, Version, Description string
	Routes                      []Route
	// Error is the type every refusal answers with.
	Error any
	// Sources maps a Go package path to the directory holding its source, which
	// the types' and fields' doc comments are read from.
	Sources map[string]string
	// SessionCookie is the session cookie's name, for the security scheme.
	SessionCookie string
}

// Generate is the document, as indented JSON with a trailing newline.
func Generate(d Document) ([]byte, error) {
	g := &generator{schemas: map[string]any{}, docs: map[string]typeDoc{}, variants: map[string]string{}}
	if err := g.readDocs(d.Sources); err != nil {
		return nil, err
	}

	errRef := g.ref(reflect.TypeOf(d.Error))
	paths := map[string]any{}

	for i := range d.Routes {
		r := &d.Routes[i]
		respRef := g.ref(reflect.TypeOf(r.Response))
		if len(r.Withheld) > 0 {
			respRef = g.withheld(reflect.TypeOf(r.Response), r.Withheld)
		}

		status := r.Status
		if status == 0 {
			status = 200
		}
		responses := map[string]any{
			fmt.Sprint(status): map[string]any{"description": r.Summary,
				"content": map[string]any{"application/json": map[string]any{"schema": respRef}}},
		}
		for _, status := range refusalsOf(r.Refusals) {
			responses[fmt.Sprint(status)] = map[string]any{"description": refusalWords[status],
				"content": map[string]any{"application/json": map[string]any{"schema": errRef}}}
		}

		var params []any
		if r.PathParameter != "" {
			params = append(params, map[string]any{"name": r.PathParameter, "in": "path", "required": true,
				"schema": map[string]any{"type": "string"}})
		}
		for _, p := range r.Parameters {
			schema := map[string]any{"type": "string"}
			switch p.Format {
			case "date-time":
				schema["format"] = "date-time"
			case "int32", "int64":
				schema = map[string]any{"type": "integer", "format": p.Format}
			}
			params = append(params, map[string]any{"name": p.Name, "in": "query", "required": p.Required,
				"description": p.Description, "schema": schema})
		}

		op := map[string]any{"operationId": r.OperationID, "summary": r.Summary, "responses": responses}
		if params != nil {
			op["parameters"] = params
		}
		if r.ApplicationKey {
			op["security"] = []any{map[string]any{"applicationKey": []any{}}}
		}
		if r.Request != nil {
			op["requestBody"] = map[string]any{"required": !r.RequestOptional,
				"content": map[string]any{"application/json": map[string]any{"schema": g.ref(reflect.TypeOf(r.Request))}}}
		}

		// SEVERAL METHODS ON ONE PATH share its item: a second route on a pattern
		// adds its method, and one method named twice is refused.
		item, ok := paths[r.Pattern].(map[string]any)
		if !ok {
			item = map[string]any{}
			paths[r.Pattern] = item
		}
		if _, dup := item[strings.ToLower(r.Method)]; dup {
			g.problems = append(g.problems, fmt.Errorf("%s %s is described twice", r.Method, r.Pattern))
		}
		item[strings.ToLower(r.Method)] = op
	}
	if len(g.problems) > 0 {
		return nil, fmt.Errorf("openapi: %w", errors.Join(g.problems...))
	}

	out := map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": d.Title, "version": d.Version, "description": d.Description},
		"paths":   paths,
		"components": map[string]any{
			"schemas": g.schemas,
			"securitySchemes": map[string]any{
				"session": map[string]any{"type": "apiKey", "in": "cookie", "name": d.SessionCookie,
					"description": "a browser's session, from signing in at /auth/github/start or /auth/oidc/{name}/start"},
				"bearer": map[string]any{"type": "http", "scheme": "bearer",
					"description": "a person's token: one from an OpenID Connect issuer the control plane is " +
						"configured to trust, or one its own authorisation server minted for /api/v1 (bat_...), " +
						"which acts on its person's own workspaces only"},
				"applicationKey": map[string]any{"type": "http", "scheme": "bearer",
					"description": "an application's key (bak_...), sent as a bearer token, which acts for that " +
						"application within the scopes it carries, on an application's routes only; a person's " +
						"routes refuse it"},
			},
		},
		"security": []any{map[string]any{"session": []any{}}, map[string]any{"bearer": []any{}}},
	}

	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("openapi: encode the document: %w", err)
	}

	return append(body, '\n'), nil
}

var refusalWords = map[int]string{
	400: "the request is not one this route understands",
	401: "the request carries no authentication the control plane accepts",
	403: "the request is not allowed",
	404: "nothing the caller may see is there",
	409: "what was asked conflicts with where the thing it names is, or with what the control plane holds",
	501: "this control plane does not offer what was asked",
	503: "who the caller is, what they may see, or what they asked for could not be read just now",
}

// typeDoc is a struct type's doc comment and its fields'.
type typeDoc struct {
	doc    string
	fields map[string]string
}

type generator struct {
	schemas map[string]any
	docs    map[string]typeDoc
	// variants is the withheld paths each reader's component was written for, so
	// a second route withholding other members of one type is refused rather
	// than handed the first route's schema.
	variants map[string]string
	problems []error
}

// readDocs reads every type's and field's doc comment from each package's
// source, keyed by "pkgname.Type".
func (g *generator) readDocs(sources map[string]string) error {
	for _, path := range slices.Sorted(maps.Keys(sources)) {
		dir := sources[path]

		fset := token.NewFileSet()
		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("openapi: read %s: %w", dir, err)
		}

		var files []*ast.File
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
			if err != nil {
				return fmt.Errorf("openapi: parse %s: %w", name, err)
			}
			files = append(files, f)
		}

		pkg, err := doc.NewFromFiles(fset, files, path, doc.AllDecls)
		if err != nil {
			return fmt.Errorf("openapi: read the docs of %s: %w", path, err)
		}

		for _, t := range pkg.Types {
			td := typeDoc{doc: clean(t.Doc), fields: map[string]string{}}
			for _, spec := range t.Decl.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				for _, f := range st.Fields.List {
					text := f.Doc.Text()
					if text == "" {
						text = f.Comment.Text()
					}
					for _, n := range f.Names {
						td.fields[n.Name] = clean(text)
					}
				}
			}
			g.docs[pkg.Name+"."+t.Name] = td
		}
	}

	return nil
}

// clean is a doc comment as one paragraph.
func clean(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// name is a named type's component name: its package's name and its own.
func name(t reflect.Type) string {
	return filepath.Base(t.PkgPath()) + "." + t.Name()
}

// ref is the schema for t, adding a component for each named struct it reaches.
func (g *generator) ref(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.Pointer:
		return map[string]any{"anyOf": []any{g.ref(t.Elem()), map[string]any{"type": "null"}}}
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return map[string]any{"type": []any{"string", "null"}, "contentEncoding": "base64"}
		}

		return map[string]any{"type": []any{"array", "null"}, "items": g.ref(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": []any{"object", "null"}, "additionalProperties": g.ref(t.Elem())}
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int64, reflect.Uint64, reflect.Uint:
		return map[string]any{"type": "integer", "format": "int64"}
	case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return map[string]any{"type": "integer", "format": "int32"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Struct:
		key := name(t)
		if _, ok := g.schemas[key]; !ok {
			g.schemas[key] = map[string]any{} // reserves the name against recursion
			g.schemas[key] = g.object(t, nil)
		}

		return map[string]any{"$ref": "#/components/schemas/" + key}
	case reflect.Interface:
		return map[string]any{}
	}

	return map[string]any{}
}

// withheld is a component for t without the members withheld, named for it.
func (g *generator) withheld(t reflect.Type, withheld []string) map[string]any {
	g.ref(t)

	paths := make([][]string, 0, len(withheld))
	for _, w := range withheld {
		paths = append(paths, strings.Split(w, "."))
	}

	return g.without(t, paths)
}

// without is the schema for t with the members paths name taken out, each path
// dotted through objects and the arrays and pointers between them: every struct
// on a path gets a component of its own, named for the reader.
func (g *generator) without(t reflect.Type, paths [][]string) map[string]any {
	switch t.Kind() {
	case reflect.Pointer:
		return map[string]any{"anyOf": []any{g.without(t.Elem(), paths), map[string]any{"type": "null"}}}
	case reflect.Slice:
		return map[string]any{"type": []any{"array", "null"}, "items": g.without(t.Elem(), paths)}
	case reflect.Struct:
		key := name(t) + "ForReader"
		joined := make([]string, 0, len(paths))
		for _, p := range paths {
			joined = append(joined, strings.Join(p, "."))
		}
		slices.Sort(joined)
		spelled := strings.Join(joined, ",")

		if was, ok := g.variants[key]; ok {
			if was != spelled {
				g.problems = append(g.problems, fmt.Errorf("%s is withheld from as %q on one route and %q on "+
					"another; one reader's component cannot be both", name(t), was, spelled))
			}

			return map[string]any{"$ref": "#/components/schemas/" + key}
		}
		g.variants[key] = spelled

		members := jsonMembers(t)
		for _, p := range paths {
			if !members[p[0]] {
				g.problems = append(g.problems, fmt.Errorf("a withheld path names %q, which %s has no member of",
					strings.Join(p, "."), name(t)))
			}
		}

		g.schemas[key] = map[string]any{} // reserves the name against recursion
		g.schemas[key] = g.object(t, paths)

		return map[string]any{"$ref": "#/components/schemas/" + key}
	}

	// A PATH THAT GOES ON THROUGH ANYTHING BUT AN OBJECT, AN ARRAY OR A POINTER is
	// one the schema cannot follow: a map's keys are data, never member names.
	for _, p := range paths {
		g.problems = append(g.problems, fmt.Errorf("a withheld path goes on as %q through %s, which is not an "+
			"object", strings.Join(p, "."), t))
	}

	return g.ref(t)
}

// jsonMembers is the names encoding/json writes t's members under, promoting an
// embedded struct's.
func jsonMembers(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" || (!f.IsExported() && !f.Anonymous) {
			continue
		}

		jsonName, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && jsonName == "" && f.Type.Kind() == reflect.Struct {
			maps.Copy(out, jsonMembers(f.Type))

			continue
		}
		if jsonName == "" {
			jsonName = f.Name
		}
		out[jsonName] = true
	}

	return out
}

// under is what the withheld paths say of one member: the rest of each path that
// goes on through it, and whether a path ends at it, which takes it out.
func under(withheld [][]string, member string) ([][]string, bool) {
	var deeper [][]string
	for _, p := range withheld {
		switch {
		case p[0] != member:
		case len(p) == 1:
			return nil, true
		default:
			deeper = append(deeper, p[1:])
		}
	}

	return deeper, false
}

// object is a struct's schema: its members as encoding/json writes them, each
// required unless omitempty, and no others.
func (g *generator) object(t reflect.Type, withheld [][]string) map[string]any {
	props := map[string]any{}
	var required []string

	g.members(t, withheld, props, &required)
	slices.Sort(required)

	out := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if required != nil {
		out["required"] = required
	}
	if d := g.docs[name(t)].doc; d != "" {
		out["description"] = d
	}

	return out
}

// members adds t's members to props, promoting an embedded struct's as
// encoding/json does.
func (g *generator) members(t reflect.Type, withheld [][]string, props map[string]any, required *[]string) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" || (!f.IsExported() && !f.Anonymous) {
			continue
		}

		jsonName, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && jsonName == "" && f.Type.Kind() == reflect.Struct {
			g.members(f.Type, withheld, props, required)

			continue
		}
		if jsonName == "" {
			jsonName = f.Name
		}
		deeper, gone := under(withheld, jsonName)
		if gone {
			continue
		}

		schema := g.ref(f.Type)
		if f.Tag.Get("nullable") == "false" {
			schema = g.nonNull(f.Type)
		}
		if len(deeper) > 0 {
			schema = g.without(f.Type, deeper)
		}
		if d := g.docs[name(t)].fields[f.Name]; d != "" {
			if _, isRef := schema["$ref"]; isRef {
				schema = map[string]any{"allOf": []any{schema}, "description": d}
			} else {
				schema["description"] = d
			}
		}
		props[jsonName] = schema

		if !strings.Contains(opts, "omitempty") {
			*required = append(*required, jsonName)
		}
	}
}

// nonNull is t's schema for a member a request must give and never as null: a
// pointer's element, a slice as an array, or a map as an object.
func (g *generator) nonNull(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.Pointer:
		return g.ref(t.Elem())
	case reflect.Slice:
		return map[string]any{"type": "array", "items": g.ref(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": g.ref(t.Elem())}
	}

	return g.ref(t)
}
