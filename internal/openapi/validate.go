package openapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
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

// errDocument is a fault of the document's own, as against a value it does not describe.
var errDocument = errors.New("the document is not one the check can read")

// ValidateRequest checks a JSON request body against the schema the document gives method and pattern's
// request, as Validate checks an answer: what a client generated from the document would send.
func ValidateRequest(document []byte, method, pattern string, body []byte) error {
	var d map[string]any
	if err := json.Unmarshal(document, &d); err != nil {
		return fmt.Errorf("openapi: the document is not JSON: %w", err)
	}

	schema, ok := dig(d, "paths", pattern, strings.ToLower(method), "requestBody", "content", "application/json",
		"schema").(map[string]any)
	if !ok {
		return fmt.Errorf("openapi: the document describes no request body for %s %s", method, pattern)
	}
	// AN OPTIONAL BODY MAY BE LEFT OUT; a required one may not.
	if len(bytes.TrimSpace(body)) == 0 {
		if dig(d, "paths", pattern, strings.ToLower(method), "requestBody", "required") == false {
			return nil
		}

		return fmt.Errorf("openapi: %s %s requires a request body", method, pattern)
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("openapi: the request is not JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("openapi: the request holds more than one JSON value")
	}

	return (&validator{doc: d}).check(schema, v, "$")
}

// ValidateHeaders checks an answer's headers against the document's response for method, pattern and
// status: a Retry-After the answer carries must be one the document describes there, and a whole number of
// seconds, at least one. A header the document describes need not be sent, since a refusal sends it only
// where it can tell when to ask again.
func ValidateHeaders(document []byte, method, pattern string, status int, header http.Header) error {
	// EVERY CASING OF THE NAME, since a handler can write the map under a key Set would not.
	var values []string
	for name, v := range header {
		if strings.EqualFold(name, RetryAfterHeader) {
			values = append(values, v...)
		}
	}
	if len(values) == 0 {
		return nil
	}

	var d map[string]any
	if err := json.Unmarshal(document, &d); err != nil {
		return fmt.Errorf("openapi: the document is not JSON: %w", err)
	}

	described := dig(d, "paths", pattern, strings.ToLower(method), "responses", fmt.Sprint(status), "headers",
		RetryAfterHeader)
	if described == nil {
		return fmt.Errorf("openapi: %s %s answered %d with a %s the document does not describe", method, pattern,
			status, RetryAfterHeader)
	}

	if len(values) != 1 {
		return fmt.Errorf("openapi: %s %s answered %d with %d %s headers, want one", method, pattern, status,
			len(values), RetryAfterHeader)
	}
	if n, err := strconv.ParseInt(values[0], 10, 64); err != nil || n < 1 || strconv.FormatInt(n, 10) != values[0] {
		return fmt.Errorf("openapi: %s %s answered %d with %s %q, not a whole number of seconds from 1",
			method, pattern, status, RetryAfterHeader, values[0])
	}

	return nil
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
			return fmt.Errorf("%s: the schema refers to %s, which the document does not define: %w", at, ref,
				errDocument)
		}

		return c.check(target, v, at)
	}

	for _, key := range []string{"anyOf", "allOf"} {
		list, ok := schema[key].([]any)
		if !ok {
			continue
		}

		// EVERY BRANCH IS READ, so a branch the document got wrong is its fault whatever order the branches
		// are in, never hidden behind one that matched.
		var errs []string
		matched := false
		for _, s := range list {
			sub, ok := s.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: the document's %s holds a schema that is not an object: %w", at, key, errDocument)
			}
			err := c.check(sub, v, at)
			switch {
			case errors.Is(err, errDocument):
				return err
			case key == "allOf" && err != nil:
				return err
			case err == nil:
				matched = true
			default:
				errs = append(errs, err.Error())
			}
		}
		if key == "anyOf" && !matched {
			return fmt.Errorf("%s: matches none of %d choices: %s", at, len(list), strings.Join(errs, "; "))
		}

		return nil
	}

	if t, ok := schema["type"]; ok && !typeHolds(t, v) {
		return fmt.Errorf("%s: %s is not of type %v", at, kindOf(v), t)
	}

	// A CLOSED MEMBER TAKES ITS SET'S VALUES ALONE (#1328).
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, v) {
		return fmt.Errorf("%s: %v is not one of %v", at, v, enum)
	}
	if want, ok := schema["const"]; ok && !reflect.DeepEqual(want, v) {
		return fmt.Errorf("%s: %v is not %v", at, v, want)
	}
	if n, ok := schema["minLength"].(float64); ok {
		if s, isString := v.(string); isString && float64(utf8.RuneCountInString(s)) < n {
			return fmt.Errorf("%s: %q is shorter than %v", at, s, n)
		}
	}
	// EXACTLY ONE OF ITS ALTERNATIVES (#1334): none, or two, is refused.
	if list, ok := schema["oneOf"].([]any); ok {
		matched := 0
		for _, s := range list {
			sub, ok := s.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: the document's oneOf holds a schema that is not an object: %w", at, errDocument)
			}
			// A BRANCH THE DOCUMENT GOT WRONG IS THE DOCUMENT'S FAULT, never a branch the value does not match.
			switch err := c.check(sub, v, at); {
			case err == nil:
				matched++
			case errors.Is(err, errDocument):
				return err
			}
		}
		if matched != 1 {
			return fmt.Errorf("%s: matches %d of its %d alternatives, not exactly one", at, matched, len(list))
		}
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
