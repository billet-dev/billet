package node

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// HOW LONG SINCE AN IMAGE LAST STARTED IS KEPT ACROSS THE NODE'S PROCESSES: none for one not started
// since the record began, which is said beside it, a duration after, and each image its own. A start
// asked again is measured from what its first was, and one whose guest already runs moves nothing.
func TestWhenAnImageLastStartedIsKept(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "starts.json")
	first := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	for _, step := range []struct {
		image, compute string
		running        bool
		after          time.Duration
		want           string
	}{
		{"a", "c1", false, 0, noneBefore},
		{"a", "c1", false, time.Minute, noneBefore},
		{"a", "c1", true, 2 * time.Minute, noneBefore},
		{"a", "c2", false, 21 * time.Minute, "20m0s"},
		{"a", "c2", false, 22 * time.Minute, "21m0s"},
		{"a", "c2", true, time.Hour, "21m0s"},
		{"a", "c1", true, time.Hour, notKnown},
		{"b", "c3", false, time.Hour, noneBefore},
		{"a", "c4", false, 82 * time.Minute, "1h0m0s"},
		{"a", "c5", false, 80 * time.Minute, notKnown},
		{"a", "c6", false, 81 * time.Minute, "1m0s"},
	} {
		// A NODE PROCESS OF ITS OWN each time.
		got, since, err := (&imageStarts{path: path}).note(step.image, step.compute, step.running,
			func() time.Time { return first.Add(step.after) })
		if err != nil || got != step.want || !since.Equal(first) {
			t.Errorf("%s for %s at %s: answered %q since %s (%v), want %q since %s", step.image, step.compute, step.after,
				got, since, err, step.want, first)
		}
	}
}

// A RECORD THAT CANNOT BE USED IS COULD-NOT-TELL, NEVER A FIRST START: one that does not parse is
// begun again, one that cannot be read is left as it is, and a node keeping none knows nothing.
func TestAnImagesLastStartThatCannotBeReadIsNotAFirst(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"not JSON": "{", "another schema": `{"schema":2,"since":"2026-12-24T10:00:00Z","starts":{}}`,
		"no beginning": `{"schema":1,"starts":{}}`, "no starts": `{"schema":1,"since":"2026-12-24T10:00:00Z"}`,
	} {
		path := filepath.Join(t.TempDir(), "starts.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		s := &imageStarts{path: path}

		if got, _, err := s.note("a", "c1", false, time.Now); err != nil || got != notKnown {
			t.Errorf("%s: answered %q, %v; want unknown", name, got, err)
		}

		if got, _, err := s.note("b", "c2", false, time.Now); err != nil || got != noneBefore {
			t.Errorf("%s: the record begun again answered %q, %v; want none", name, got, err)
		}
	}

	var none *imageStarts
	if got, _, err := none.note("a", "c1", false, time.Now); err != nil || got != notKnown {
		t.Errorf("a node keeping none answered %q, %v; want unknown", got, err)
	}
}

// A START THAT COULD NOT BE KEPT IS NEVER LATER SAID NOT TO HAVE BEEN: the record speaks for no time
// before it once it is written again.
func TestAStartThatCouldNotBeKeptMovesWhenTheRecordBegan(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "starts.json")
	first := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	at := func(after time.Duration) func() time.Time { return func() time.Time { return first.Add(after) } }
	s := &imageStarts{path: path}

	if _, _, err := s.note("a", "c1", false, at(0)); err != nil {
		t.Fatal(err)
	}

	// THE RECORD OUT OF THE WAY, and a directory in its place.
	kept := path + ".kept"
	if err := errors.Join(os.Rename(path, kept), os.Mkdir(path, 0o700)); err != nil {
		t.Fatal(err)
	}

	if got, since, err := s.note("b", "c2", false, at(time.Minute)); err == nil || got != notKnown || !since.IsZero() {
		t.Errorf("a record that is a directory answered %q since %s, %v; want unknown and its error", got, since, err)
	}

	if err := errors.Join(os.Remove(path), os.Rename(kept, path)); err != nil {
		t.Fatal(err)
	}

	got, since, err := s.note("b", "c3", false, at(time.Hour))
	if err != nil || got != noneBefore || !since.Equal(first.Add(time.Minute)) {
		t.Errorf("the next start answered %q since %s, %v; want none since the one lost", got, since, err)
	}

	// NOR IS ONE THE RECORD NAMED FROM BEFORE IT: whether it was the one lost is not known.
	if got, since, err := s.note("a", "c4", false, at(2*time.Hour)); err != nil || got != noneBefore ||
		!since.Equal(first.Add(time.Minute)) {
		t.Errorf("an image started before the one lost answered %q since %s, %v; want none since then", got, since, err)
	}
}

