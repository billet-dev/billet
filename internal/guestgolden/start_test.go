package guestgolden

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/goldenspec"
)

// startDocker is dockerd as a workspace's start sees it: the services it was asked to bring
// up, and what it holds once they are, or an up that fails. With lookFor set, it answers that
// many looks and then cancels the start's context with the next one, which reads nothing:
// a start's bound passed after a known number of looks, whatever the clock or the load.
type startDocker struct {
	mu         sync.Mutex
	up         [][]string
	upErr      error
	containers func() []Container
	lookFor    int
	cancel     context.CancelFunc
	looks      int
}

func (d *startDocker) UpServices(_ context.Context, services []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.up = append(d.up, slices.Clone(services))

	return d.upErr
}

func (d *startDocker) Containers(context.Context) ([]Container, error) {
	d.mu.Lock()
	d.looks++
	past := d.lookFor > 0 && d.looks > d.lookFor
	d.mu.Unlock()

	if past {
		d.cancel()

		return nil, context.Canceled
	}

	return d.containers(), nil
}

// aStartedStack is the stack declaration's containers as a workspace holds them once its
// checkout services are up: db warm and healthy, migrate exited as given and api running,
// its http check answered by the probe.
func aStartedStack(migrateExit int) func() []Container {
	return func() []Container {
		return []Container{
			{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy"},
			{ID: id(2), Project: "app", Service: "migrate", State: "exited", ExitCode: migrateExit},
			{ID: id(3), Project: "app", Service: "api", State: "running"},
		}
	}
}

func startSteps(d *startDocker, probe bool, written *[]StackStatus) StartSteps {
	return StartSteps{
		Docker: func(goldenspec.Compose, string) StartDocker { return d },
		Run: func(context.Context, []string, string, bool) (StartUnit, error) {
			return nil, errors.New("no start.argv was declared")
		},
		Probe: func(context.Context, goldenspec.Health) bool { return probe },
		Write: func(s StackStatus) error { *written = append(*written, s); return nil },
		Poll:  time.Millisecond,
	}
}

// A WORKSPACE'S STACK IS STARTED FROM THE GOLDEN'S DECLARATION AND SAID, NEVER RETRIED (#518):
// its checkout services alone, none they depend on; healthy once every declared service is,
// as the declaration judges it; failed, unhealthy or timed out otherwise, naming each
// service's state, written once whatever became of it.
func TestAWorkspacesStackIsStartedAndSaid(t *testing.T) {
	t.Parallel()

	spec := aStackSpec(t)

	var written []StackStatus

	d := &startDocker{containers: aStartedStack(0)}

	got := Start(t.Context(), spec, theCheckout, startSteps(d, true, &written))
	if got.State != StackHealthy || got.Services["api"] != StackHealthy || got.Services["db"] != StackHealthy ||
		got.Services["migrate"] != StackHealthy {
		t.Errorf("a stack that came up: %+v, want healthy, every service", got)
	}

	if want := [][]string{{"api", "migrate"}}; !slices.EqualFunc(d.up, want, slices.Equal[[]string]) {
		t.Errorf("the start brought up %q, want the checkout services alone", d.up)
	}

	// STARTING FIRST, THEN ITS END ONCE: a reader tells a start under way from one that never began.
	if len(written) != 2 || written[0].State != StackStarting || written[1].State != StackHealthy {
		t.Errorf("the start wrote %+v, want starting, then its status once", written)
	}

	// EACH CASE'S END IS DECIDED BY ITS LOOKS, NEVER THE CLOCK: a bound no case reaches, and a
	// stack never healthy ended after its first look by the fake, as its bound would, so a
	// loaded runner's slow look is never taken for the bound passing before it (#1517's 50 ms
	// did, 2026-12-06).
	for name, c := range map[string]struct {
		docker *startDocker
		probe  bool
		state  string
		names  map[string]string
	}{
		"an up that fails": {&startDocker{upErr: errors.New("compose failed"), containers: aStartedStack(0)},
			true, StackFailed, map[string]string{"db": StackHealthy}},
		"a one-shot that failed": {&startDocker{containers: aStartedStack(1)}, true, StackUnhealthy,
			map[string]string{"migrate": StackUnhealthy, "db": StackHealthy}},
		"an api never healthy": {&startDocker{containers: aStartedStack(0), lookFor: 1}, false, StackTimedOut,
			map[string]string{"api": StackStarting, "db": StackHealthy}},
	} {
		var written []StackStatus

		spec := aStackSpec(t)
		spec.Start.Timeout = time.Hour

		ctx, cancel := context.WithCancel(t.Context())
		c.docker.cancel = cancel

		got := Start(ctx, spec, theCheckout, startSteps(c.docker, c.probe, &written))

		cancel()
		if got.State != c.state || len(written) != 2 || written[0].State != StackStarting || written[1].State != c.state {
			t.Errorf("%s: %+v written as %+v, want starting, then %s once", name, got, written, c.state)
		}

		for service, state := range c.names {
			if got.Services[service] != state {
				t.Errorf("%s: %s is %q, want %q", name, service, got.Services[service], state)
			}
		}
	}

	// A CONTAINER OF THE PROJECT NO SERVICE DECLARES is named.
	stray := &startDocker{containers: func() []Container {
		return append(aStartedStack(0)(), Container{ID: id(4), Project: "app", Service: "debug",
			State: "running"})
	}}

	if got := Start(t.Context(), spec, theCheckout, startSteps(stray, true, &written)); !slices.Equal(got.Undeclared,
		[]string{"debug"}) {
		t.Errorf("a stray container: %+v, want it named undeclared", got)
	}
}

// THE GOLDEN'S DECLARATION IS RECORDED ROOT'S ALONE AND READ BACK WHOLE.
func TestAGoldensDeclarationIsRecordedAndReadBack(t *testing.T) {
	t.Parallel()

	spec := aStackSpec(t)
	path := t.TempDir() + "/lib/golden-application.json"

	if err := WriteSpec(path, spec); err != nil {
		t.Fatal(err)
	}

	got, err := ReadSpec(path)

	switch {
	case errors.Is(err, nil) && got.Compose.Project != spec.Compose.Project:
		t.Errorf("read back %+v, want the declaration recorded", got)
	case err != nil && !isRootOnlyRefusal(err):
		t.Errorf("ReadSpec: %v", err)
	}
}

// isRootOnlyRefusal is ReadSpec's refusal of a file root did not write, which a test not
// running as root makes.
func isRootOnlyRefusal(err error) bool {
	return err != nil && err.Error() == "guestgolden: the golden's declaration is not a file root alone may write"
}
