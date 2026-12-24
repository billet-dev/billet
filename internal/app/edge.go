package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/netutil"
	"golang.org/x/sync/singleflight"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/edge"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/jobrecord"
	"github.com/billet-dev/billet/internal/mcp"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/oidc"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/version"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// The edge's server bounds. A browser's or a program's request is small, and an
// edge reachable from the internet holds no connection a silent client chose to
// keep open.
const (
	edgeReadHeaderTimeout = 10 * time.Second
	edgeReadTimeout       = 30 * time.Second
	edgeWriteTimeout      = 60 * time.Second
	edgeIdleTimeout       = 120 * time.Second
	edgeMaxHeaderBytes    = 64 << 10
	edgeMaxConnections    = 1024
	edgeShutdown          = 10 * time.Second
	// edgeTerminalsClose bounds the wait for terminals to close once the edge stops: a
	// close's own five seconds, and as long again for the guest's stream to end.
	edgeTerminalsClose = 10 * time.Second
	maxEdgeSecretBytes = 4096
)

// ServingEdge is the edge a controller serves: its address, or none when the
// configuration names no edge or it could not be served.
type ServingEdge struct {
	addr net.Addr
	// activity is the edge's requests served, which the idle stop reads (#2256), while serving
	// is open.
	activity edgeActivity
	serving  <-chan struct{}
	// guard is what holds its terminals' opens to their installations' allowances (#2102).
	guard *allowanceGuard
}

// Addr is where the edge listens, nil when it does not.
func (e *ServingEdge) Addr() net.Addr { return e.addr }

// ServeEdge serves the edge (ADR-035) when server.edge names one: sign-in and the
// API, on a listener of its own, with the loops that end revoked sessions'
// requests and forget old sessions. Only the controller serves it, because a
// session is a ledger write the claim's fence holds.
//
// AN EDGE THAT CANNOT BE SERVED DOES NOT STOP THE CONTROL PLANE, as an alert
// destination whose address cannot be read does not: scheduling matters more than
// sign-in. Its address in use, its certificate or a secret unreadable is logged at
// Error, and nothing listens; `billet check` reports the same before a start.
//
// A WORKSPACE'S PREVIEWS are served on the edge's listener when server.edge.previews
// names their domain, reached through the wire's relay channels (ADR-040).
func (c *Controller) ServeEdge(ctx context.Context, wire *ServingWire) (*ServingEdge, error) {
	if !c.held() {
		return nil, errors.New("app: the edge is served only by the controller")
	}

	cp := c.cp

	// THE RETENTION OF THE EDGE'S ROWS IS THE CONTROLLER'S, before whether an edge
	// is served is asked (#1122): rows an edge wrote, and keys revoked since, are
	// forgotten on schedule even after server.edge is taken away.
	c.loops.Background("edge retention", func(ctx context.Context) {
		retainEdgeRows(ctx, cp.allocator, time.Now, cp.cfg.AuditRetention(), slog.Default())
	})

	if cp.cfg.Server.Edge == nil {
		return &ServingEdge{}, nil
	}

	var plane *nodeplane.Plane
	if wire != nil {
		plane = wire.Plane()
	}

	// NO COUNTER WITHOUT AN ENDPOINT: the edge reads nothing to count with no one to
	// count to. The warning is the edge's either way.
	var observer edge.PreviewObserver
	if cp.cfg.Server.Metrics != nil {
		observer = cp.previewObserver
	}

	var book *attachSessions
	if wire != nil {
		book = wire.book
	}

	served, err := serveEdge(ctx, cp.cfg, cp.allocator, plane, cp.steering, os.Getenv, slog.Default(),
		c.loops.Background, observer, edgeTerminals{targets: cp.targets, book: book}, c.homes,
		cp.dev)
	if err != nil {
		slog.Error("the edge is not served: sign-in and the API are unavailable until it is fixed and the "+
			"control plane restarted", "error", err)

		return &ServingEdge{}, nil
	}

	// WHAT ITS TERMINALS HOLD IS SERVED once the edge listens (#2102), and what it serves is
	// counted for the idle stop (#2256).
	cp.workspacesGuard.store(served.guard)

	if served.activity != nil {
		cp.edgeActivity.store(served.activity, served.serving)
	}

	return served, nil
}

// edgeTerminals is what a job's terminal from a browser is reached through (#533): the
// targets whose Apps read a run's record, and the book every terminal in a job's VM counts in,
// nil where no node wire is served.
type edgeTerminals struct {
	targets []server.Target
	book    *attachSessions
}

// edgeForApplicationsAlone says cfg's edge serves applications' keys alone (ADR-065): its
// configuration names applications' keys, no GitHub target and nothing a person signs in with,
// neither the sign-in App nor an issuer. Read from the configuration alone, never from a GitHub that
// did not answer. One naming no applications is no edge for them, and edge.New refuses it as one
// with nothing to sign anybody in with.
func edgeForApplicationsAlone(cfg *config.Config) bool {
	if cfg.Server == nil || cfg.Server.Edge == nil {
		return false
	}

	e := cfg.Server.Edge

	return e.Applications != nil && cfg.ServesNoGitHub() && e.GitHub == nil && len(e.OIDC) == 0
}

