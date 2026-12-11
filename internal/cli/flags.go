package cli

import (
	"flag"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// NewFlagSet returns a FlagSet whose help output goes to out and which does
// not print its own error banner on top of ours.
func NewFlagSet(name string, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(out)

	return fs
}

// Parse rejects leftover positional arguments, so a typo like
// `billet server --dry-run extra` fails instead of being silently ignored.
func Parse(fs *flag.FlagSet, args []string) error {
	return ParseWithArgs(fs, args, 0)
}

// ParseWithArgs parses flags for a command that takes positional arguments.
//
// A COMMAND MUST SAY HOW MANY IT WANTS. The default of zero catches a typo'd flag,
// which flag.Parse hands back as a positional rather than rejecting: `billet server
// -dvе` becomes an argument, the flag stays false, and the process runs in a mode
// nobody asked for.
func ParseWithArgs(fs *flag.FlagSet, args []string, want int) error {
	if err := fs.Parse(args); err != nil {
		return err
	}

	if fs.NArg() > want {
		return fmt.Errorf("unexpected argument %q", fs.Arg(want))
	}

	return nil
}

// ParseWithName parses a command that takes one positional argument, whichever
// side of the flags it was written on.
//
// GO'S FLAG PACKAGE STOPS AT THE FIRST POSITIONAL, so `billet ca issue epyc-1
// --config x.yaml` leaves the config path sitting in the argument list, silently
// ignored — and that is the order every operator writes and every README example
// uses. So the flags are parsed twice.
func ParseWithName(fs *flag.FlagSet, args []string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", err
	}

	rest := fs.Args()
	if len(rest) == 0 {
		return "", nil
	}

	name := rest[0]

	if err := fs.Parse(rest[1:]); err != nil {
		return "", err
	}

	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	return name, nil
}

// Span defines a flag of a span of time, as ParseSpan reads one (14d or 36h), with def
// its default, and answers where it is kept, as flag.FlagSet.Duration does: every
// --since that is a span takes one grammar (#1885).
func Span(fs *flag.FlagSet, name string, def time.Duration, usage string) *time.Duration {
	p := new(time.Duration)
	*p = def
	SpanVar(fs, p, name, usage)

	return p
}

// SpanVar defines a span flag kept at p, whose value when the flag is defined is its
// default.
func SpanVar(fs *flag.FlagSet, p *time.Duration, name, usage string) {
	fs.Var((*spanValue)(p), name, usage+", a `span` of whole days such as 7d or a duration such as 36h")
}

// spanValue is a span flag's value, written back as an operator would write it.
type spanValue time.Duration

func (v *spanValue) String() string {
	if v == nil {
		return ""
	}

	d := time.Duration(*v)
	if d > 0 && d%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}

	return d.String()
}

func (v *spanValue) Set(s string) error {
	d, err := ParseSpan(s)
	if err != nil {
		return err
	}

	*v = spanValue(d)

	return nil
}

// ParseSpan is a span of time as an operator writes one on a command line: a whole
// number of days such as 14d, or a Go duration such as 36h. It is refused unless it is
// positive.
func ParseSpan(s string) (time.Duration, error) {
	var d time.Duration

	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseInt(days, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%q is not a number of days such as 14d", s)
		}

		// CHECKED BEFORE THE MULTIPLICATION, whose overflow can land on a positive
		// span that is nothing the operator asked for, from either direction.
		if n <= 0 || n > int64(math.MaxInt64/(24*time.Hour)) {
			return 0, fmt.Errorf("%q is not a positive span a duration can hold", s)
		}

		d = time.Duration(n) * 24 * time.Hour
	} else {
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("%q is not a span of time such as 14d or 36h", s)
		}

		d = parsed
	}

	if d <= 0 {
		return 0, fmt.Errorf("%q is not positive", s)
	}

	return d, nil
}
