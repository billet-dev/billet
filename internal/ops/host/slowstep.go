package host

import (
	"fmt"
	"io"
	"time"
)

const (
	// slowStepAfter is how long a step may take before `billet check` says what it
	// is waiting for (#2515), and slowStepEvery how often it says so again.
	slowStepAfter = 3 * time.Second
	slowStepEvery = 30 * time.Second
)

// whileSlow runs step, and says on w what it is doing once it has taken
// slowStepAfter: a check that says nothing for a minute reads as one that hung.
//
// ON STANDARD ERROR, whose reader is the person waiting; the report on standard
// output is the same whatever a step took. step must write nothing to w.
func whileSlow(w io.Writer, what string, step func() error) error {
	finished, told := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(told)

		began := time.Now()
		timer := time.NewTimer(slowStepAfter)
		defer timer.Stop()

		for {
			select {
			case <-finished:
				return
			case <-timer.C:
				fmt.Fprintf(w, "%s, %s so far\n", what, time.Since(began).Round(time.Second))
				timer.Reset(slowStepEvery)
			}
		}
	}()

	// JOINED HOWEVER step ENDS, so nothing writes to w after this returns.
	defer func() {
		close(finished)
		<-told
	}()

	return step()
}
