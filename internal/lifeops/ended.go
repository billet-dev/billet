package lifeops

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

const (
	// endedPolls and endedEvery bound the wait for a service that is being started again:
	// systemd forgets the last status for as long as a new process runs.
	endedPolls = 50
	endedEvery = 200 * time.Millisecond
)

// LastStart names a unit's newest start, for EndedWith: when its main process was started,
// or "0" where systemd remembers none.
func (c *Converger) LastStart(ctx context.Context, unit string) (string, error) {
	end, err := c.lastEnd(ctx, unit)

	return end.started, err
}

// EndedWith reports whether a main process of the unit started after the one LastStart
// named exited by itself with status, and none runs now. A process that a signal ended, a
// step before the main process that failed and a start systemd never made are each no.
//
// MEASURED under systemd 255 (255.4-1ubuntu8.19) on 2026-12-29 with a Type=notify unit under
// Restart=on-failure: after an exit ExecMainCode is 1 and ExecMainStatus the status, until
// the next process starts and both read 0; a killed one has code 2; a failed assertion or
// ExecStartPre leaves the start at 0.
func (c *Converger) EndedWith(ctx context.Context, unit, after string, status int) (bool, error) {
	before, err := strconv.ParseUint(after, 10, 64)
	if err != nil {
		return false, fmt.Errorf("the start of %s to look past is unreadable: %w", unit, err)
	}

	for range endedPolls {
		end, err := c.lastEnd(ctx, unit)
		if err != nil {
			return false, err
		}

		if end.pid == "0" {
			started, err := strconv.ParseUint(end.started, 10, 64)
			if err != nil {
				return false, fmt.Errorf("systemd's start of %s is unreadable: %w", unit, err)
			}

			return started > before && end.code == "1" && end.status == strconv.Itoa(status), nil
		}

		if err := ctx.Err(); err != nil {
			return false, err
		}

		c.stabilityWait(endedEvery)
	}

	return false, nil
}

// mainEnd is systemd's record of a unit's main process.
type mainEnd struct{ pid, started, code, status string }

func (c *Converger) lastEnd(ctx context.Context, unit string) (mainEnd, error) {
	names := []string{"MainPID", "ExecMainStartTimestampMonotonic", "ExecMainCode", "ExecMainStatus"}

	props, err := c.inspector.properties(ctx, unit, names...)
	if err != nil {
		return mainEnd{}, fmt.Errorf("ask systemd how %s ended: %w", unit, err)
	}

	for _, name := range names {
		if first(props, name) == "" {
			return mainEnd{}, fmt.Errorf("systemd's answer for %s carried no %s, so billet cannot "+
				"tell how it ended", unit, name)
		}
	}

	return mainEnd{
		pid: first(props, names[0]), started: first(props, names[1]),
		code: first(props, names[2]), status: first(props, names[3]),
	}, nil
}
