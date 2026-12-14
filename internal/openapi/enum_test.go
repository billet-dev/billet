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

// wordSource is sampleWord's declaration as a source file the generator reads, under this package's path,
// with extra declared beside it.
func wordSource(t *testing.T, consts string, extra ...string) map[string]string {
	t.Helper()

	dir := t.TempDir()
	src := "package openapi\n\n// sampleWord is a closed member.\ntype sampleWord string\n\n" +
		"// sampleOther is another.\ntype sampleOther string\n\n" + strings.Join(extra, "\n") +
		"\nconst (\n" + consts + ")\n"
	if err := os.WriteFile(filepath.Join(dir, "word.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	return map[string]string{"github.com/billet-dev/billet/internal/openapi": dir}
}

func wordDocument(t *testing.T, consts string, extra ...string) ([]byte, error) {
	t.Helper()

	return Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Sources: wordSource(t, consts, extra...),
		Routes:  []Route{{Method: "GET", Pattern: "/w", OperationID: "getW", Summary: "w", Response: sampleWorded{}}}})
}

// memberEnum is the values the document names for one member of a schema's properties, nil for none.
func memberEnum(t *testing.T, props map[string]any, member string) []any {
	t.Helper()

	schema, ok := props[member].(map[string]any)
	if !ok {
		t.Fatalf("no schema for %s: %v", member, props[member])
	}
	enum, ok := schema["enum"].([]any)
	if !ok {
		return nil
	}

	return enum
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
	if enum := memberEnum(t, props, "word"); !slices.Equal(enum, []any{"a", "b"}) {
		t.Errorf("the closed member's values are %v, want [a b] each once in order", enum)
	}
	if enum := memberEnum(t, props, "free"); enum != nil {
		t.Errorf("a plain string named values: %v", enum)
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
		"a number": "\tsampleWordA sampleWord = \"a\"\n\tsampleWordB sampleWord = 2\n",
		// UNTYPED, BUT OF THE CLOSED TYPE, as Go gives an expression of one of its constants.
		"computed untyped":             "\tsampleWordA sampleWord = \"a\"\n\tsampleWordLater = sampleWordA + \"_later\"\n",
		"converted computed":           "\tsampleWordA sampleWord = \"a\"\n\tsampleWordB = sampleWord(\"b\" + \"c\")\n",
		"repeating a conversion":       "\tsampleWordA = sampleWord(\"a\")\n\tsampleWordB\n",
		"computed from a conversion":   "\tsampleWordA = sampleWord(\"a\")\n\tsampleWordLater = sampleWordA + \"_later\"\n",
		"a conversion computed inline": "\tsampleWordA sampleWord = \"a\"\n\tsampleWordLater = sampleWord(\"b\") + \"_later\"\n",
	} {
		if _, err := wordDocument(t, consts); err == nil {
			t.Errorf("%s: a document was written", name)
		}
	}

	// A GENERIC STRING TYPE, whose constants could not be told apart by instance.
	if _, err := wordDocument(t, "\tsampleWordA sampleWord = \"a\"\n", "type sampleLabel[T any] string\n"); err == nil {
		t.Error("a generic string type: a document was written")
	}
}

// A CLOSED MEMBER'S VALUES ARE ITS OWN WHATEVER BLOCK DECLARES THEM: a block most of which is another closed
// type, or a number, neither drops them nor lends them its own.
func TestAClosedMembersValuesAreItsOwnInABlockOfSeveralTypes(t *testing.T) {
	t.Parallel()

	doc, err := wordDocument(t, "\tsampleOtherX sampleOther = \"x\"\n\tsampleWordA sampleWord = \"a\"\n"+
		"\tsampleOtherY sampleOther = \"y\"\n\tsampleOtherZ sampleOther = \"z\"\n\tsampleCount = 3\n"+
		"\tsampleWordB sampleWord = \"b\"\n")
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
	if enum := memberEnum(t, props, "word"); !slices.Equal(enum, []any{"a", "b"}) {
		t.Errorf("the closed member's values are %v, want its own [a b]", enum)
	}
	if err := Validate(doc, "GET", "/w", 200, []byte(`{"word":"x","words":[],"free":""}`)); err == nil {
		t.Error("another closed type's value was taken for this one's")
	}
}

// A CONSTANT OF A CLOSED TYPE IS ONE HOWEVER IT IS SPELLED: through an alias, in parentheses, or converted
// from a literal; an alias of plain string is no closed type.
func TestAClosedTypesConstantsAreItsHoweverSpelled(t *testing.T) {
	t.Parallel()

	doc, err := wordDocument(t, "\tsampleWordA sampleWord = \"a\"\n\tsampleWordB sampleAlias = \"b\"\n"+
		"\tsampleWordC (sampleWord) = \"c\"\n\tsampleWordD = sampleWord(\"d\")\n\tsamplePlain sampleString = \"p\"\n",
		"type sampleAlias = (sampleWord)\n", "type sampleString = string\n")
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
	if enum := memberEnum(t, props, "word"); !slices.Equal(enum, []any{"a", "b", "c", "d"}) {
		t.Errorf("the closed member's values are %v, want [a b c d]", enum)
	}
}

// A FIXED-LENGTH ARRAY OF A CLOSED MEMBER IS AN ARRAY OF ITS VALUES: never null, and an item outside them
// fails the check.
func TestAFixedArrayOfAClosedMemberHoldsItsValues(t *testing.T) {
	t.Parallel()

	doc, err := Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Sources: wordSource(t, "\tsampleWordA sampleWord = \"a\"\n"),
		Routes:  []Route{{Method: "GET", Pattern: "/p", OperationID: "getP", Summary: "p", Response: samplePair{}}}})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for answer, ok := range map[string]bool{
		`{"pair":["a","a"]}`: true,
		`{"pair":["a","b"]}`: false,
		`{"pair":"a"}`:       false,
		`{"pair":null}`:      false,
	} {
		if err := Validate(doc, "GET", "/p", 200, []byte(answer)); (err == nil) != ok {
			t.Errorf("%s: Validate = %v, want ok %t", answer, err, ok)
		}
	}
}

// samplePair is an answer holding a fixed-length array of a closed member.
type samplePair struct {
	Pair [2]sampleWord `json:"pair"`
}

// ONE CONVERSION TYPES NO OTHER NAME OF ITS SPEC: a plain string declared beside a closed constant is no value
// of the closed type.
func TestAConversionTypesNoOtherNameOfItsSpec(t *testing.T) {
	t.Parallel()

	doc, err := wordDocument(t, "\tsampleWordA, sampleLabel = sampleWord(\"a\"), \"display\"\n")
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
	if enum := memberEnum(t, props, "word"); !slices.Equal(enum, []any{"a"}) {
		t.Errorf("the closed member's values are %v, want [a]", enum)
	}
}
