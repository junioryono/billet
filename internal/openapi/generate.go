// Package openapi writes the control plane API's OpenAPI document from the Go
// types the API answers with (ADR-034), and checks a JSON answer against it.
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
	// Response is a value of the type a 200 answers with, and Withheld the
	// members of it the route never answers with.
	Response any
	Withheld []string
	// Parameters are the query parameters; PathParameter the one {name}.
	Parameters    []Parameter
	PathParameter string
	// Refusals are the error statuses the route answers with besides 401 and 503,
	// which every route can.
	Refusals []int
}

// Parameter is one query parameter: its name, its words, and an OpenAPI format
// for a string that is a date-time or an integer.
type Parameter struct {
	Name, Description, Format string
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
	g := &generator{schemas: map[string]any{}, docs: map[string]typeDoc{}}
	if err := g.readDocs(d.Sources); err != nil {
		return nil, err
	}

	errRef := g.ref(reflect.TypeOf(d.Error))
	paths := map[string]any{}

	for _, r := range d.Routes {
		respRef := g.ref(reflect.TypeOf(r.Response))
		if len(r.Withheld) > 0 {
			respRef = g.withheld(reflect.TypeOf(r.Response), r.Withheld)
		}

		responses := map[string]any{
			"200": map[string]any{"description": r.Summary,
				"content": map[string]any{"application/json": map[string]any{"schema": respRef}}},
		}
		for _, status := range append([]int{401, 503}, r.Refusals...) {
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
			case "int32":
				schema = map[string]any{"type": "integer", "format": "int32"}
			}
			params = append(params, map[string]any{"name": p.Name, "in": "query", "required": false,
				"description": p.Description, "schema": schema})
		}

		op := map[string]any{"operationId": r.OperationID, "summary": r.Summary, "responses": responses}
		if params != nil {
			op["parameters"] = params
		}
		paths[r.Pattern] = map[string]any{strings.ToLower(r.Method): op}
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
				"bearer": map[string]any{"type": "http", "scheme": "bearer", "bearerFormat": "JWT",
					"description": "a token from an OpenID Connect issuer the control plane is configured to trust"},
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
	key := name(t) + "ForReader"
	g.schemas[key] = g.object(t, withheld)

	return map[string]any{"$ref": "#/components/schemas/" + key}
}

// object is a struct's schema: its members as encoding/json writes them, each
// required unless omitempty, and no others.
func (g *generator) object(t reflect.Type, withheld []string) map[string]any {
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
func (g *generator) members(t reflect.Type, withheld []string, props map[string]any, required *[]string) {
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
		if slices.Contains(withheld, jsonName) {
			continue
		}

		schema := g.ref(f.Type)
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