// A START THAT COULD NOT BE WRITTEN IS THE SAME, and a clock set back between two loses neither.
func TestAStartThatCouldNotBeWrittenMovesWhenTheRecordBegan(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "later")
	first := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	at := func(after time.Duration) func() time.Time { return func() time.Time { return first.Add(after) } }
	s := &imageStarts{path: filepath.Join(dir, "starts.json")}

	for _, after := range []time.Duration{time.Minute, 0} {
		if _, _, err := s.note("a", "c1", false, at(after)); err == nil {
			t.Fatal("a record in no directory was written")
		}
	}

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	got, since, err := s.note("a", "c2", false, at(time.Hour))
	if err != nil || got != noneBefore || !since.Equal(first.Add(time.Minute)) {
		t.Errorf("the next start answered %q since %s, %v; want none since the later one lost", got, since, err)
	}
}

// NOR IS ONE WHOSE LAUNCH FAILED OVER A RUNNING GUEST LEFT OUT: its backend may have loaded the image.
func TestAFailedLaunchOverARunningGuestCountsAsAStart(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "starts.json")
	host := newBrowsingHost(t, &fakeEngine{})
	host.launchErr = errors.New("ended, restored and refused")

	cmd := aBrowserLaunch(t)
	cmd.Golden.Disk = "gold@7"

	name := provider.InstanceName(cmd.Compute)
	host.live[name] = &provider.Instance{ID: name, Name: name, Running: true}

	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, slog.New(slog.DiscardHandler),
		WithBrowserImageStarts(path))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false); res.OK {
		t.Fatal("a launch that failed answered it started")
	}

	rec, _, err := (&imageStarts{path: path}).read(time.Now())
	if err != nil || rec.Starts["gold@7"].Compute != cmd.Compute {
		t.Errorf("the record names %+v, %v; want this start the image's last", rec.Starts["gold@7"], err)
	}
}

// A GUEST FOUND RUNNING AND MADE AGAIN LOADED ITS IMAGE: its start is noted, measured from the
// image's last, and not said to be resumed.
func TestAGuestMadeAfreshCountsAsAStart(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "starts.json")
	host := newBrowsingHost(t, &fakeEngine{})
	host.restoresAfresh = true

	cmd := aBrowserLaunch(t)
	cmd.Golden.Disk = "gold@7"

	name := provider.InstanceName(cmd.Compute)
	host.live[name] = &provider.Instance{ID: name, Name: name, Running: true}

	hourAgo := func() time.Time { return time.Now().Add(-time.Hour) }
	if _, _, err := (&imageStarts{path: path}).note("gold@7", "another", false, hourAgo); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer

	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host,
		slog.New(slog.NewJSONHandler(&logged, nil)), WithBrowserImageStarts(path))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false); !res.OK {
		t.Fatalf("the start answered %s", res.Error)
	}

	line := startLine(t, &logged)
	if last, ok := line["image_last_started"].(string); !ok || !strings.HasPrefix(last, "1h0m") || line["resumed"] != false {
		t.Errorf("the start wrote %v; want about an hour, and not resumed", line)
	}

	rec, _, err := (&imageStarts{path: path}).read(time.Now())
	if err != nil || rec.Starts["gold@7"].Compute != cmd.Compute {
		t.Errorf("the record names %+v, %v; want this start the image's last", rec.Starts["gold@7"], err)
	}
}

// AN IMAGE THE RECORD FORGOT IS NEVER SAID TO HAVE HAD NO START in the time the record speaks for,
// and the image being noted is never the one forgotten, whatever its clock says.
func TestForgettingAnImageMovesWhenTheRecordBegan(t *testing.T) {
	t.Parallel()

	s := &imageStarts{path: filepath.Join(t.TempDir(), "starts.json")}
	first := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	rec := imageStartsRecord{Schema: imageStartsSchema, Since: first, Starts: map[string]imageStart{}}

	for i := range maxImageStarts {
		rec.Starts[fmt.Sprintf("image-%03d", i)] = imageStart{At: first.Add(time.Duration(i+1) * time.Minute)}
	}

	if err := s.write(rec); err != nil {
		t.Fatal(err)
	}

	got, since, err := s.note("another", "c1", false, func() time.Time { return first.Add(-time.Hour) })
	if err != nil || got != noneBefore || !since.Equal(first.Add(time.Minute)) {
		t.Errorf("a start past the bound answered %q since %s, %v; want none since the forgotten one's start", got,
			since, err)
	}

	if got, _, err := s.note("another", "c2", false, func() time.Time { return first }); err != nil || got != "1h0m0s" {
		t.Errorf("the image noted past the bound answered %q, %v; want it kept", got, err)
	}
}

