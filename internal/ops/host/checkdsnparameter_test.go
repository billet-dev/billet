package host

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/state"
)

// THE COMMAND READS THROUGH THE LEDGER'S OWN READER, which every other test here replaces.
func TestCheckDSNParameterReadsAsTheLedgerDoes(t *testing.T) {
	if reflect.ValueOf(checkParameterDSN).Pointer() != reflect.ValueOf(app.DSNFromParameter).Pointer() {
		t.Fatal("billet check --dsn-parameter does not read with app.DSNFromParameter")
	}
}

func stubParameterDSN(t *testing.T, read func(ctx context.Context, region, name string) (state.DSN, error)) {
	t.Helper()

	restore := checkParameterDSN
	t.Cleanup(func() { checkParameterDSN = restore })

	checkParameterDSN = read
}

// THE PARAMETER IS READ AND NOTHING OF ITS VALUE IS SAID, with no configuration in place.
func TestCheckDSNParameterSaysAParameterIsReadable(t *testing.T) {
	const dsn = "postgres://billet:hunter2@db/billet"

	var read string

	stubParameterDSN(t, func(_ context.Context, region, name string) (state.DSN, error) {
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

	stubParameterDSN(t, func(context.Context, string, string) (state.DSN, error) { return "", denied })

	if out, err := runConfigOnly(t, "--dsn-parameter", "us-west-2:/b/dsn"); !errors.Is(err, denied) || out != "" {
		t.Fatalf("answered %q and %v", out, err)
	}
}

// AN INTERRUPTED COMMAND STOPS READING: its context is the read's.
func TestCheckDSNParameterReadsUnderItsCallersContext(t *testing.T) {
	stubParameterDSN(t, func(ctx context.Context, _, _ string) (state.DSN, error) { return "", ctx.Err() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	env := cli.Env{Stdout: io.Discard, Stderr: io.Discard, Getenv: func(string) string { return "" }}
	if err := Check(ctx, env, []string{"--dsn-parameter", "us-west-2:/b/dsn"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("an interrupted read answered %v", err)
	}
}

// AN OPERAND THAT IS NOT A PARAMETER IS REFUSED UNREAD AND UNQUOTED: it may be the
// connection string itself.
func TestCheckDSNParameterRefusesWhatIsNoParameter(t *testing.T) {
	stubParameterDSN(t, func(_ context.Context, region, name string) (state.DSN, error) {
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

	for _, other := range []string{
		"--authorize", "--config-only=false", "--config=x", "--backup-wait=1m", "--maintenance-probe", "--show-address",
	} {
		if _, err := runConfigOnly(t, "--dsn-parameter", "us-west-2:/b/dsn", other); err == nil ||
			!strings.Contains(err.Error(), "refuses every other flag") {
			t.Errorf("%s beside it answered %v", other, err)
		}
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