// serveEdge builds the edge from cfg over the allocator, binds it, and runs it
// and its loops through background until their context ends.
func serveEdge(ctx context.Context, cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane,
	steering Steering, getenv func(string) string, log *slog.Logger, background func(string, func(context.Context)),
	observer edge.PreviewObserver, terminals edgeTerminals, homes *controllerHomes,
	applicationsOnly bool,
) (*ServingEdge, error) {
	e := cfg.Server.Edge
	bound := steering.EdgeListener

	// A JOB'S TERMINAL FROM A BROWSER WHERE A TIER OFFERS ONE (#533): decided by an authority
	// of the edge's own, the SSH gateway's whether or not its listener serves, whose reads end
	// and are joined once the edge has stopped.
	authorityStop := make(chan struct{})
	authority := newJobTerminals(authorityStop, cfg, a, terminals.targets)

	var decides api.JobTerminals
	if authority != nil {
		decides = jobTerminals{authority: authority}
	}

	opts, served, workspaces, err := edgeOptions(cfg, a, plane, steering, getenv, log, decides)
	if err != nil {
		return nil, err
	}

	// WHERE AN OWNER'S HOME IS, read through the controller's own client (#2292), set before anything is served; NO
	// RESOLVER WHERE THE DEPLOYMENT KEEPS NO HOMES, which the edge answers as not offered.
	if cfg.HomesBackend() != "" {
		if workspaces.homeTarget, err = ownerHomeTarget(cfg, func() (cephFSHomeReader, error) {
			return homes.client()
		}); err != nil {
			return nil, err
		}
	}

	// A DEVELOPER'S EDGE IS APPLICATIONS' ALONE (#1031), AND SO IS A DEPLOYMENT'S THAT SERVES NO
	// GITHUB AND SIGNS NOBODY IN (ADR-065): no person signs in to it.
	opts.ApplicationsOnly = applicationsOnly || edgeForApplicationsAlone(cfg)

	// EACH ISSUER'S GRANT RESOLVED TO GITHUB'S IDS (#519), now and every few minutes, read by the
	// edge without waiting on GitHub.
	grants := newIssuerGrants(terminals.targets, log)
	configured := map[string]webauth.Scope{}
	for _, iss := range opts.Issuers {
		configured[iss.Route] = iss.Grant
	}
	opts.IssuerGrant = grants.Of

	// A WORKSPACE IS REACHED ONLY OVER ITS NODE'S RELAY CHANNEL, and what reaches it is
	// bound to the compute it runs on by one binding loop: a terminal always, wherever
	// the node wire is served, and previews where they are configured.
	var bindings *edgePreviews
	// pushRead is the agent reader web push's notifier reads through, nil where no node wire is served.
	var pushRead func(context.Context, workspace.Workspace) api.AgentState
	// AN OPEN IS HELD BACK WHILE ITS INSTALLATION'S ALLOWANCE IS NEEDED for the rechecks of the
	// terminals open on it (#2102), by the record every workspaces client of this process feeds.
	attach := (&edgeAttach{ops: served.Workspaces(), prover: workspaces.req, computes: a, base: ctx,
		owners: newOwnerProofs(time.Now), recheck: e.Recheck()}).guardedBy(cfg, workspacesAllowances)
	// A TERMINAL'S PREFLIGHT ASKS THE ATTACH'S OWN DECISION, set here, before anything is served.
	workspaces.terminal = attach

	if plane != nil {
		bindings = newEdgePreviews(a, plane, cfg.Server.Workspaces, log)
		// A WORKSPACE SHARED WITH A PERSON IS PREVIEWED ON THE API'S DECISION, the one that
		// answers every other route (#1322).
		bindings.ops = served.Workspaces()
		attach.plane, attach.bindings = plane, bindings
		// WHAT A WORKSPACE'S CHECKOUT HOLDS, read over the same relay (#1039), so a removal
		// without discard is refused or recorded on its guest's word.
		workspaces.checkout = (&checkoutReader{computes: a, plane: plane}).read
		// AND WHAT ITS CODING AGENT IS DOING, over the same relay (#1324), the guest's word; AND ITS
		// OWNER'S START OF IT (#1462), whose accepted start the next read is fresh for.
		agents := newAgentReader(a, plane)
		workspaces.agent = agents.read
		starter := &agentStarter{computes: a, plane: plane, forget: agents.forget}
		workspaces.agentStart, workspaces.agentTask = starter.start, starter.task
		// AND WHAT BECAME OF ITS REPOSITORY'S SETUP, for one from the base golden (#1588).
		workspaces.setup = newSetupReader(a, plane).read
		// AND WHAT BECAME OF ITS APPLICATION'S STACK, for one from an application's golden (#518).
		workspaces.stack = newStackReader(a, plane).read
		// AND WHETHER ITS OWNER'S HOME ANSWERS (#1158).
		workspaces.homeStorage = newHomeStorageReader(a, plane).read

		// AND ITS OWNER'S DEVICES TOLD WHEN ITS AGENT FINISHES OR WAITS (#519), through the same reader,
		// started below once the edge is bound, so nothing is sent by an edge a person cannot reach to sign
		// out or remove a device.
		if workspaces.push != nil {
			pushRead = agents.read
		}
	}

	// ATTACH IS SERVED WHETHER OR NOT A NODE WIRE IS: one that is not answers not offered,
	// once the person is known to own the workspace.
	opts.Attach = attach
	// AND WHAT IT KEEPS OF A PERSON GOES WITH THEIR SESSION (#2099).
	opts.PeopleSignedOut = attach.owners.forget

	// AND A JOB'S, ON THE API'S DECISION, which answers not offered without a node wire once the
	// person is known to be the one its run's triggering user.
	var jobAttach *edgeJobAttach

	if authority != nil {
		jobAttach = &edgeJobAttach{decide: served.JobTerminal, cfg: cfg, jobs: a, book: terminals.book, log: log,
			base: ctx}
		if plane != nil {
			jobAttach.plane = plane
		}

		opts.JobAttach = jobAttach
	}

	cdp := edgeBrowserOptions(&opts, cfg, a, plane, log)

	// THE USES IT COULD NOT RECORD, counted where a counter is attached.
	if o, ok := observer.(edge.AuditObserver); ok && opts.Applications != nil {
		opts.Applications.Observer = o
	}

	if e.Previews != nil {
		if plane == nil {
			return nil, errors.New("server.edge.previews: no node wire is served to reach a workspace through")
		}

		opts.Previews = &edge.PreviewOptions{Domain: e.Previews.Domain, Parse: e.ParsePreviewHost,
			Origin: e.PreviewOrigin, Source: bindings, Observer: observer}
	}

	tlsConfig, err := edgeTLS(e)
	if err != nil {
		return nil, err
	}

	// THE EDGE'S OWN LIFE, which its stopping ends before it waits for its terminals: every
	// grant, binding and terminal derives from it, so each terminal is told the edge is
	// stopping rather than outliving the wait.
	life, stop := context.WithCancel(ctx)
	attach.base = life

	if jobAttach != nil {
		jobAttach.base = life
	}

	if cdp != nil {
		cdp.base = life
	}

	srv, err := edge.New(life, opts)
	if err != nil {
		stop()

		return nil, err
	}

	// STARTED ONCE THE EDGE IS, so a resolution that moves rescopes its standing grants.
	if len(configured) > 0 {
		grants.notify = srv.ReissueIssuer
		background("issuer grants", func(loop context.Context) { grants.run(loop, configured) })
	}

	ln := bound
	if ln == nil {
		var lc net.ListenConfig
		if ln, err = lc.Listen(ctx, "tcp", e.Listen); err != nil {
			stop()

			return nil, fmt.Errorf("server.edge.listen %s: %w", e.Listen, err)
		}
	}

	limited := netutil.LimitListener(ln, edgeMaxConnections)
	if tlsConfig != nil {
		limited = tls.NewListener(limited, tlsConfig)
	}

	httpServer := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: edgeReadHeaderTimeout,
		ReadTimeout: edgeReadTimeout, WriteTimeout: edgeWriteTimeout, IdleTimeout: edgeIdleTimeout,
		MaxHeaderBytes: edgeMaxHeaderBytes, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext: func(net.Listener) context.Context { return life }}

	// serving closes when the edge stops serving, for whatever reason: web push's notifier stops with it.
	serving := make(chan struct{})

	background("edge", func(loop context.Context) {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			<-loop.Done()

			shut, cancel := context.WithTimeout(context.WithoutCancel(loop), edgeShutdown)
			defer cancel()

			if err := httpServer.Shutdown(shut); err != nil {
				log.Warn("the edge did not drain in time; closing what it still serves", "error", err)

				// WHAT IT STILL SERVES, CLOSED, so a request past the drain ends and is counted
				// before the keys' uses' last write, which waits for it within its budget.
				if err := httpServer.Close(); err != nil {
					log.Warn("the edge's connections could not all be closed", "error", err)
				}
			}

			// THE TERMINALS TOO, which a shutdown does not wait for: the edge's life ends, so
			// each is closed with 1001, and they are waited for within a bound of their own,
			// which a slow request's drain above cannot spend.
			stop()

			closing, cancelClosing := context.WithTimeout(context.WithoutCancel(loop), edgeTerminalsClose)
			defer cancelClosing()

			srv.WaitAttaches(closing)

			// THE AUTHORITY'S READS IN FLIGHT, ended and joined.
			close(authorityStop)

			if authority != nil {
				authority.wait()
			}
		}()

		if err := httpServer.Serve(limited); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("the edge stopped serving", "error", err)
		}
		// AT ONCE, before the drain waits for the controller's stop: nothing is pushed by an edge a person
		// cannot reach to sign out.
		close(serving)
		<-stopped

		// THE KEYS' USES LAST, once the edge serves nothing more: the requests its stop
		// drained and the streams it closed are counted in them.
		srv.FinishKeyUses(loop)
	})
	background("edge session watch", srv.Watch)
	background("edge key uses", srv.RecordKeyUses)

	if bindings != nil {
		background("edge workspace bindings", bindings.Run)
	}

	if push := workspaces.push; push != nil && pushRead != nil {
		background("web push", func(loop context.Context) {
			ctx, stop := context.WithCancel(loop)
			defer stop()

			go func() {
				select {
				case <-serving:
					stop()
				case <-ctx.Done():
				}
			}()
			push.Run(ctx, pushRead)
		})
	}

	log.Info("serving the edge", "listen", ln.Addr().String(), "origin", e.Origin(), "tls", tlsConfig != nil)

	edgeServed := &ServingEdge{addr: ln.Addr(), guard: attach.guard}
	edgeServed.activity, edgeServed.serving = srv, serving

	return edgeServed, nil
}

