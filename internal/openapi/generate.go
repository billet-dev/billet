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
	"regexp"
	"slices"
	"strconv"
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
	// RetryAfter are the refusals whose answer may carry a Retry-After header, in whole
	// seconds (#1244); each must be one of the route's refusals.
	RetryAfter []int
	// ApplicationKey says the route is an application's, reached only with its key,
	// and the operation offers only the applicationKey scheme (#1124).
	ApplicationKey bool
	// SessionOnly says the route answers a person's session alone, and the operation offers
	// only the session scheme.
	SessionOnly bool
}

// RetryAfterHeader is the one response header the document describes (#1244): how many whole seconds a
// client waits before it asks again, which a refusal of a rate or of work in flight sends.
const RetryAfterHeader = "Retry-After"

// retryAfterHeader is the header's description in the document.
var retryAfterHeader = map[string]any{
	"description": "How many whole seconds to wait before asking again, rounded up; sent only where the " +
		"refusal can tell.",
	"schema": map[string]any{"type": "integer", "minimum": 1},
}

// edgeRefusals are what the edge answers any route with before the route sees
// the request: two credentials (400), none or one it does not accept (401), a
// person who sees nothing served or a mutation without its Origin and CSRF token
// (403), an answer that could not be encoded (500, code internal), and
// could-not-tell (503).
var edgeRefusals = []int{400, 401, 403, 500, 503}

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
	g := &generator{schemas: map[string]any{}, docs: map[string]typeDoc{}, variants: map[string]string{},
		enums: map[string][]string{}}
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
		for _, status := range r.RetryAfter {
			refusal, ok := responses[fmt.Sprint(status)].(map[string]any)
			if !ok || !slices.Contains(r.Refusals, status) {
				return nil, fmt.Errorf("openapi: %s %s names a Retry-After on %d, which is not one of its refusals",
					r.Method, r.Pattern, status)
			}
			refusal["headers"] = map[string]any{RetryAfterHeader: retryAfterHeader}
		}

		// EVERY {name} THE PATTERN HOLDS IS A PATH PARAMETER, in its order, PathParameter's among them,
		// so a typed client names each one a route takes.
		var params []any
		for _, name := range pathNames(r.Pattern, r.PathParameter) {
			params = append(params, map[string]any{"name": name, "in": "path", "required": true,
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
		if r.SessionOnly {
			op["security"] = []any{map[string]any{"session": []any{}}}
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
	500: "the answer could not be encoded (code internal); what was asked may have been done",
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
	// enums are the values of each named string type that declares constants of its own type (#1328), in
	// the order they are declared, keyed by the type's import path and name: a member of that type takes
	// those values and no other.
	enums map[string][]string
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

		enums, err := enumsOf(files)
		if err != nil {
			return fmt.Errorf("openapi: %s: %w", path, err)
		}
		// BY IMPORT PATH, as a reflected type names its package: two packages of one name never share.
		for t, values := range enums {
			g.enums[path+"."+t] = values
		}
	}

	return nil
}

// enumsOf is the values of each named string type files declare (#1328), keyed by the type's name: what a
// member of the type may be, read from every constant of that type, in the order they are declared,
// whichever const block holds it. go/doc's association is not used: it gives a block of several types to
// the one most of it is, or to none, so a type sharing a block would lose its values or take another's.
//
// A constant is of a closed type when it is declared with that type (through an alias or parentheses too)
// or converted to it from a string literal. One the document could not say is refused: computed (from
// another constant of a closed type, or as an expression), not a string, or repeating the one before it.
// A generic string type is refused, since its constants could not be told apart by instance.
func enumsOf(files []*ast.File) (map[string][]string, error) {
	named, aliases := map[string]bool{}, map[string]string{}
	for _, spec := range specsOf(files, token.TYPE) {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok {
			continue
		}
		id, ok := unparen(ts.Type).(*ast.Ident)
		switch {
		case !ok:
		case ts.Assign.IsValid():
			aliases[ts.Name.Name] = id.Name
		case id.Name == "string" && ts.TypeParams != nil && len(ts.TypeParams.List) > 0:
			return nil, fmt.Errorf("type %s is a generic string type, whose constants the document could not "+
				"tell apart", ts.Name.Name)
		case id.Name == "string":
			named[ts.Name.Name] = true
		}
	}
	typeOf := func(e ast.Expr) string {
		id, ok := unparen(e).(*ast.Ident)
		if !ok {
			return ""
		}
		n := id.Name
		for range len(aliases) {
			next, ok := aliases[n]
			if !ok {
				break
			}
			n = next
		}

		return n
	}

	// THE CONSTANTS OF A CLOSED TYPE, by name, declared with it or converted to it: what one computed from
	// them would be of.
	closed := map[string]string{}
	for _, spec := range specsOf(files, token.CONST) {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, n := range vs.Names {
			switch {
			case vs.Type != nil && named[typeOf(vs.Type)]:
				closed[n.Name] = typeOf(vs.Type)
			case vs.Type == nil && i < len(vs.Values):
				if call := conversion(unparen(vs.Values[i]), named, typeOf); call != nil {
					closed[n.Name] = typeOf(call.Fun)
				}
			}
		}
	}

	out := map[string][]string{}
	add := func(typ, constant string, value ast.Expr) error {
		v, err := stringLiteral(value)
		if err != nil {
			return fmt.Errorf("constant %s %w", constant, err)
		}
		if !slices.Contains(out[typ], v) {
			out[typ] = append(out[typ], v)
		}

		return nil
	}

	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			// closedBefore says the spec before held a constant of a closed type, which one repeating it would be.
			closedBefore := false
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				// A SPEC WITH NO TYPE AND NO VALUE REPEATS THE ONE BEFORE IT, whose type it takes.
				if vs.Type == nil && len(vs.Values) == 0 {
					if closedBefore {
						return nil, fmt.Errorf("constant %s repeats the one before it", vs.Names[0].Name)
					}

					continue
				}

				// EACH INITIALISER'S TYPE IS ITS OWN where the spec declares none: one conversion types no other.
				declared := ""
				if vs.Type != nil {
					declared = typeOf(vs.Type)
				}
				closedBefore = named[declared]
				for i, n := range vs.Names {
					if i >= len(vs.Values) {
						if named[declared] {
							return nil, fmt.Errorf("constant %s has no value of its own", n.Name)
						}

						continue
					}
					v := unparen(vs.Values[i])
					call := conversion(v, named, typeOf)
					switch {
					case named[declared]:
						if err := add(declared, n.Name, v); err != nil {
							return nil, err
						}
					case vs.Type != nil:
					case call != nil:
						closedBefore = true
						if err := add(typeOf(call.Fun), n.Name, call.Args[0]); err != nil {
							return nil, err
						}
					default:
						if from := mentioned(v, closed, named, typeOf); from != "" {
							return nil, fmt.Errorf("constant %s is computed from %s, of a closed type; give it a "+
								"literal of its own", n.Name, from)
						}
					}
				}
			}
		}
	}

	return out, nil
}

