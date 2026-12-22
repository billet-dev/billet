package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"time"
)

// IdleStopConfig is `server.idle_stop` (#2256): a browser deployment for development or beta
// that stops its own host once nothing has happened for a while, and is woken again for its
// next due work or by its waker. Off unless named, and refused for any shape whose node, ledger
// or work might not be on this host alone.
type IdleStopConfig struct {
	// After is how long nothing must have happened (no request, no session, no build) before
	// the host stops. At least 5m, at most 24h.
	After string `yaml:"after"`
	// Wake is the schedule that starts the host again. Without it the controller judges its
	// deployment idle and says so, and stops nothing.
	Wake *IdleStopWakeConfig `yaml:"wake,omitempty"`
}

// IdleStopWakeConfig is `server.idle_stop.wake`: the EventBridge Scheduler one-time schedule an
// idle stop writes before it stops its host, which starts the host again for its next due work.
// The host's own role may stop that one instance and write schedules under Prefix alone, and
// pass Role (#2256).
type IdleStopWakeConfig struct {
	// Role is the IAM role Scheduler assumes to start the instance, by its ARN.
	Role string `yaml:"role"`
	// Group is the schedule group its schedules are written in, Scheduler's default group when
	// empty.
	Group string `yaml:"group,omitempty"`
	// Prefix begins every schedule's name it writes, and names no other's.
	Prefix string `yaml:"prefix"`
	// DeadLetter is the SQS queue, by its ARN, a wake whose start keeps failing lands in, or "".
	DeadLetter string `yaml:"dead_letter,omitempty"`
}

// IdleWakeSuffixLen is how many characters an idle stop appends to the prefix to name one
// schedule: "-" and the stop's time in 20 digits of nanoseconds.
const IdleWakeSuffixLen = 21

// The shapes EventBridge Scheduler holds a wake's names to (its model, read 2026-12-19): a
// schedule's name is at most 64 of these characters, IdleWakeSuffixLen of them a stop's own.
var (
	idleWakeRoleRe   = regexp.MustCompile(`^arn:aws[a-z-]*:iam::\d{12}:role/[\w+=,.@/-]+$`)
	idleWakeNameRe   = regexp.MustCompile(`^[0-9a-zA-Z_.-]{1,64}$`)
	idleWakePrefixRe = regexp.MustCompile(`^[0-9a-zA-Z_.-]{1,43}$`)
	idleWakeQueueRe  = regexp.MustCompile(`^arn:aws[a-z-]*:sqs:[a-z0-9-]+:[0-9]{12}:[A-Za-z0-9_-]{1,80}$`)
)

// validate names each field of the wake that EventBridge Scheduler would refuse.
func (w *IdleStopWakeConfig) validate() []error {
	var errs []error

	if !idleWakeRoleRe.MatchString(w.Role) {
		errs = append(errs, fmt.Errorf("server.idle_stop.wake.role %q is not an IAM role's ARN", w.Role))
	}

	if w.Group != "" && !idleWakeNameRe.MatchString(w.Group) {
		errs = append(errs, fmt.Errorf("server.idle_stop.wake.group %q is not a schedule group's name", w.Group))
	}

	if !idleWakePrefixRe.MatchString(w.Prefix) {
		errs = append(errs, fmt.Errorf("server.idle_stop.wake.prefix %q is not 1 to 43 of a-z, A-Z, 0-9, '_', '.' "+
			"and '-', which every schedule's name it writes begins with", w.Prefix))
	}

	if w.DeadLetter != "" && !idleWakeQueueRe.MatchString(w.DeadLetter) {
		errs = append(errs, fmt.Errorf("server.idle_stop.wake.dead_letter %q is not an SQS queue's ARN", w.DeadLetter))
	}

	return errs
}

// The bounds on idle_stop.after.
const (
	minIdleStopAfter = 5 * time.Minute
	maxIdleStopAfter = 24 * time.Hour
)

// AfterDuration parses After.
func (c *IdleStopConfig) AfterDuration() (time.Duration, error) {
	if c == nil || c.After == "" {
		return 0, errors.New("server.idle_stop.after is required: how long the deployment is idle before " +
			"its host stops, from 5m to 24h")
	}

	d, err := time.ParseDuration(c.After)
	if err != nil || d < minIdleStopAfter || d > maxIdleStopAfter {
		return 0, fmt.Errorf("server.idle_stop.after %q is not a duration from %s to %s", c.After,
			minIdleStopAfter, maxIdleStopAfter)
	}

	return d, nil
}

// PackagedServerDir is the packaged server's identity directory, the one an idle stop is taken from:
// the converge guard reads no configuration, so it reads the packaged server's record alone (#2329).
const PackagedServerDir = "/var/lib/billet/server"