// edgeBrowserOptions gives the edge a browser session's CDP and live view where the API
// serves sessions (#1022): the same session, read again, on its node's relay channel,
// each view paced to the configured budget (#1026). Nil where it serves none.
func edgeBrowserOptions(opts *edge.Options, cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane,
	log *slog.Logger,
) *edgeBrowserCDP {
	if cfg.Server.Edge == nil || cfg.Server.Edge.Applications == nil || cfg.Server.Browsers == nil {
		return nil
	}

	cdp := &edgeBrowserCDP{a: a, every: cdpRecheck, now: a.Now, log: log}
	if plane != nil {
		cdp.plane = plane
	}

	opts.Browsers = cdp
	opts.Views = cdp

	// A SESSION'S EGRESS PROBE, where the operator says the edge sees its peers (#1565).
	if cfg.Server.Browsers.EgressProbe {
		opts.EgressProbes = edgeEgressProbes{a: a}
	}

	opts.ViewBandwidth = int64(cfg.Server.Browsers.EffectiveViewBandwidth())
	opts.EdgeViewBandwidth = int64(cfg.Server.Browsers.EffectiveEdgeViewBandwidth())

	return cdp
}

// edgeOptions is the edge's options from the configuration: the served scope,
// the session store over the ledger, the API over the allocator, the sign-in App
// and the issuers, with every secret read from where the configuration names; and
// the API and the workspaces' request side it built, which attach asks too.
func edgeOptions(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane, steering Steering,
	getenv func(string) string,
	log *slog.Logger,
	terminals api.JobTerminals,
) (edge.Options, *api.API, *edgeWorkspaces, error) {
	e := cfg.Server.Edge
	owners, repos := cfg.ServedScope()
	githubBase := steering.EdgeGitHub

	// A PERSON'S OWN WORKSPACES, through a request side of the edge's own: the edge
	// is served before scheduling, and a request is a ledger write the controller's
	// reconciler carries out (#517).
	workspaces, err := newEdgeWorkspaces(cfg, a, steering.Workspaces)
	if err != nil {
		return edge.Options{}, nil, nil, err
	}

	// AN APPLICATION'S KEYS ONLY WHEN server.edge.applications ASKS FOR THEM (#1025):
	// without it a key is a bearer token nobody vouches for, and the API reads no
	// application.
	var apps api.Applications
	if e.Applications != nil {
		apps = edgeApplications{a: a, now: time.Now}
	}

	// AN APPLICATION'S BROWSER SESSIONS where server.browsers runs them and the edge takes
	// its keys (#1022): a session is an application's, and a person has none.
	var apiOpts []api.Option

	// AN APPLICATION'S EVENTS AND ITS AUDIT wherever the edge takes its keys (#1028,
	// #1029), whether or not browser sessions still run here: what its sessions and
	// contexts were told, and what was done with them, is kept.
	if e.Applications != nil {
		apiOpts = append(apiOpts, api.WithEvents(edgeApplications{a: a, now: time.Now}), api.WithAudit(a))
	}

	if e.Applications != nil && cfg.Server.Browsers != nil {
		browsers, err := newEdgeBrowsers(cfg.Server.Browsers, a, append(keepAliveSlots(cfg), steering.Browsers...))
		if err != nil {
			return edge.Options{}, nil, nil, err
		}

		apiOpts = append(apiOpts, api.WithBrowsers(browsers, e.Origin()))

		// AND ITS BROWSER CONTEXTS where server.browsers.contexts keeps them (#1023), and
		// their keep-alives where those are configured (#1032).
		if cfg.Server.Browsers.Contexts != nil {
			apiOpts = append(apiOpts, api.WithContexts(&edgeContexts{a: a, strict: egressProbeURL(cfg) != ""}))

			if cfg.Server.Browsers.Contexts.KeepAlive != nil {
				apiOpts = append(apiOpts, api.WithKeepAlives(&edgeKeepAlives{requests: browsers.requests}))
			}
		}
	}

	// WEB PUSH TO A PERSON'S DEVICES (#519) where it is turned on: its routes, and its notifier, which
	// serveEdge runs over the agent reader the workspaces' page reads through.
	if push := newPushService(cfg, a); push != nil {
		apiOpts = append(apiOpts, api.WithPush(push))
		workspaces.push = push
	}

	// A PERSON'S OWN SCHEDULES (#1321) where workspaces run and an App can prove an owner.
	if schedules := newEdgeSchedules(cfg, a, workspaces.req); schedules != nil {
		apiOpts = append(apiOpts, api.WithSchedules(schedules))
	}

	// A WORKSPACE'S PREVIEWS' URLS where the edge serves previews (ADR-040), by the very rule
	// the edge serves a preview port by (previewPorts) and in its own spelling of a preview's
	// origin, which its guest is told too. A recorded network that does not read is warned of
	// where a preview is served, not again at every answer a polling client is given.
	if e.Previews != nil {
		configured := cfg.Server.Workspaces
		quiet := slog.New(slog.DiscardHandler)
		apiOpts = append(apiOpts, api.WithPreviews(func(ws workspace.Workspace) []api.PreviewURL {
			var out []api.PreviewURL

			for _, port := range previewPorts(ws, configured, quiet) {
				if u := e.PreviewOrigin(port, ws.ID); u != "" {
					out = append(out, api.PreviewURL{Port: int(port), URL: u})
				}
			}

			return out
		}))
	}

	// JOBS' LOGS WHERE THEY ARE KEPT AND THE NODE WIRE IS SERVED (#534, ADR-031): a log's text
	// is on the node that ran its job, and only the plane can ask it.
	if opt, ok := jobLogsOption(cfg, a, plane); ok {
		apiOpts = append(apiOpts, opt)
	}

	// WORKSPACES' TERMINALS' PREFLIGHT, the edge's attach's decision once serveEdge has built it.
	apiOpts = append(apiOpts, api.WithWorkspaceTerminals(workspaces))

	// JOBS' TERMINALS WHERE A TIER OFFERS ONE (#533), decided by the SSH gateway's authority.
	if terminals != nil {
		apiOpts = append(apiOpts, api.WithJobTerminals(terminals))
	}

	// THE DEPLOYMENT'S ALERT RULES WHERE IT NAMES SOME (#537), read-only: a mute is an operator's.
	if opt, ok := alertsOption(cfg, a); ok {
		apiOpts = append(apiOpts, opt)
	}

	// THE JOBS' RIGHTSIZING (#519 phase 5), by `billet jobs rightsize`'s rule over these tiers.
	apiOpts = append(apiOpts, api.WithRightsize(&edgeRightsize{jobs: a, tiers: cfg.Tiers}))

	// THE FLEET TO THE PEOPLE server.edge.fleet NAMES (#519 phase 5), and to nobody elsewhere.
	if opt, ok := fleetOption(cfg, a); ok {
		apiOpts = append(apiOpts, opt)
	}

	jobs := &edgeJobs{a: a, priors: newPriorsCache(a)}
	// A RUNNING JOB'S USAGE SO FAR WHERE THE NODE WIRE IS SERVED (#1765): only the plane can ask
	// the node measuring it. A nil plane is no reader, never a typed nil one.
	if plane != nil {
		jobs.usage = plane
	}

	served, err := api.New(jobs, workspaces, newEdgeSecrets(cfg, a), apps,
		time.Now, apiOpts...)
	if err != nil {
		return edge.Options{}, nil, nil, err
	}

	opts := edge.Options{
		Origin: e.Origin(), Secure: e.Secure(), Lifetime: e.Lifetime(), Recheck: e.Recheck(),
		Served: webauth.NewScope(owners, repos), Store: edgeSessions{a: a},
		API: served, Schema: api.Schema, Now: time.Now, Log: log,
	}

	// THE AUTHORISATION SERVER AND MCP ONLY WHEN server.edge.tokens ASKS FOR THEM:
	// their anonymous routes never appear on an edge an upgrade reached.
	if t := e.Tokens; t != nil {
		opts.Tokens = &edge.TokenOptions{Store: edgeTokens{a: a}, RefreshLifetime: t.Lifetime(),
			MCP: mcp.Handler(served.Workspaces(), served.Schedules(), version.Version())}
	}

	if e.Applications != nil {
		// EACH KEY'S USE AUDITED (#1029), counted by the edge and written a minute at a time.
		opts.Applications = &edge.ApplicationOptions{Store: edgeApplications{a: a, now: time.Now},
			Uses: edgeApplications{a: a, now: time.Now}}
	}

	if g := e.GitHub; g != nil {
		secret, err := edgeSecret("server.edge.github", g.ClientSecretEnv, g.ClientSecretFile, getenv)
		if err != nil {
			return edge.Options{}, nil, nil, err
		}
		auth := github.NewUserAuth(g.ClientID, github.ClientSecret(secret))
		if githubBase != "" {
			auth = github.NewUserAuthAt(githubBase, githubBase, g.ClientID, github.ClientSecret(secret))
		}
		opts.GitHub = auth
		// THE OWNERS OF THE DEPLOYMENT'S ORGANISATIONS ASKED FOR, only where the fleet is shown them
		// (#519 phase 5d): elsewhere nothing of a person's memberships is read.
		if e.Fleet != nil && e.Fleet.OrgAdmins {
			opts.OrgRoles, opts.FleetViewer = newEdgeOrgRoles(cfg, auth), e.FleetViewer
		}
	}

	for i := range e.OIDC {
		o := &e.OIDC[i]
		where := fmt.Sprintf("server.edge.oidc[%d]", i)

		oc := oidc.Config{Issuer: o.Issuer, Audience: o.Audience, ClientID: o.ClientID, RootCAs: steering.EdgeIssuerRoots}
		if o.RequiredClaim != nil {
			oc.ClaimName, oc.ClaimValue = o.RequiredClaim.Name, o.RequiredClaim.Value
		}
		if o.ClientID != "" {
			secret, err := edgeSecret(where, o.ClientSecretEnv, o.ClientSecretFile, getenv)
			if err != nil {
				return edge.Options{}, nil, nil, err
			}
			oc.Secret = oidc.Secret(secret)
		}

		issuer := edge.Issuer{Route: o.Name, Verifier: oidc.New(oc),
			Grant: webauth.NewScope(o.Grant.Owners, o.Grant.Repositories), LinkGitHub: o.LinkGitHub}
		if a := o.Assertion; a != nil {
			issuer.Assertion = &edge.AssertionSource{Header: a.Header, Cookie: a.Cookie}
		}
		opts.Issuers = append(opts.Issuers, issuer)
	}

	return opts, served, workspaces, nil
}