// specsOf is every spec of the tok declarations in files.
func specsOf(files []*ast.File, tok token.Token) []ast.Spec {
	var out []ast.Spec
	for _, f := range files {
		for _, d := range f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == tok {
				out = append(out, gd.Specs...)
			}
		}
	}

	return out
}

// unparen is e without the parentheses around it.
func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// conversion is v where v converts one argument to a closed type, nil otherwise.
func conversion(v ast.Expr, named map[string]bool, typeOf func(ast.Expr) string) *ast.CallExpr {
	call, ok := v.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || call.Ellipsis != token.NoPos || !named[typeOf(call.Fun)] {
		return nil
	}

	return call
}

// mentioned is the first constant of a closed type, or conversion to one, e holds, "" for none.
func mentioned(e ast.Expr, closed map[string]string, named map[string]bool, typeOf func(ast.Expr) string) string {
	found := ""
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			if _, ok := closed[x.Name]; ok && found == "" {
				found = x.Name
			}
		case *ast.CallExpr:
			if found == "" && named[typeOf(x.Fun)] {
				found = typeOf(x.Fun) + "(...)"
			}
		}

		return found == ""
	})

	return found
}

// stringLiteral is e's value where e is a string literal.
func stringLiteral(e ast.Expr) (string, error) {
	lit, ok := unparen(e).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", errors.New("is not a string literal")
	}

	v, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", fmt.Errorf("is not a string literal: %w", err)
	}

	return v, nil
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
	case reflect.Array:
		// A FIXED-LENGTH ARRAY IS ENCODED AS AN ARRAY, never null, each item its element's schema.
		return map[string]any{"type": "array", "items": g.ref(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": []any{"object", "null"}, "additionalProperties": g.ref(t.Elem())}
	case reflect.String:
		// A NAMED STRING TYPE WITH CONSTANTS OF ITS OWN TAKES THOSE VALUES ALONE (#1328).
		if t.Name() != "" && t.PkgPath() != "" {
			if values, ok := g.enums[t.PkgPath()+"."+t.Name()]; ok {
				enum := make([]any, len(values))
				for i, v := range values {
					enum[i] = v
				}

				return map[string]any{"type": "string", "enum": enum}
			}
		}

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
	// ALTERNATIVE MEMBERS (#1334): a body that sets exactly one group of them says so.
	if alt, ok := reflect.Zero(t).Interface().(interface{ OpenAPIOneOf() [][]string }); ok {
		out["oneOf"] = g.oneOf(t, props, alt.OpenAPIOneOf())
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

// pathParamRe is a path parameter in a route's pattern, its name alone.
var pathParamRe = regexp.MustCompile(`\{([a-zA-Z]+)\}`)

// pathNames is every path parameter pattern names, in its order, with named added where the
// pattern does not hold it.
func pathNames(pattern, named string) []string {
	var names []string

	for _, m := range pathParamRe.FindAllStringSubmatch(pattern, -1) {
		names = append(names, m[1])
	}

	if named != "" && !slices.Contains(names, named) {
		names = append(names, named)
	}

	return names
}

// oneOf is the schema of a body that sets exactly one of groups, each a list of its members: a group is set
// when each of its members is, a boolean true and a string not empty, as encoding/json's omitempty leaves one
// unset. A member the body does not have, or one of another kind, is a problem the document is not written
// with.
func (g *generator) oneOf(t reflect.Type, props map[string]any, groups [][]string) []any {
	if len(groups) < 2 {
		g.problems = append(g.problems, fmt.Errorf("%s names %d alternatives, not two or more", name(t), len(groups)))

		return nil
	}

	out := make([]any, 0, len(groups))
	seen := map[string]bool{}
	for _, group := range groups {
		// THE SAME ALTERNATIVE TWICE, in whatever order, would match every body it matches twice.
		key := strings.Join(slices.Sorted(slices.Values(group)), "\x00")
		if seen[key] {
			g.problems = append(g.problems, fmt.Errorf("%s names the alternative %v twice", name(t), group))

			continue
		}
		seen[key] = true
		// A GROUP NAMES ONE MEMBER OR MORE, each once: JSON Schema's required is an array of unique names.
		if len(group) == 0 || len(slices.Compact(slices.Sorted(slices.Values(group)))) != len(group) {
			g.problems = append(g.problems, fmt.Errorf("%s names an alternative %v that is empty or names a member "+
				"twice", name(t), group))

			continue
		}
		set := map[string]any{}
		for _, m := range group {
			p, ok := props[m].(map[string]any)
			switch {
			case !ok:
				g.problems = append(g.problems, fmt.Errorf("%s's alternative names %q, which it has not", name(t), m))
			case p["type"] == "boolean":
				set[m] = map[string]any{"const": true}
			case p["type"] == "string":
				set[m] = map[string]any{"minLength": 1}
			default:
				g.problems = append(g.problems, fmt.Errorf("%s's alternative %q is neither a boolean nor a string",
					name(t), m))
			}
		}
		out = append(out, map[string]any{"required": slices.Sorted(slices.Values(group)), "properties": set})
	}

	return out
}
