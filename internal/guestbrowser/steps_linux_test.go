package guestbrowser

import (
	"errors"
	"log/slog"
	"reflect"
	"testing"
)

// THE ENGINE ANSWERS THE STEPS OF ITS RUNNING LAUNCH ALONE, and this kernel's own counters are the
// ones it reads.
func TestTheEngineAnswersItsRunningLaunchsSteps(t *testing.T) {
	t.Parallel()

	e := NewEngine(Config{Log: slog.New(slog.DiscardHandler)})

	if _, err := e.Steps(testLaunch); !errors.Is(err, ErrNotRunning) {
		t.Errorf("an engine running nothing answered %v; want ErrNotRunning", err)
	}

	e.cur = &browser{launch: testLaunch, steps: someSteps()}

	if got, err := e.Steps(testLaunch); err != nil || !reflect.DeepEqual(got, someSteps()) {
		t.Errorf("the running launch's steps are %+v, %v", got, err)
	}

	if _, err := e.Steps("f" + testLaunch[1:]); !errors.Is(err, ErrNotRunning) {
		t.Errorf("another launch answered %v; want ErrNotRunning", err)
	}

	if faults, read, ok := readVMStat(vmstatPath); !ok || faults <= 0 || read <= 0 {
		t.Errorf("this kernel's counters read %d, %d, %v", faults, read, ok)
	}
}