// THE HOST'S UPTIME IS THE KERNEL'S, or could-not-tell.
func TestTheHostsUptimeIsReadStrictly(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]string{
		"93.52 170.10\n": "1m33s", "": notKnown, "NaN 1\n": notKnown, "-1 1\n": notKnown, "1e300 1\n": notKnown,
	} {
		path := filepath.Join(t.TempDir(), "uptime")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		if got := hostUptime(path); got != want {
			t.Errorf("%q read %s, want %s", body, got, want)
		}
	}

	if got := hostUptime(filepath.Join(t.TempDir(), "absent")); got != notKnown {
		t.Errorf("no uptime read %s, want unknown", got)
	}

	// AND THIS HOST'S OWN, where its kernel says one.
	if got := hostUptime(uptimePath); (got != notKnown) != (runtime.GOOS == "linux") {
		t.Errorf("this host's uptime read %s on %s", got, runtime.GOOS)
	}
}

// startLine is the one line a start wrote to logged, its fields by name.
func startLine(t *testing.T, logged *bytes.Buffer) map[string]any {
	t.Helper()

	var found map[string]any

	for line := range strings.Lines(logged.String()) {
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			t.Fatalf("a log line is not JSON: %v", err)
		}

		if fields["msg"] != "a browser session's start" {
			continue
		}

		if found != nil {
			t.Fatal("a start wrote more than one line")
		}

		found = fields
	}

	return found
}

// fieldsOf is v, a group of a log line's fields.
func fieldsOf(t *testing.T, v any) map[string]any {
	t.Helper()

	fields, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("a log line's group is %v", v)
	}

	return fields
}

// ONE LINE SAYS WHERE A START'S TIME WENT: the session, the node's steps and its backend's, the
// guest's with what each read, how long since the image last started and since when that is known;
// and a guest that cannot say, or whose engine is too old, leaves the rest said and fails nothing.
func TestAStartSaysWhereItsTimeWentInOneLine(t *testing.T) {
	t.Parallel()

	faults, read := int64(700), int64(80000)

	for name, tc := range map[string]struct {
		stepsErr error
		guest    func(t *testing.T, got any)
	}{
		"an engine that says": {guest: func(t *testing.T, got any) {
			t.Helper()

			guest := fieldsOf(t, got)
			answer := fieldsOf(t, guest["answer"])
			display := fieldsOf(t, guest["display"])

			if len(guest) != 6 || answer["ms"] != 6000.0 || answer["major_faults"] != 700.0 ||
				answer["read_kib"] != 80000.0 || display["ms"] != 5.0 || display["major_faults"] != notKnown {
				t.Errorf("the guest's steps are %v", got)
			}
		}},
		"an engine too old": {stepsErr: guestbrowser.ErrRequestInvalid, guest: func(t *testing.T, got any) {
			t.Helper()

			if got != "engine_too_old" {
				t.Errorf("the guest's steps are %v, want its engine too old", got)
			}
		}},
		"an engine that cannot": {stepsErr: guestbrowser.ErrInternal, guest: func(t *testing.T, got any) {
			t.Helper()

			if got != notKnown {
				t.Errorf("the guest's steps are %v, want unknown", got)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := newBrowsingHost(t, &fakeEngine{stepsErr: tc.stepsErr, steps: guestbrowser.StartSteps{
				Display: guestbrowser.StartStep{Millis: 5},
				Answer:  guestbrowser.StartStep{Millis: 6000, MajorFaults: &faults, ReadKiB: &read},
			}})
			host.launchSteps = []provider.LaunchStep{{Name: "connector", Took: 340 * time.Millisecond}}
			host.firstLaunchTakes = 30 * time.Millisecond

			var logged bytes.Buffer

			a, node := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host,
				slog.New(slog.NewJSONHandler(&logged, nil)),
				WithBrowserImageStarts(filepath.Join(t.TempDir(), "starts.json")))

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false)
			if !res.OK || res.Workspace.Browser == nil {
				t.Fatalf("the launch answered %+v (%s)", res.Workspace, res.Error)
			}

			line := startLine(t, &logged)
			nodes := fieldsOf(t, line["node"])

			if line["session"] != strings.Repeat("c", workspace.IDLength) || line["golden"] != "gold-1" ||
				line["resumed"] != false || line["image_last_started"] != noneBefore {
				t.Errorf("the line is %v", line)
			}

			if since, err := time.Parse(time.RFC3339, fmt.Sprint(line["image_starts_kept_since"])); err != nil ||
				time.Since(since) > time.Hour {
				t.Errorf("the record began %v (%v)", line["image_starts_kept_since"], err)
			}

			if ms, ok := nodes["launch_ms"].(float64); !ok || ms < 30 || nodes["launch_connector_ms"] != 340.0 {
				t.Errorf("the node's steps are %v, want the launch's 30 ms and its connector's 340", nodes)
			}

			for _, field := range []string{"profile_ms", "ready_ms", "listening_ms", "engine_ms", "passkeys_ms"} {
				if _, ok := nodes[field].(float64); !ok {
					t.Errorf("the node's steps say no %s: %v", field, nodes)
				}
			}

			if total, ok := line["total_ms"].(float64); !ok || total < 30 {
				t.Errorf("the whole start is %v ms, want the launch's 30 at least", line["total_ms"])
			}

			tc.guest(t, line["guest"])

			// AN ANSWER GIVEN AGAIN IS NO START, and writes no line.
			logged.Reset()

			if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false); !res.OK {
				t.Fatalf("the launch asked again answered %s", res.Error)
			}

			if line := startLine(t, &logged); line != nil {
				t.Errorf("a start answered again wrote %v", line)
			}
		})
	}
}

