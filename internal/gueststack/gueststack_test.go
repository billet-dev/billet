package gueststack

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// aFailedStack is the record a start that failed at once writes (#518).
func aFailedStack() Record {
	return Record{State: StateFailed, Services: map[string]string{"api": StateStarting, "db": StateHealthy},
		Seconds: 1.5, Began: "2026-12-13T20:08:40Z", Start: &StartOutcome{Result: "exit-code", Exit: "status 1",
			Output: []string{"stack: ERROR: no api/.env: the workspace secret that carries the dev secrets was not " +
				"delivered", "<tag> & quote \" back\\slash"}}}
}

// A STACK'S RECORD IS ONE LINE, ITS OWN ENCODING, READ BACK WHOLE (#518): what golden start writes
// is what the guest's service answers and the control plane reads, nothing HTML-escaped.
func TestAStacksRecordIsReadBackWhole(t *testing.T) {
	t.Parallel()

	rec := aFailedStack()

	line, err := rec.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	if bytes.Count(line, []byte("\n")) != 1 || !bytes.Contains(line, []byte("<tag> & quote")) {
		t.Errorf("the record encoded as %q, want one line with its words as they are", line)
	}

	got, err := ReadAnswer(bytes.NewReader(line))
	if err != nil || got.State != rec.State || got.Start == nil || got.Start.Exit != "status 1" ||
		len(got.Start.Output) != 2 || got.Services["api"] != StateStarting {
		t.Fatalf("ReadAnswer = %+v, %v", got, err)
	}

	path := filepath.Join(t.TempDir(), "stack.json")
	if err := WriteStatus(path, rec); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}

	if back, err := ReadStatus(path); err != nil || back.Began != rec.Began {
		t.Errorf("ReadStatus = %+v, %v", back, err)
	}

	if _, err := ReadStatus(filepath.Join(t.TempDir(), "none.json")); !errors.Is(err, ErrNoRecord) {
		t.Errorf("an absent record read as %v, want ErrNoRecord", err)
	}
}

