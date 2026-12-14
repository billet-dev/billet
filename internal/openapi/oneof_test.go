package openapi

import (
	"errors"
	"strings"
	"testing"
)

// sampleChoice is a body that sets exactly one of its grantees.
type sampleChoice struct {
	Login   string `json:"login,omitempty"`
	Writers bool   `json:"writers,omitempty"`
	Note    string `json:"note,omitempty"`
}

func (sampleChoice) OpenAPIOneOf() [][]string { return [][]string{{"login"}, {"writers"}} }

// sampleBadChoice names an alternative it has not.
type sampleBadChoice struct {
	Login string `json:"login,omitempty"`
}

func (sampleBadChoice) OpenAPIOneOf() [][]string { return [][]string{{"login"}, {"nobody"}} }

// sampleOddChoice names an alternative of a kind no set can be told for.
type sampleOddChoice struct {
	Login string `json:"login,omitempty"`
	Count int    `json:"count,omitempty"`
}

func (sampleOddChoice) OpenAPIOneOf() [][]string { return [][]string{{"login"}, {"count"}} }

// sampleEmptyChoice names an alternative of no member.
type sampleEmptyChoice struct {
	Login string `json:"login,omitempty"`
}

func (sampleEmptyChoice) OpenAPIOneOf() [][]string { return [][]string{{"login"}, {}} }

// sampleTwiceChoice names a member twice in one alternative.
type sampleTwiceChoice struct {
	Login   string `json:"login,omitempty"`
	Writers bool   `json:"writers,omitempty"`
}

func (sampleTwiceChoice) OpenAPIOneOf() [][]string {
	return [][]string{{"login", "login"}, {"writers"}}
}

// sampleRepeatedChoice names one alternative twice, its members in another order.
type sampleRepeatedChoice struct {
	Login   string `json:"login,omitempty"`
	Writers bool   `json:"writers,omitempty"`
}

func (sampleRepeatedChoice) OpenAPIOneOf() [][]string {
	return [][]string{{"login", "writers"}, {"writers", "login"}}
}

// sampleLoneChoice names one alternative alone, which is no choice.
type sampleLoneChoice struct {
	Login string `json:"login,omitempty"`
}

func (sampleLoneChoice) OpenAPIOneOf() [][]string { return [][]string{{"login"}} }

func choiceDocument(t *testing.T, request any) ([]byte, error) {
	t.Helper()

	return Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Routes: []Route{{Method: "PUT", Pattern: "/c", OperationID: "putC", Summary: "c", Request: request,
			Response: sampleWorded{}}}})
}

// A BODY OF ALTERNATIVE MEMBERS SETS EXACTLY ONE OF THEM (#1334): a boolean set only when true, a string only
// when not empty, and a body setting none, or two, is refused as the route refuses it.
func TestABodyOfAlternativesSetsExactlyOne(t *testing.T) {
	t.Parallel()

	doc, err := choiceDocument(t, sampleChoice{})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	for body, ok := range map[string]bool{
		`{"login":"hubot"}`:                       true,
		`{"writers":true}`:                        true,
		`{"login":"hubot","writers":false}`:       true,
		`{"login":"","writers":true}`:             true,
		`{"login":"hubot","writers":true}`:        false,
		`{}`:                                      false,
		`{"writers":false}`:                       false,
		`{"login":""}`:                            false,
		`{"note":"x"}`:                            false,
		`{"login":"hubot","note":"x","extra":1}`:  false,
		`{"login":"hubot"} {"login":"another"}`:   false,
		`not json`:                                false,
		`{"login":"é","writers":false}`:           true,
		`{"login":"hubot","writers":"true"}`:      false,
		`{"login":"hubot","note":"also allowed"}`: true,
	} {
		if err := ValidateRequest(doc, "PUT", "/c", []byte(body)); (err == nil) != ok {
			t.Errorf("%s: ValidateRequest = %v, want ok %t", body, err, ok)
		}
	}

	// A REQUEST THE DOCUMENT DESCRIBES NO BODY FOR is said so, never taken as any body.
	if err := ValidateRequest(doc, "GET", "/c", []byte(`{}`)); err == nil ||
		!strings.Contains(err.Error(), "no request body") {
		t.Errorf("a route with no body: %v", err)
	}
}

