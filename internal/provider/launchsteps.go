package provider

import "time"

// LaunchStep is one step of a launch and how long it took. Its name is the backend's own word, in
// lower case and underscores, never anything a guest said.
type LaunchStep struct {
	Name string
	Took time.Duration
}

// StepTimer measures a launch's steps, each from the end of the one before it.
type StepTimer struct {
	at    time.Time
	steps []LaunchStep
}

// NewStepTimer begins measuring here.
func NewStepTimer() *StepTimer { return &StepTimer{at: time.Now()} }

// Mark ends the step name here, and begins the next.
func (t *StepTimer) Mark(name string) {
	now := time.Now()
	t.steps = append(t.steps, LaunchStep{Name: name, Took: now.Sub(t.at)})
	t.at = now
}

// Steps are the steps measured, in their order.
func (t *StepTimer) Steps() []LaunchStep { return t.steps }
