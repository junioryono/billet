package openapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// Validate checks a JSON answer against the response schema the document gives
// method and pattern for status: every member the schema names and requires is
// there with its type, and no member is there that it does not name. It covers
// what Generate writes and nothing more of JSON Schema.
func Validate(document []byte, method, pattern string, status int, answer []byte) error {
	var d map[string]any
	if err := json.Unmarshal(document, &d); err != nil {
		return fmt.Errorf("openapi: the document is not JSON: %w", err)
	}

	schema, err := responseSchema(d, method, pattern, status)
	if err != nil {
		return err
	}

	dec := json.NewDecoder(bytes.NewReader(answer))
	dec.UseNumber()

	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("openapi: the answer is not JSON: %w", err)
	}
	// ONE VALUE AND NOTHING AFTER IT: a second document appended to the first is
	// not an answer the schema describes.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("openapi: the answer holds more than one JSON value")
	}

	return (&validator{doc: d}).check(schema, v, "$")
}

func responseSchema(d map[string]any, method, pattern string, status int) (map[string]any, error) {
	path := dig(d, "paths", pattern, strings.ToLower(method), "responses", fmt.Sprint(status), "content",
		"application/json", "schema")
	schema, ok := path.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("openapi: the document has no %d answer for %s %s", status, method, pattern)
	}

	return schema, nil
}

func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}

	return v
}

type validator struct{ doc map[string]any }

func (c *validator) check(schema map[string]any, v any, at string) error {
	if ref, ok := schema["$ref"].(string); ok {
		target, ok := dig(c.doc, "components", "schemas", strings.TrimPrefix(ref, "#/components/schemas/")).(map[string]any)
		if !ok || !strings.HasPrefix(ref, "#/components/schemas/") {
			return fmt.Errorf("%s: the schema refers to %s, which the document does not define", at, ref)
		}

		return c.check(target, v, at)
	}

	for _, key := range []string{"anyOf", "allOf"} {
		list, ok := schema[key].([]any)
		if !ok {
			continue
		}

		var errs []string
		for _, s := range list {
			sub, ok := s.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: the document's %s holds a schema that is not an object", at, key)
			}
			err := c.check(sub, v, at)
			switch {
			case key == "allOf" && err != nil:
				return err
			case key == "anyOf" && err == nil:
				return nil
			case err != nil:
				errs = append(errs, err.Error())
			}
		}
		if key == "anyOf" {
			return fmt.Errorf("%s: matches none of %d choices: %s", at, len(list), strings.Join(errs, "; "))
		}

		return nil
	}

	if t, ok := schema["type"]; ok && !typeHolds(t, v) {
		return fmt.Errorf("%s: %s is not of type %v", at, kindOf(v), t)
	}

	switch x := v.(type) {
	case map[string]any:
		return c.object(schema, x, at)
	case []any:
		items, ok := schema["items"].(map[string]any)
		if !ok {
			return nil
		}
		for i, e := range x {
			if err := c.check(items, e, fmt.Sprintf("%s[%d]", at, i)); err != nil {
				return err
			}
		}
	}

	return nil
}

func (c *validator) object(schema, x map[string]any, at string) error {
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		props = map[string]any{}
	}

	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if k, ok := r.(string); ok && k != "" {
				if _, ok := x[k]; !ok {
					return fmt.Errorf("%s: required member %q is missing", at, k)
				}
			}
		}
	}

	for _, k := range slices.Sorted(maps.Keys(x)) {
		sub, named := props[k].(map[string]any)
		switch {
		case named:
			if err := c.check(sub, x[k], at+"."+k); err != nil {
				return err
			}
		case schema["additionalProperties"] == false:
			return fmt.Errorf("%s: member %q is not in the schema", at, k)
		default:
			if extra, ok := schema["additionalProperties"].(map[string]any); ok {
				if err := c.check(extra, x[k], at+"."+k); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func typeHolds(t, v any) bool {
	switch x := t.(type) {
	case string:
		return kindHolds(x, v)
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok && kindHolds(s, v) {
				return true
			}
		}
	}

	return false
}

func kindHolds(kind string, v any) bool {
	switch x := v.(type) {
	case nil:
		return kind == "null"
	case bool:
		return kind == "boolean"
	case string:
		return kind == "string"
	case json.Number:
		if kind == "number" {
			return true
		}
		_, err := x.Int64()

		return kind == "integer" && err == nil
	case []any:
		return kind == "array"
	case map[string]any:
		return kind == "object"
	}

	return false
}

func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "a boolean"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}

	return "a value"
}
