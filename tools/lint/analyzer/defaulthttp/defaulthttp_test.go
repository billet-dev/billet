package defaulthttp_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/billet-dev/billet/tools/lint/analyzer/defaulthttp"
)

// AN ANALYZER THAT STOPS DETECTING ANYTHING STILL REPORTS ZERO, which reads exactly
// like a clean tree, so the fixtures carry both halves: package a's test file holds
// every shape it must find beside the ones it must leave (and a non-test file it must
// not judge), b's test binary serves through no httptest and is quiet, and c imports
// httptest only through a helper and is judged all the same.
func TestDefaultHTTPFindsTheSharedTransportBesideHTTPTest(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), defaulthttp.Analyzer, "a", "b", "c")
}
