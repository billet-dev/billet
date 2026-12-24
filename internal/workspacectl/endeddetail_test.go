package workspacectl

import (
	"os"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A MICROVM IMAGE THAT DID NOT BUILD IS SAID AS THAT, pointing at the docs' list of causes, whole
// within a golden's detail and at a heading the page has; any other backend's builder is a VMM.
func TestAMicroVMImageThatDidNotBuildPointsAtItsCauses(t *testing.T) {
	t.Parallel()

	for said, names := range map[bool]string{true: "kept as its build output", false: "could not be read"} {
		got := endedDetail(config.ProviderLambdaMicroVM, said)
		if !strings.HasPrefix(got, "its image did not build") || !strings.HasSuffix(got, microVMImageHelp) ||
			!strings.Contains(got, names) || len(got) > maxGoldenDetail {
			t.Errorf("a MicroVM image that did not build, its log kept %t, is described %q", said, got)
		}
	}

	if got := endedDetail(config.ProviderFirecracker, false); got !=
		"its builder's VMM ended by itself before it was captured, as its host proved" {
		t.Errorf("a Firecracker builder that ended is described %q", got)
	}

	const base = "https://billet.readthedocs.io/en/latest/"

	page, anchor, _ := strings.Cut(strings.TrimPrefix(microVMImageHelp, base), "#")
	if page != "deploying/aws-lambda-microvm.html" {
		t.Fatalf("the help is on %q, which is not the page read below", page)
	}

	// BY ITS WHOLE PATH, which is how a change to the page selects this test (scripts/verify-readers.tsv).
	doc, err := os.ReadFile("../../docs/deploying/aws-lambda-microvm.md")
	if err != nil {
		t.Fatal(err)
	}

	for line := range strings.Lines(string(doc)) {
		if h, ok := strings.CutPrefix(strings.TrimSpace(line), "### "); ok &&
			strings.ReplaceAll(strings.ToLower(h), " ", "-") == anchor {
			return
		}
	}

	t.Errorf("the page has no heading for #%s", anchor)
}