// edgeSecret is a client secret from the environment variable or the file the
// configuration names. NEITHER IS QUOTED WHEN IT FAILS: a variable's name that
// held the secret itself, which the configuration cannot always tell, would be
// the credential.
func edgeSecret(where, env, file string, getenv func(string) string) (string, error) {
	if env != "" {
		v := strings.TrimSpace(getenv(env))
		if v == "" {
			return "", fmt.Errorf("%s: the environment variable client_secret_env names is empty or unset; "+
				"export it in the service's environment", where)
		}

		return v, nil
	}

	v, err := readCredentialFile(file, maxEdgeSecretBytes)
	if err != nil {
		return "", fmt.Errorf("%s.client_secret_file: %w", where, err)
	}

	v = strings.TrimSpace(v)
	if v == "" {
		return "", fmt.Errorf("%s.client_secret_file %s is empty", where, file)
	}

	return v, nil
}

// edgeTLS is the edge's TLS, nil when it serves none: its own certificate, and a
// preview's wildcard certificate for a name under the preview domain, chosen by SNI.
func edgeTLS(e *config.EdgeConfig) (*tls.Config, error) {
	if e.TLS == nil {
		return nil, nil //nolint:nilnil // no TLS is served, which a proxy in front terminates
	}

	cert, err := loadEdgeCertificate("server.edge.tls", e.TLS)
	if err != nil {
		return nil, err
	}

	if e.Previews == nil || e.Previews.TLS == nil {
		return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, nil
	}

	previewCert, err := loadEdgeCertificate("server.edge.previews.tls", e.Previews.TLS)
	if err != nil {
		return nil, err
	}

	suffix := "." + e.Previews.Domain

	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(hello *tls.ClientHelloInfo,
	) (*tls.Certificate, error) {
		if strings.HasSuffix(strings.ToLower(hello.ServerName), suffix) {
			return &previewCert, nil
		}

		return &cert, nil
	}}, nil
}

