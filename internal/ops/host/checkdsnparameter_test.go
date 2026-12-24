package host

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"regexp"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/state"
)

func stubParameterDSN(t *testing.T, read func(region, name string) (state.DSN, error)) {
	t.Helper()

	restore := checkParameterDSN
	t.Cleanup(func() { checkParameterDSN = restore })

	checkParameterDSN = func(_ context.Context, region, name string) (state.DSN, error) { return read(region, name) }
}

// THE PARAMETER IS READ AND NOTHING OF ITS VALUE IS SAID, with no configuration in place.
func TestCheckDSNParameterSaysAParameterIsReadable(t *testing.T) {
	const dsn = "postgres://billet:hunter2@db/billet"

	var read string

	stubParameterDSN(t, func(region, name string) (state.DSN, error) {
		read = region + ":" + name

		return dsn, nil
	})

	out, err := runConfigOnly(t, "--dsn-parameter", "us-west-2:/b/dsn")
	if err != nil {
		t.Fatalf("a readable parameter was refused: %v", err)
	}

	if read != "us-west-2:/b/dsn" {
		t.Fatalf("read %q", read)
	}

	if out != "ledger   the parameter /b/dsn in us-west-2 is readable here\n" {
		t.Fatalf("output = %q", out)
	}
}

func TestCheckDSNParameterAnswersWhyItCouldNotRead(t *testing.T) {
	denied := errors.New("no aws credentials")

	stubParameterDSN(t, func(string, string) (state.DSN, error) { return "", denied })

	if out, err := runConfigOnly(t, "--dsn-parameter", "us-west-2:/b/dsn"); !errors.Is(err, denied) || out != "" {
		t.Fatalf("answered %q and %v", out, err)
	}
}

// AN OPERAND THAT IS NOT A PARAMETER IS REFUSED UNREAD AND UNQUOTED: it may be the
// connection string itself.
func TestCheckDSNParameterRefusesWhatIsNoParameter(t *testing.T) {
	stubParameterDSN(t, func(region, name string) (state.DSN, error) {
		t.Errorf("read %s in %s", name, region)

		return "", nil
	})

	for operand, want := range map[string]string{
		"":                                    "takes REGION:NAME",
		"/b/hunter2":                          "takes REGION:NAME",
		"hunter2:/b/dsn":                      "is not an AWS region",
		"us-west-2:hunter2":                   "is not a Parameter Store path",
		"postgres://billet:hunter2@db/billet": "is not an AWS region",
	} {
		_, err := runConfigOnly(t, "--dsn-parameter", operand)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q answered %v, want %q", operand, err, want)
		}
	}

	if _, err := runConfigOnly(t, "--dsn-parameter", "us-west-2:/b/dsn", "--authorize"); err == nil ||
		!strings.Contains(err.Error(), "refuses every other flag") {
		t.Errorf("another flag beside it answered %v", err)
	}
}

// THE CONTRACT THE HOST ROLE READS (ledger-parameter.yml), as --config-only's is.
func TestCheckHelpNamesDSNParameterOnALineOfItsOwn(t *testing.T) {
	var out bytes.Buffer

	if err := Check(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }},
		[]string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("billet check -h answered %v, not help", err)
	}

	if !regexp.MustCompile(`(?m)^[ \t]+--?dsn-parameter([ \t]|$)`).MatchString(out.String()) {
		t.Fatalf("the help names no --dsn-parameter line:\n%s", out.String())
	}
}
