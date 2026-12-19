package config

import (
	"errors"
	"fmt"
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