// loadEdgeCertificate reads a certificate and key the edge serves, refusing a key file
// readable beyond its owner. where names them in a refusal.
func loadEdgeCertificate(where string, t *config.EdgeTLSConfig) (tls.Certificate, error) {
	key, err := readCredentialFile(t.KeyFile, 1<<20)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s.key_file: %w", where, err)
	}

	certPEM, err := os.ReadFile(t.CertFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s.cert_file: %w", where, err)
	}

	cert, err := tls.X509KeyPair(certPEM, []byte(key))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s: the certificate and key are not a pair this control plane can "+
			"serve", where)
	}

	return cert, nil
}

// edgeSessions is the edge's session store over the ledger.
type edgeSessions struct{ a *alloc.Allocator }

func (s edgeSessions) Create(ctx context.Context, n edge.NewSession) error {
	return tooMany(s.a.CreateEdgeSession(ctx, alloc.NewEdgeSession{ID: n.ID, TokenHash: n.TokenHash, CSRFHash: n.CSRFHash,
		Kind: alloc.EdgeSessionKind(n.Kind), Issuer: n.Issuer, Subject: n.Subject, SubjectID: n.SubjectID,
		DisplayName: n.DisplayName, CreatedAt: n.CreatedAt, ExpiresAt: n.ExpiresAt, ByAssertion: n.ByAssertion}))
}