// A RECORD OUTSIDE ITS GRAMMAR IS REFUSED, AND SO IS ANY ANSWER THAT IS NOT ONE RECORD'S OWN LINE
// (#518): could-not-tell, never a stack's state, and nothing the guest wrote is quoted.
func TestARecordOutsideItsGrammarIsRefused(t *testing.T) {
	t.Parallel()

	tooMany := map[string]string{}
	for i := range MaxServices + 1 {
		tooMany["s"+strings.Repeat("x", i%10)+string(rune('a'+i%26))+string(rune('a'+i/26))] = StateHealthy
	}

	for name, mutate := range map[string]func(*Record){
		"a state that is none":             func(r *Record) { r.State = "fine" },
		"a service named as none is":       func(r *Record) { r.Services = map[string]string{"-api": StateHealthy} },
		"a service in no state":            func(r *Record) { r.Services = map[string]string{"api": "ok"} },
		"too many services":                func(r *Record) { r.Services = tooMany },
		"a container named as none is":     func(r *Record) { r.Undeclared = []string{"a b"} },
		"a beginning that is no time":      func(r *Record) { r.Began = "yesterday" },
		"a time past its range":            func(r *Record) { r.Seconds = 3 * 60 * 60 },
		"a result that is no result":       func(r *Record) { r.Start.Result = "Exit Code" },
		"an exit that is none":             func(r *Record) { r.Start.Exit = "status -1" },
		"a line with a control":            func(r *Record) { r.Start.Output = []string{"a\x1bb"} },
		"a line with a bidi mark":          func(r *Record) { r.Start.Output = []string{"a\u202eb"} },
		"a line past its bound":            func(r *Record) { r.Start.Output = []string{strings.Repeat("a", MaxStartLineSize+1)} },
		"output past its bound":            func(r *Record) { r.Start.Output = bigOutput() },
		"a start's end said of none begun": func(r *Record) { r.State = StateNotStarted },
		"a start's end said under way":     func(r *Record) { r.State = StateStarting },
		"stopped and left running": func(r *Record) {
			r.State, r.Start.Result, r.Start.Exit = StateTimedOut, "", ""
			r.Start.Stopped, r.Start.Running = true, true
		},
		"stopped and not proved stopped": func(r *Record) {
			r.State, r.Start.Result, r.Start.Exit = StateTimedOut, "", ""
			r.Start.Stopped, r.Start.StopUnproved = true, true
		},
		"running and not proved stopped": func(r *Record) {
			r.State, r.Start.Result, r.Start.Exit = StateTimedOut, "", ""
			r.Start.Running, r.Start.StopUnproved = true, true
		},
		"a start's end said of a healthy stack": func(r *Record) { r.State = StateHealthy },
		"stopped at a bound a failed stack did not reach": func(r *Record) {
			r.Start.Stopped = true
		},
		"running and how it ended": func(r *Record) {
			r.State, r.Start.Running = StateTimedOut, true
		},
		"more lines than a record holds": func(r *Record) {
			r.Start.Output = make([]string, MaxStartLines+1)
		},
	} {
		rec := aFailedStack()
		mutate(&rec)

		if _, err := rec.Encode(); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: Encode = %v, want ErrMalformed", name, err)
		}
	}

	good, err := aFailedStack().Encode()
	if err != nil {
		t.Fatal(err)
	}

	for name, answer := range map[string]string{
		"a member no record has": `{"state":"healthy","seconds":1,"shell":"sh"}` + "\n",
		"not its own encoding":   `{"seconds":1,"state":"healthy"}` + "\n",
		"two values":             `{"state":"healthy","seconds":1}{}` + "\n",
		"followed by more":       string(good) + "more",
		"a line past its bound":  `{"state":"healthy","seconds":1,"began":"` + strings.Repeat("x", MaxLine) + `"}`,
		"no line":                `{"state":"healthy","seconds":1}`,
		"a state that is none":   `{"state":"fine","seconds":1}` + "\n",
	} {
		_, err := ReadAnswer(strings.NewReader(answer))

		switch name {
		case "no line":
			if err == nil || errors.Is(err, ErrMalformed) {
				t.Errorf("%s: ReadAnswer = %v, want the stream's own error", name, err)
			}
		default:
			if !errors.Is(err, ErrMalformed) {
				t.Errorf("%s: ReadAnswer = %v, want ErrMalformed", name, err)
			}
		}

		if err != nil && strings.Contains(err.Error(), "shell") {
			t.Errorf("%s: the refusal quotes the guest: %v", name, err)
		}
	}
}

// bigOutput is 20 lines of 300 bytes: within each line's bound, past the output's.
func bigOutput() []string {
	out := make([]string, MaxStartLines)
	for i := range out {
		out[i] = strings.Repeat("o", 300)
	}

	return out
}

// A RECORD THAT IS NOT A REGULAR FILE IS NEITHER ABSENT NOR A STACK (#518): could-not-tell.
func TestARecordThatIsNoFileIsNotRead(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	link := filepath.Join(dir, "stack.json")

	if err := os.Symlink(filepath.Join(dir, "elsewhere"), link); err != nil {
		t.Fatal(err)
	}

	if _, err := ReadStatus(link); err == nil || errors.Is(err, ErrNoRecord) {
		t.Errorf("a link read as %v, want could-not-tell", err)
	}
}

// EACH START A TIMED OUT STACK'S WRITER SAYS IS ONE ITS READER TAKES (#518): stopped at its bound with
// how it ended, not proved stopped, or left running, each alone.
func TestEachTimedOutStartIsRead(t *testing.T) {
	t.Parallel()

	for name, start := range map[string]StartOutcome{
		"stopped":         {Stopped: true, Result: "signal", Exit: "signal 15", Output: []string{"a"}},
		"not proved":      {StopUnproved: true, Output: []string{"a"}},
		"left running":    {Running: true, Output: []string{"a"}},
		"ended by itself": {Result: "exit-code", Exit: "status 1"},
	} {
		rec := Record{State: StateTimedOut, Seconds: 600, Start: &start}

		line, err := rec.Encode()
		if err != nil {
			t.Errorf("%s: Encode = %v", name, err)

			continue
		}

		if got, err := ReadAnswer(bytes.NewReader(line)); err != nil || got.Start == nil ||
			!reflect.DeepEqual(*got.Start, start) {
			t.Errorf("%s: read back as %+v, %v", name, got.Start, err)
		}
	}
}