// ALTERNATIVES THE DOCUMENT COULD NOT SAY ARE REFUSED: one naming a member the body has not, one of a kind
// whose set cannot be told, and a single alternative.
func TestAlternativesTheDocumentCannotSayAreRefused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		request any
		want    string
	}{
		"a member it has not":  {sampleBadChoice{}, `names "nobody", which it has not`},
		"a number":             {sampleOddChoice{}, `"count" is neither a boolean nor a string`},
		"one alone":            {sampleLoneChoice{}, "names 1 alternatives, not two or more"},
		"an empty group":       {sampleEmptyChoice{}, "is empty or names a member twice"},
		"a member twice":       {sampleTwiceChoice{}, "is empty or names a member twice"},
		"an alternative twice": {sampleRepeatedChoice{}, "names the alternative [writers login] twice"},
	} {
		if _, err := choiceDocument(t, c.request); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Generate = %v, want one saying %q", name, err, c.want)
		}
	}
}

// THE CHECK COUNTS CODE POINTS, as JSON Schema's minLength does, and a branch the document got wrong is the
// document's fault even beside a branch that matches.
func TestTheCheckCountsCodePointsAndSaysTheDocumentsOwnFault(t *testing.T) {
	t.Parallel()

	v := &validator{doc: map[string]any{}}
	if err := v.check(map[string]any{"minLength": float64(2)}, "\u00e9", "$"); err == nil {
		t.Error("one code point of two bytes met a minLength of two")
	}
	if err := v.check(map[string]any{"minLength": float64(2)}, "ab", "$"); err != nil {
		t.Errorf("two code points: %v", err)
	}

	broken := map[string]any{"oneOf": []any{map[string]any{}, map[string]any{"$ref": "#/components/schemas/gone"}}}
	if err := v.check(broken, "anything", "$"); !errors.Is(err, errDocument) {
		t.Errorf("a oneOf with a broken branch: %v", err)
	}
	// NOR BEHIND AN anyOf, as a pointer is written, whichever of its branches comes first.
	for _, inner := range [][]any{
		{map[string]any{"$ref": "#/components/schemas/gone"}, map[string]any{"type": "string"}},
		{map[string]any{"type": "string"}, map[string]any{"$ref": "#/components/schemas/gone"}},
	} {
		nested := map[string]any{"oneOf": []any{map[string]any{}, map[string]any{"anyOf": inner}}}
		if err := v.check(nested, "anything", "$"); !errors.Is(err, errDocument) {
			t.Errorf("a broken branch behind an anyOf: %v", err)
		}
	}
}

// AN OPTIONAL BODY MAY BE LEFT OUT, AND A REQUIRED ONE MAY NOT.
func TestAnOptionalBodyMayBeLeftOut(t *testing.T) {
	t.Parallel()

	doc, err := Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Routes: []Route{
			{Method: "PUT", Pattern: "/c", OperationID: "putC", Summary: "c", Request: sampleChoice{}, Response: sampleWorded{}},
			{Method: "POST", Pattern: "/o", OperationID: "postO", Summary: "o", Request: sampleChoice{},
				RequestOptional: true, Response: sampleWorded{}},
		}})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := ValidateRequest(doc, "POST", "/o", nil); err != nil {
		t.Errorf("an optional body left out: %v", err)
	}
	if err := ValidateRequest(doc, "POST", "/o", []byte(`{}`)); err == nil {
		t.Error("an optional body sent is not held to its schema")
	}
	if err := ValidateRequest(doc, "PUT", "/c", []byte("  ")); err == nil {
		t.Error("a required body left out was taken")
	}
}
