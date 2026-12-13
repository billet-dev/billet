package guestbrowser

import (
	"errors"
	"slices"
	"testing"
)

// A RECORD IS ASKED OF THE RUNNING LAUNCH AND ANSWERED AS THE ENGINE KEPT IT (#1587): a
// launch not the engine's is not running, one recording none says so, an engine older than
// the request is too old, and a record past its own bounds is not read.
func TestARecordIsAskedOfTheRunningLaunch(t *testing.T) {
	t.Parallel()

	want := RecordedHosts{Hosts: []RecordedHost{{Host: "a.example.com", Requests: 2, Answered: true},
		{Host: "b.example.com", Requests: 1}}, NotHostnames: 3}

	got, err := HostsOn(t.Context(), answering(t, &fakeBrowsers{recorded: want}), testLaunch)
	if err != nil || !slices.Equal(got.Hosts, want.Hosts) || got.NotHostnames != 3 {
		t.Fatalf("HostsOn = %+v, %v; want %+v", got, err, want)
	}

	if _, err := HostsOn(t.Context(), answering(t, &fakeBrowsers{}), "fedcba9876543210fedcba9876543210"); !errors.Is(
		err, ErrNotRunning) {
		t.Errorf("another launch's record answered %v; want ErrNotRunning", err)
	}

	if _, err := HostsOn(t.Context(), answering(t, &fakeBrowsers{hostsErr: ErrNotRecording}), testLaunch); !errors.Is(
		err, ErrNotRecording) {
		t.Errorf("a launch recording none answered %v; want ErrNotRecording", err)
	}

	if _, err := HostsOn(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n"), testLaunch); !errors.Is(
		err, ErrEngineTooOld) {
		t.Errorf("an engine that cannot read the request answered %v; want ErrEngineTooOld", err)
	}

	for name, line := range map[string]string{
		"unsorted":       `{"ok":true,"state":"running","launch":"` + testLaunch + `","recorded":{"hosts":[{"host":"b.example.com","requests":1},{"host":"a.example.com","requests":1}]}}`,
		"an address":     `{"ok":true,"state":"running","launch":"` + testLaunch + `","recorded":{"hosts":[{"host":"10.0.0.1","requests":1}]}}`,
		"no requests":    `{"ok":true,"state":"running","launch":"` + testLaunch + `","recorded":{"hosts":[{"host":"a.example.com","requests":0}]}}`,
		"a path":         `{"ok":true,"state":"running","launch":"` + testLaunch + `","recorded":{"hosts":[{"host":"a.example.com/x","requests":1}]}}`,
		"another launch": `{"ok":true,"state":"running","launch":"fedcba9876543210fedcba9876543210","recorded":{"hosts":[]}}`,
	} {
		if _, err := HostsOn(t.Context(), replyFrom(t, line+"\n"), testLaunch); !errors.Is(err, ErrUnknown) {
			t.Errorf("%s: answered %v; want ErrUnknown", name, err)
		}
	}
}

// A RECORDING START SAYS SO, AND AN ENGINE THAT CANNOT RECORD IS TOO OLD, never a start that
// records nothing in silence: the node starts again without it.
func TestARecordingStartSaysSo(t *testing.T) {
	t.Parallel()

	f := &fakeBrowsers{}
	if _, err := StartHeld(t.Context(), answering(t, f), validIdentity(), false, nil, true, nil, 0); err != nil {
		t.Fatalf("a recording start: %v", err)
	}

	f.mu.Lock()
	records := slices.Clone(f.records)
	f.mu.Unlock()

	if !slices.Equal(records, []bool{true}) {
		t.Fatalf("the engine was asked to record %v; want one recording start", records)
	}

	if _, err := StartHeld(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n"), validIdentity(),
		false, nil, true, nil, 0); !errors.Is(err, ErrEngineTooOld) {
		t.Errorf("an engine that cannot record answered %v; want ErrEngineTooOld", err)
	}
}