// tooMany is err with the ledger's bound on a person's sessions in the edge's
// words.
func tooMany(err error) error {
	switch {
	case errors.Is(err, alloc.ErrTooManyEdgeSessions):
		return edge.ErrTooManySessions
	case errors.Is(err, alloc.ErrEdgeSessionExpired):
		return edge.ErrSessionExpired
	}

	return err
}

func (s edgeSessions) Read(ctx context.Context, tokenHash string) (edge.Session, error) {
	r, err := s.a.EdgeSession(ctx, tokenHash)
	switch {
	case errors.Is(err, alloc.ErrEdgeSessionNotFound):
		return edge.Session{}, edge.ErrNoSession
	case err != nil:
		return edge.Session{}, err
	}

	return edge.Session{ID: r.ID, CSRFHash: r.CSRFHash, Kind: webauth.Kind(r.Kind), Issuer: r.Issuer,
		Subject: r.Subject, SubjectID: r.SubjectID, DisplayName: r.DisplayName, CreatedAt: r.CreatedAt,
		ExpiresAt: r.ExpiresAt, EndedAt: r.EndedAt,
		Linked: edge.GitHubLink{ID: r.LinkedID, Login: r.LinkedLogin}, ByAssertion: r.ByAssertion,
		LinkVersion: r.LinkVersion}, nil
}