// IdleWakeStoreRefusals says why what a host that stops idle leaves behind could stay on it,
// nothing when everything is off it in AWS: config validation and the control plane's assembly
// both ask it.
//
// A HOST THAT STOPS IS BACKED UP OFF ITSELF FIRST (#2256 part D), or it does not stop, AND OFF IT
// IN AWS: an endpoint of its own may be a store on the very host that stops. What the archive does
// not carry is off the host too: a browser context's sealed versions are kept beside the ledger,
// never in it.
func (c *Config) IdleWakeStoreRefusals() []error {
	var errs []error

	switch {
	case c.Backup == nil || c.Backup.S3 == nil:
		errs = append(errs, errors.New("server.idle_stop.wake needs backup.s3: an idle stop backs the deployment "+
			"up off its host before the host stops, and stops nothing it could not"))
	case c.Backup.S3.Endpoint != "":
		errs = append(errs, errors.New("server.idle_stop.wake needs backup.s3 in AWS, without an endpoint, which "+
			"could be a store on the very host it stops"))
	}

	if c.Server != nil && c.Server.Browsers != nil && c.Server.Browsers.Contexts != nil {
		switch store := c.Server.Browsers.Contexts.Store; {
		case store.Directory != "":
			errs = append(errs, errors.New("server.idle_stop.wake keeps browser contexts in a directory on the host "+
				"it stops (server.browsers.contexts.store.directory), which its backup does not carry"))
		case store.S3 != nil && store.S3.Endpoint != "":
			errs = append(errs, errors.New("server.idle_stop.wake keeps browser contexts at an endpoint of its own "+
				"(server.browsers.contexts.store.s3.endpoint), which could be on the very host it stops"))
		}
	}

	return errs
}

// validateIdleStop holds server.idle_stop to the one shape it is for: a browser deployment
// whose control plane and node are this one host, so a stop ends only what the plane has
// proved idle. Each refusal names what makes the node or the work possibly elsewhere.
func (c *Config) validateIdleStop() []error {
	if c.Server == nil || c.Server.IdleStop == nil {
		return nil
	}

	var errs []error

	if _, err := c.Server.IdleStop.AfterDuration(); err != nil {
		errs = append(errs, err)
	}

	if c.Server.IdleStop.Wake != nil {
		errs = append(errs, c.Server.IdleStop.Wake.validate()...)

		errs = append(errs, c.IdleWakeStoreRefusals()...)

		if filepath.Clean(c.Server.IdentityDir) != PackagedServerDir {
			errs = append(errs, fmt.Errorf("server.idle_stop.wake needs the identity directory to be %s, the "+
				"packaged server's, whose record of an idle stop is the one the converge guard reads", PackagedServerDir))
		}
	}

	for _, refusal := range []struct {
		bad  bool
		what string
	}{
		{c.Server.RunsJobs(), "runs jobs (set server.jobs: false): a job's runner is not the plane's to stop under"},
		{!c.ServesNoGitHub(), "serves GitHub (a github section or targets), whose sign-ins and token revocations " +
			"the edge holds in memory, which a stop would end mid-way"},
		{!literalLoopback(c.Server.Listen), "listens for nodes on " + c.Server.Listen +
			", not a literal loopback address, so its node may be another host the stop would not stop with it"},
		{c.Server.LedgerBackend() != StateSQLite, "keeps its ledger on " + string(c.Server.LedgerBackend()) +
			", which another controller may share"},
		{c.Server.Workspaces != nil, "runs workspaces (server.workspaces), which an idle stop does not know"},
		{c.Server.Pool != nil, "rents a pool of hosts (server.pool), which an idle stop would strand"},
		{c.Server.Browsers == nil, "runs no browser sessions (server.browsers): it is for a browser deployment"},
		{c.Server.Edge == nil, "serves no edge (server.edge), whose requests are what tell it the deployment is " +
			"in use, and which its waker's clients reach it by"},
		{c.Server.TLSRouter != nil, "sits behind a TLS router (server.tls_router), through which a node on " +
			"another host reaches its loopback listen"},
		{c.Node == nil || c.Node.Provider != ProviderLambdaMicroVM, "names no lambda-microvm node in this file, " +
			"so the host it stops is not the browser deployment's node"},
		{c.Node != nil && c.Node.LambdaMicroVM != nil && c.Node.LambdaMicroVM.Gateway.Control != nil,
			"reaches its gateway on another host (node.lambda_microvm.gateway.control), which a stop of this host " +
				"would leave holding sessions' registrations its node no longer knows"},
		{c.Release == nil || c.Release.Automatic == nil || *c.Release.Automatic, "upgrades itself (release.automatic is not false), " +
			"whose maintenance window a stopped host would sleep through"},
	} {
		if refusal.bad {
			errs = append(errs, errors.New("server.idle_stop is for a browser deployment whose control plane "+
				"and node are one host, and this control plane "+refusal.what))
		}
	}

	return errs
}
