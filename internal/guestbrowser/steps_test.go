package guestbrowser

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func num(n int64) *int64 { return &n }

func someSteps() StartSteps {
	return StartSteps{
		Admit:   StartStep{Millis: 1, MajorFaults: num(2), ReadKiB: num(3)},
		Prepare: StartStep{Millis: 4, MajorFaults: num(0), ReadKiB: num(0)},
		Display: StartStep{Millis: 5},
		Answer:  StartStep{Millis: 6000, MajorFaults: num(700), ReadKiB: num(80000)},
		Port:    StartStep{Millis: 7, MajorFaults: num(8), ReadKiB: num(9)},
		Page:    StartStep{Millis: 10, MajorFaults: num(11), ReadKiB: num(12)},
	}
}

// AN ENGINE SAYS HOW ITS LAUNCH STARTED, step by step, a counter it could not read said so and
// never zero; an engine older than the question refuses it, which is ErrEngineTooOld; and a number
// no start could have, or a reply that carries anything else, is ErrUnknown, quoted nowhere.
func TestAnEngineSaysHowItsLaunchStarted(t *testing.T) {
	t.Parallel()

	got, err := StepsOf(t.Context(), answering(t, &fakeBrowsers{steps: someSteps()}), testLaunch)
	if err != nil || !reflect.DeepEqual(got, someSteps()) {
		t.Errorf("the engine answered %+v, %v; want %+v", got, err, someSteps())
	}

	if _, err := StepsOf(t.Context(), answering(t, &fakeBrowsers{}), strings.Repeat("0", 32)); !errors.Is(err,
		ErrNotRunning) {
		t.Errorf("a launch that is not running answered %v; want ErrNotRunning", err)
	}

	if _, err := StepsOf(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n"),
		testLaunch); !errors.Is(err, ErrEngineTooOld) {
		t.Errorf("an engine that cannot read the request answered %v; want ErrEngineTooOld", err)
	}

	for name, line := range map[string]string{
		"no steps":           `{"ok":true}`,
		"steps null":         `{"ok":true,"steps":null}`,
		"another step":       `{"ok":true,"steps":{"hello":{"ms":1}}}`,
		"a negative time":    `{"ok":true,"steps":{"admit":{"ms":-1}}}`,
		"a time past an age": `{"ok":true,"steps":{"page":{"ms":3600001}}}`,
		"a negative count":   `{"ok":true,"steps":{"port":{"ms":1,"major_faults":-1}}}`,
		"a count past any":   `{"ok":true,"steps":{"answer":{"ms":1,"read_kib":1099511627777}}}`,
		"a word for a time":  `{"ok":true,"steps":{"admit":{"ms":"hello"}}}`,
		"a state besides":    `{"ok":true,"state":"running","steps":{}}`,
		"more after it":      `{"ok":true,"steps":{}}` + "\nhello",
	} {
		_, err := StepsOf(t.Context(), replyFrom(t, line+"\n"), testLaunch)
		if !errors.Is(err, ErrUnknown) || strings.Contains(err.Error(), "hello") {
			t.Errorf("%s: answered %v; want ErrUnknown quoting nothing", name, err)
		}
	}
}

// THE LARGEST ANSWER FITS THE REPLY'S LINE, so no start is too slow to be said.
func TestTheLongestStepsFitTheReply(t *testing.T) {
	t.Parallel()

	most := StartStep{Millis: maxStepMillis, MajorFaults: num(maxStepCounter), ReadKiB: num(maxStepCounter)}
	all := StartSteps{Admit: most, Prepare: most, Display: most, Answer: most, Port: most, Page: most}

	got, err := StepsOf(t.Context(), answering(t, &fakeBrowsers{steps: all}), testLaunch)
	if err != nil || !reflect.DeepEqual(got, all) {
		t.Errorf("the longest steps answered %+v, %v", got, err)
	}
}

// THE QUESTION NAMES ITS LAUNCH AND CARRIES NOTHING ELSE.
func TestAStepsRequestCarriesNothingElse(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]controlRequest{
		"no launch":    {Op: opSteps},
		"a save":       {Op: opSteps, Launch: testLaunch, Save: true},
		"an identity":  {Op: opSteps, Launch: testLaunch, Identity: json.RawMessage(`{}`)},
		"hosts":        {Op: opSteps, Launch: testLaunch, Hosts: []string{"a.example.com"}},
		"a probe's":    {Op: opSteps, Launch: testLaunch, Within: 1},
		"a profile":    {Op: opSteps, Launch: testLaunch, Profile: 1},
		"a learn":      {Op: opSteps, Launch: testLaunch, Learn: true},
		"a recording":  {Op: opSteps, Launch: testLaunch, RecordHosts: true},
		"not a launch": {Op: opSteps, Launch: "hello"},
	} {
		if reply := answerSteps(req, &fakeBrowsers{}); reply.OK || reply.Error != CodeRequestInvalid {
			t.Errorf("%s: answered %+v; want request_invalid", name, reply)
		}
	}
}

// A STEP IS TIMED FROM THE END OF THE ONE BEFORE, AND COUNTS WHAT THE GUEST READ IN IT ALONE; one
// whose counters could not be read at either end, or that went backwards, says it could not tell.
func TestAStepCountsWhatWasReadInIt(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "vmstat")
	write := func(body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("nr_free_pages 1\npgpgin 100\npgpgout 7\npgfault 9\npgmajfault 10\n")

	c := newStepClock(path)
	c.at = c.at.Add(-3 * time.Second)

	var first, second, unread, after, backwards StartStep

	write("pgpgin 150\npgmajfault 12\n")
	c.mark(&first)

	write("pgpgin 151\npgmajfault 12\n")
	c.mark(&second)

	write("pgpgin 160\n")
	c.mark(&unread)

	write("pgpgin 170\npgmajfault 20\n")
	c.mark(&after)

	write("pgpgin 1\npgmajfault 20\n")
	c.mark(&backwards)

	if first.Millis < 3000 || first.MajorFaults == nil || *first.MajorFaults != 2 || *first.ReadKiB != 50 {
		t.Errorf("the first step is %+v, want 3 s, 2 faults and 50 KiB", first)
	}

	if second.Millis >= 3000 || second.MajorFaults == nil || *second.MajorFaults != 0 || *second.ReadKiB != 1 {
		t.Errorf("the second step is %+v, want its own time, no fault and 1 KiB", second)
	}

	for name, s := range map[string]StartStep{"unread": unread, "the one after": after, "backwards": backwards} {
		if s.MajorFaults != nil || s.ReadKiB != nil {
			t.Errorf("%s: counted %+v, want neither known", name, s)
		}
	}
}

// THE KERNEL'S COUNTERS ARE READ STRICTLY: a missing file, counter or number is could-not-tell.
func TestTheKernelsCountersAreReadStrictly(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"no faults": "pgpgin 1\n", "no reads": "pgmajfault 1\n", "not a number": "pgpgin x\npgmajfault 1\n",
		"a negative": "pgpgin 1\npgmajfault -1\n", "nothing": "",
	} {
		path := filepath.Join(t.TempDir(), "vmstat")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, _, ok := readVMStat(path); ok {
			t.Errorf("%s: was read", name)
		}
	}

	if _, _, ok := readVMStat(filepath.Join(t.TempDir(), "absent")); ok {
		t.Error("an absent file was read")
	}
}