func (s edgeSessions) CreateLinked(ctx context.Context, n edge.NewSession) (edge.GitHubLink, error) {
	link, found, err := s.a.CreateLinkedEdgeSession(ctx, alloc.NewEdgeSession{ID: n.ID, TokenHash: n.TokenHash,
		CSRFHash: n.CSRFHash, Kind: alloc.EdgeSessionKind(n.Kind), Issuer: n.Issuer, Subject: n.Subject,
		SubjectID: n.SubjectID, DisplayName: n.DisplayName, CreatedAt: n.CreatedAt, ExpiresAt: n.ExpiresAt,
		ByAssertion: n.ByAssertion})
	if err != nil || !found {
		return edge.GitHubLink{}, tooMany(err)
	}

	return edge.GitHubLink{ID: link.GitHubID, Login: link.GitHubLogin}, nil
}

func (s edgeSessions) Link(ctx context.Context, l edge.NewLink) (int64, error) {
	n, err := s.a.LinkGitHub(ctx, alloc.NewGitHubLink{Issuer: l.Issuer, Subject: l.Subject, GitHubID: l.GitHub.ID,
		GitHubLogin: l.GitHub.Login, SessionID: l.SessionID, NotAfter: l.NotAfter})
	switch {
	case errors.Is(err, alloc.ErrGitHubLinkedElsewhere):
		return 0, edge.ErrLinkedElsewhere
	case errors.Is(err, alloc.ErrLinkTooLate):
		return 0, edge.ErrLinkTooLate
	case errors.Is(err, alloc.ErrEdgeSessionNotFound):
		return 0, edge.ErrNoSession
	}

	return n, err
}

func (s edgeSessions) Unlink(ctx context.Context, issuer, subject, sessionID string, notAfter time.Time,
	expect int64,
) (bool, int64, error) {
	removed, ended, err := s.a.UnlinkGitHubFrom(ctx, issuer, subject, sessionID, notAfter, expect)
	switch {
	case errors.Is(err, alloc.ErrGitHubLinkChanged):
		return false, 0, edge.ErrLinkChanged
	case errors.Is(err, alloc.ErrEdgeSessionNotFound):
		return false, 0, edge.ErrNoSession
	case errors.Is(err, alloc.ErrLinkTooLate):
		return false, 0, edge.ErrLinkTooLate
	}

	return removed, ended, err
}

func (s edgeSessions) End(ctx context.Context, id, why, by string) (bool, error) {
	return s.a.EndEdgeSession(ctx, id, alloc.EdgeSessionEnd(why), by)
}

func (s edgeSessions) EndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]edge.EndedSession, error) {
	rows, err := s.a.EdgeSessionsEndedSince(ctx, since, afterID, limit)
	if err != nil {
		return nil, err
	}

	out := make([]edge.EndedSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, edge.EndedSession{ID: r.ID, EndedAt: r.EndedAt})
	}

	return out, nil
}

func (s edgeSessions) Standing(ctx context.Context, now time.Time, afterID string, limit int) ([]string, error) {
	return s.a.StandingEdgeSessionIDs(ctx, now, afterID, limit)
}

// edgeJobs is the API's jobs over the allocator, through the one read path
// `billet jobs show --json` reads by.
type edgeJobs struct {
	a      *alloc.Allocator
	priors *priorsCache
	// usage asks a running job's node what it has measured so far; nil where this control
	// plane serves no node wire.
	usage jobUsagePlane
}

func (j *edgeJobs) List(ctx context.Context, f alloc.JobFilter, after alloc.JobCursor, limit int,
) ([]alloc.JobSummary, error) {
	return j.a.ListJobs(ctx, f, after, limit)
}

// RunJobs is one run's jobs, for a run's page.
func (j *edgeJobs) RunJobs(ctx context.Context, run int64, limit int) ([]alloc.JobSummary, error) {
	return j.a.ListRunJobs(ctx, run, limit)
}

// Counts is how many jobs were assigned in a window, by what their state is worded
// from, for the jobs' counts.
func (j *edgeJobs) Counts(ctx context.Context, from, until time.Time) ([]alloc.JobStateCount, bool, error) {
	return j.a.CountJobStates(ctx, from, until)
}

// Series is one job's series, admitted on its repository before the rest is read.
func (j *edgeJobs) Series(ctx context.Context, lease string, admit func(alloc.JobRepository) bool,
) (jobrecord.Series, error) {
	s, err := jobrecord.ReadSeries(ctx, j.a, lease, admit)
	if err != nil || j.usage == nil || s.Unavailable != jobrecord.NoUsageReport {
		return s, err
	}

	return liveSeries(ctx, j.a, j.usage, lease, s)
}