// A RECORD THAT CANNOT BE KEPT FAILS NO START, whose line says it does not know.
func TestAStartIsNotFailedForItsImagesRecord(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, newBrowsingHost(t, &fakeEngine{}),
		slog.New(slog.NewJSONHandler(&logged, nil)), WithBrowserImageStarts(t.TempDir()))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, aBrowserLaunch(t), false); !res.OK {
		t.Fatalf("the launch answered %s", res.Error)
	}

	if line := startLine(t, &logged); line["image_last_started"] != notKnown || line["image_starts_kept_since"] != notKnown {
		t.Errorf("the line is %v, want neither known", line)
	}
}

// A START THAT FAILED MAY HAVE LOADED ITS IMAGE, so the next session's is measured from it, whether
// its backend or its engine failed; and one asked again is not measured from itself, says its guest
// ran already where it did, and is noted under its own image.
func TestAFailedStartCountsAsItsImagesLast(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		launchErr, startErr error
		resumed             bool
	}{
		"its backend": {launchErr: errors.New("the bridge did not answer")},
		"its engine":  {startErr: guestbrowser.ErrStartFailed, resumed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "starts.json")
			engine := &fakeEngine{startErr: tc.startErr}
			host := newBrowsingHost(t, engine)
			host.launchErr = tc.launchErr

			var logged bytes.Buffer

			a, node := newAllocatorWithHost(t)
			r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host,
				slog.New(slog.NewJSONHandler(&logged, nil)), WithBrowserImageStarts(path))

			cmd := aBrowserLaunch(t)
			cmd.Golden.Disk = "gold@7"

			if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false); res.OK {
				t.Fatal("a start that failed answered it started")
			}

			if line := startLine(t, &logged); line != nil {
				t.Errorf("a start that failed wrote %v", line)
			}

			// ANOTHER SESSION'S, read by a process of its own from a copy, so it moves nothing here.
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			another := filepath.Join(t.TempDir(), "starts.json")
			if err := os.WriteFile(another, body, 0o600); err != nil {
				t.Fatal(err)
			}

			if got, _, err := (&imageStarts{path: another}).note("gold@7", "another", false, time.Now); err != nil ||
				got == noneBefore || got == notKnown {
				t.Errorf("the next session's start answered %q, %v; want how long ago", got, err)
			}

			host.mu.Lock()
			host.launchErr = nil
			host.mu.Unlock()

			engine.mu.Lock()
			engine.startErr = nil
			engine.mu.Unlock()

			if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, cmd, false); !res.OK {
				t.Fatalf("the start asked again answered %s", res.Error)
			}

			if line := startLine(t, &logged); line["image_last_started"] != noneBefore || line["resumed"] != tc.resumed {
				t.Errorf("the start asked again wrote %v; want none, and resumed %v", line, tc.resumed)
			}
		})
	}
}
