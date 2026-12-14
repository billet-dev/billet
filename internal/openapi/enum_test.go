package openapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// sampleWord is a closed member: its values are its constants, as the source the test writes declares them.
type sampleWord string

type sampleWorded struct {
	Word  sampleWord   `json:"word"`
	Maybe *sampleWord  `json:"maybe,omitempty"`
	Words []sampleWord `json:"words"`
	Free  string       `json:"free"`
}

// wordSource is sampleWord's declaration as a source file the generator reads, under this package's path.
func wordSource(t *testing.T, consts string) map[string]string {
	t.Helper()

	dir := t.TempDir()
	src := "package openapi\n\n// sampleWord is a closed member.\ntype sampleWord string\n\nconst (\n" + consts + ")\n"
	if err := os.WriteFile(filepath.Join(dir, "word.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	return map[string]string{"github.com/billet-dev/billet/internal/openapi": dir}
}

func wordDocument(t *testing.T, consts string) ([]byte, error) {
	t.Helper()

	return Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Sources: wordSource(t, consts),
		Routes:  []Route{{Method: "GET", Pattern: "/w", OperationID: "getW", Summary: "w", Response: sampleWorded{}}}})
}

// A CLOSED MEMBER NAMES ITS VALUES, AND AN ANSWER OUTSIDE THEM FAILS THE DOCUMENT'S CHECK (#1328): a named
// string type's own constants are its enum, in their order, wherever the type is a member, a pointer or an
// array's items; a plain string is any string.
func TestAClosedMemberNamesItsValuesAndAnotherFailsTheCheck(t *testing.T) {
	t.Parallel()

	doc, err := wordDocument(t, "\tsampleWordA sampleWord = \"a\"\n\tsampleWordB sampleWord = \"b\"\n\tsampleWordAlso sampleWord = `a`\n")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	var d map[string]any
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatal(err)
	}
	props, ok := dig(d, "components", "schemas", "openapi.sampleWorded", "properties").(map[string]any)
	if !ok {
		t.Fatalf("no schema for the answer: %s", doc)
	}
	word, _ := props["word"].(map[string]any)
	if enum, _ := word["enum"].([]any); !slices.Equal(enum, []any{"a", "b"}) {
		t.Errorf("the closed member's values are %v, want [a b] each once in order", word["enum"])
	}
	if free, _ := props["free"].(map[string]any); free["enum"] != nil {
		t.Errorf("a plain string named values: %v", free)
	}

	for answer, ok := range map[string]bool{
		`{"word":"a","words":["b","a"],"free":"anything"}`: true,
		`{"word":"b","maybe":"a","words":null,"free":""}`:  true,
		`{"word":"c","words":[],"free":"x"}`:               false,
		`{"word":"a","maybe":"c","words":[],"free":"x"}`:   false,
		`{"word":"a","words":["a","nope"],"free":"x"}`:     false,
		`{"word":"","words":[],"free":"x"}`:                false,
	} {
		err := Validate(doc, "GET", "/w", 200, []byte(answer))
		if (err == nil) != ok {
			t.Errorf("%s: Validate = %v, want ok %t", answer, err, ok)
		}
		if err != nil && !ok && !strings.Contains(err.Error(), "is not one of") {
			t.Errorf("%s: refused for another reason: %v", answer, err)
		}
	}
}

// A CONSTANT OF A CLOSED MEMBER'S TYPE THE DOCUMENT COULD NOT SAY IS REFUSED: one computed from another, or
// one whose value is not a string.
func TestAConstantTheDocumentCannotSayIsRefused(t *testing.T) {
	t.Parallel()

	for name, consts := range map[string]string{
		"computed": "\tsampleWordA sampleWord = \"a\"\n\tsampleWordB sampleWord = sampleWordA + \"b\"\n",
		"iota":     "\tsampleWordA sampleWord = \"a\"\n\tsampleWordB\n",
	} {
		if _, err := wordDocument(t, consts); err == nil {
			t.Errorf("%s: a document was written", name)
		}
	}
}