// Facts is every job that started in a window, for the statistics.
func (j *edgeJobs) Facts(ctx context.Context, from, until time.Time) ([]alloc.JobFact, bool, error) {
	return j.a.JobFacts(ctx, from, until)
}

// ScopedFacts is the jobs of a scope's owners and repositories, each read to the bound.
func (j *edgeJobs) ScopedFacts(ctx context.Context, from, until time.Time, scope alloc.ReadScope,
) ([]alloc.JobFact, bool, error) {
	return j.a.ScopedJobFacts(ctx, from, until, scope)
}

// ScopedCounts is the counts of a scope's owners and repositories, each read to the bound.
func (j *edgeJobs) ScopedCounts(ctx context.Context, from, until time.Time, scope alloc.ReadScope,
) ([]alloc.JobStateCount, bool, error) {
	return j.a.ScopedJobStateCounts(ctx, from, until, scope)
}

// EarliestStart is the earliest start the jobs' history records, for the statistics'
// comparison with the window before.
func (j *edgeJobs) EarliestStart(ctx context.Context) (time.Time, bool, error) {
	return j.a.EarliestJobStart(ctx)
}

// Admission is what one job's history is admitted by now.
func (j *edgeJobs) Admission(ctx context.Context, lease string) (alloc.JobRepository, error) {
	rec, err := j.a.Job(ctx, lease)
	if err != nil {
		return alloc.JobRepository{}, err
	}

	return rec.Repository(), nil
}

// Record is one job's record as a reader who is not an operator is shown it:
// admitted on its repository before the rest is read, and strict, so a part the
// ledger could not read refuses the request rather than being worded into it.
func (j *edgeJobs) Record(ctx context.Context, lease string, admit func(alloc.JobRepository) bool,
) (jobrecord.Record, error) {
	return jobrecord.Read(ctx, j.a, lease, jobrecord.ReadOptions{Priors: j.priors.at(ctx), Admit: admit,
		Strict: true})
}

// priorsCache is the runtime history a prediction reads, learned once for each
// hour a job started in and kept for the most recent priorsKept of those hours:
// learning reads a window of the ledger, and a browser opening one job after
// another must not read it for each.
type priorsCache struct {
	a     *alloc.Allocator
	group singleflight.Group

	mu    sync.Mutex
	order []time.Time
	held  map[time.Time]*alloc.RuntimePriors
}

// priorsKept is how many hours of history the cache keeps, and priorsBudget how
// long one learn may take.
const (
	priorsKept   = 24
	priorsBudget = 30 * time.Second
)

func newPriorsCache(a *alloc.Allocator) *priorsCache {
	return &priorsCache{a: a, held: map[time.Time]*alloc.RuntimePriors{}}
}

// at is the cache as a jobrecord.Priors for one request.
func (p *priorsCache) at(ctx context.Context) jobrecord.Priors {
	return func(asOf time.Time) (*alloc.RuntimePriors, error) {
		p.mu.Lock()
		if got, ok := p.held[asOf]; ok {
			p.mu.Unlock()

			return got, nil
		}
		p.mu.Unlock()

		// NOT THE FIRST CALLER'S CONTEXT ALONE: the learn is shared, and that caller
		// going away must not fail every other waiting on it. Each caller still
		// waits only as long as its own context lets it.
		shared := p.group.DoChan(asOf.UTC().Format(time.RFC3339), func() (any, error) {
			return p.learn(ctx, asOf)
		})

		var got singleflight.Result
		select {
		case got = <-shared:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
		if got.Err != nil {
			return nil, got.Err
		}

		learned, ok := got.Val.(*alloc.RuntimePriors)
		if !ok {
			return nil, errors.New("app: the runtime priors could not be learned")
		}

		return learned, nil
	}
}

// learn reads the runtime priors as of asOf, bounded on its own, and keeps them.
//
// A PANIC HERE IS RECOVERED HERE: singleflight raises a panic from a read with
// waiters on a goroutine of its own, which nothing recovers.
func (p *priorsCache) learn(ctx context.Context, asOf time.Time) (*alloc.RuntimePriors, error) {
	var learned *alloc.RuntimePriors
	err := errors.New("app: learning the runtime priors panicked")
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("app: learning the runtime priors panicked: %v", r)
			}
		}()

		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), priorsBudget)
		defer cancel()

		learned, err = p.a.RuntimePriorsAsOf(read, asOf)
	}()
	if err != nil {
		return nil, err
	}

	// KEPT BY THE LEARN ITSELF, not by a caller that waited for it: when every
	// caller has gone, the learn is still what the next one wants.
	p.keep(asOf, learned)

	return learned, nil
}

// keep holds what was learned as of asOf, dropping the oldest past priorsKept.
func (p *priorsCache) keep(asOf time.Time, learned *alloc.RuntimePriors) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if _, ok := p.held[asOf]; ok {
		return
	}
	p.held[asOf] = learned
	p.order = append(p.order, asOf)
	if len(p.order) > priorsKept {
		delete(p.held, p.order[0])
		p.order = p.order[1:]
	}
}
