package launchd

import (
	"context"
	"fmt"
	"strconv"
)

// LastStart names a service's newest start, for EndedWith: launchd's count of its runs, or
// nothing where the service is not loaded.
func (c *Converger) LastStart(ctx context.Context, label string) (string, error) {
	job, loaded, err := c.job(ctx, label)
	if err != nil || !loaded {
		return "", err
	}

	return strconv.Itoa(job.Runs), nil
}

// EndedWith reports whether a run of the service from after LastStart exited by itself with
// status, and none runs now.
//
// ONLY FOR A SERVICE THAT WAS NOT LOADED BEFORE, whose every run is this load's. launchd
// goes on showing a run's status once the next one runs, so a status is read only while
// nothing runs, and a run a signal ended has none. Loading a service again starts its runs
// at 1 and forgets its last status. MEASURED on macOS 27.2, 2026-12-29.
//
// NOTHING RUNS where launchd names a state between runs and no pid: a reply without a pid
// alone may be one launchd declined to answer.
func (c *Converger) EndedWith(ctx context.Context, label, after string, status int) (bool, error) {
	if after != "" {
		return false, fmt.Errorf("launchd: %s was loaded already, so what it last exited with may be "+
			"an earlier start's", label)
	}

	ctx, cancel := context.WithTimeout(ctx, c.startWindow)
	defer cancel()

	for {
		job, loaded, err := c.job(ctx, label)
		if err != nil {
			return false, err
		}

		if !loaded {
			return false, nil
		}

		if !job.PIDKnown && (job.State == "spawn scheduled" || job.State == "not running") {
			return job.RunsKnown && job.Runs > 0 && job.LastExitKnown && job.LastExit == status, nil
		}

		if !c.sleep(ctx, startPoll) {
			return false, nil
		}
	}
}
