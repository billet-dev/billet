package fleetops

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/cli"
)

const applicationContextsUsage = "usage: billet applications contexts runs <application> <context id or external id> " +
	"[--limit N] [--json] | billet applications contexts strict <application> [--json] | " +
	"billet applications contexts relogins <application> [--days N] [--json]"

// contextRunsShown is how many runs `contexts runs` prints when --limit names none.
const contextRunsShown = 50

// cmdApplicationsContexts is an operator's view of an application's browser contexts (#1565).
func cmdApplicationsContexts(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New(applicationContextsUsage)
	}

	switch args[0] {
	case "runs":
		return cmdApplicationsContextRuns(ctx, env, args[1:])
	case "strict":
		return cmdApplicationsContextsStrict(ctx, env, args[1:])
	case "relogins":
		return cmdApplicationsContextsRelogins(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown applications contexts command %q; try runs, strict or relogins", args[0])
}

// strictContextJSON is one strict context as --json prints it.
type strictContextJSON struct {
	ID         string     `json:"id"`
	ExternalID string     `json:"external_id"`
	Pin        string     `json:"egress_pin,omitempty"`
	PinnedAt   *time.Time `json:"egress_pinned_at,omitempty"`
}

// cmdApplicationsContextsStrict prints an application's strict contexts by their pin (#1565): what an
// operator retiring a host or an address reads first, since a strict context's sessions are placed
// only on a host last measured at its pin, and only its application clears it.
func cmdApplicationsContextsStrict(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications contexts strict", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the contexts as JSON")

	names, err := parseNames(fs, args, 1)

	switch {
	case errors.Is(err, flag.ErrHelp):
		return err
	case err != nil:
		return fmt.Errorf("%w; %s", err, applicationContextsUsage)
	case len(names) != 1:
		return errors.New(applicationContextsUsage)
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, names[0])
	if err != nil {
		return err
	}

	strict, err := a.StrictContexts(ctx, ap.ID)
	if err != nil {
		return err
	}

	if *asJSON {
		out := make([]strictContextJSON, 0, len(strict))

		for _, c := range strict {
			j := strictContextJSON{ID: c.ID, ExternalID: c.ExternalID, Pin: c.Pin}
			if !c.PinnedAt.IsZero() {
				at := c.PinnedAt
				j.PinnedAt = &at
			}

			out = append(out, j)
		}

		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")

		return enc.Encode(out)
	}

	if len(strict) == 0 {
		fmt.Fprintf(env.Stdout, "Application %s has no strict context.\n", strconv.Quote(ap.Name))

		return nil
	}

	for _, c := range strict {
		pin := "not pinned yet: its next measured session pins it"
		if c.Pin != "" {
			pin = "pinned to " + c.Pin + " since " + c.PinnedAt.UTC().Format(time.RFC3339)
		}

		fmt.Fprintf(env.Stdout, "context %s (%s): %s\n", strconv.Quote(c.ExternalID), c.ID, pin)
	}

	return nil
}

// contextRunsJSON is what --json prints: the context's last address and its runs, newest first,
// and whether older ones were not printed.
type contextRunsJSON struct {
	LastEgress *lastEgressJSON  `json:"last_egress,omitempty"`
	Strict     bool             `json:"strict_egress,omitempty"`
	Pin        string           `json:"egress_pin,omitempty"`
	Runs       []contextRunJSON `json:"runs"`
	More       bool             `json:"more,omitempty"`
}

// lastEgressJSON is a context's last address: its saver's.
type lastEgressJSON struct {
	Session    string     `json:"session_id"`
	State      string     `json:"state"`
	Address    string     `json:"address,omitempty"`
	MeasuredAt *time.Time `json:"measured_at,omitempty"`
}

// contextRunJSON is one run as --json prints it: what is not known of its address or its
// sign-in said by its word, never left out.
type contextRunJSON struct {
	Session    string     `json:"session_id"`
	State      string     `json:"state"`
	KeepAlive  bool       `json:"keep_alive"`
	Reason     string     `json:"release_reason,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
	Egress     string     `json:"egress"`
	Address    string     `json:"egress_address,omitempty"`
	MeasuredAt *time.Time `json:"egress_measured_at,omitempty"`
	SignIn     string     `json:"sign_in"`
	SignInWhy  string     `json:"sign_in_reason,omitempty"`
	Preference string     `json:"egress_preference,omitempty"`
}

// cmdApplicationsContextRuns prints a context's runs, newest first (#1565): each session started
// from it, with the address it left from and the sign-in its keep-alive found, and the context's
// last address, its saver's.
func cmdApplicationsContextRuns(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications contexts runs", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	limit := fs.Int("limit", contextRunsShown, "print at most this many runs, newest first")
	asJSON := fs.Bool("json", false, "print the runs as JSON")

	names, err := parseNames(fs, args, 2)

	switch {
	case errors.Is(err, flag.ErrHelp):
		return err
	case err != nil:
		return fmt.Errorf("%w; %s", err, applicationContextsUsage)
	case len(names) != 2:
		return errors.New(applicationContextsUsage)
	case *limit < 1:
		return errors.New("--limit is at least 1")
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, names[0])
	if err != nil {
		return err
	}

	view, err := contextNamed(ctx, a, ap, names[1])
	if err != nil {
		return err
	}

	runs, more, err := contextRunsUpTo(ctx, a, ap.ID, view.Context.ID, *limit)
	if err != nil {
		return err
	}

	if *asJSON {
		out := contextRunsJSON{Runs: make([]contextRunJSON, 0, len(runs)), More: more,
			Strict: view.Context.Strict, Pin: view.Context.EgressPin}
		if e := view.Egress; e != nil {
			out.LastEgress = &lastEgressJSON{Session: e.Session, State: string(e.Egress), Address: e.Address}
			if e.Egress == browser.EgressMeasured {
				at := e.MeasuredAt
				out.LastEgress.MeasuredAt = &at
			}
		}

		for i := range runs {
			out.Runs = append(out.Runs, contextRunOut(&runs[i]))
		}

		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")

		return enc.Encode(out)
	}

	fmt.Fprintf(env.Stdout, "Context %s (%s) of application %s: last address %s.\n",
		strconv.Quote(view.Context.ExternalID), view.Context.ID, strconv.Quote(ap.Name), lastEgressWords(view.Egress))

	if c := view.Context; c.Strict {
		pin := "not pinned yet"
		if c.EgressPin != "" {
			pin = "pinned to " + c.EgressPin
		}

		fmt.Fprintf(env.Stdout, "It is strict, %s: its sessions leave only from its pin.\n", pin)
	}

	if len(runs) == 0 {
		fmt.Fprintln(env.Stdout, "No session has started from it.")

		return nil
	}

	for i := range runs {
		r := &runs[i]
		by := ""
		if r.KeepAlive {
			by = ", its keep-alive's"
		}

		fmt.Fprintf(env.Stdout, "session %s%s, created %s, %s: address %s%s; sign-in %s\n", r.SessionID, by,
			r.CreatedAt.UTC().Format(time.RFC3339), r.State, egressWords(r.Egress, r.Address),
			preferenceWords(r.Preference), signInWords(r))
	}

	if more {
		fmt.Fprintf(env.Stdout, "Older runs are not shown: --limit %d shows more.\n", *limit*2)
	}

	return nil
}

// contextNamed is application ap's context of id or external id: a name that is one of its
// contexts' ids names that context, even where it is another context's external id.
func contextNamed(ctx context.Context, a *alloc.Allocator, ap alloc.Application, name string) (
	alloc.BrowserContextView, error,
) {
	v, err := a.BrowserContextOf(ctx, ap.ID, name)
	if err == nil {
		return v, nil
	}

	if !errors.Is(err, alloc.ErrBrowserContextNotFound) {
		return alloc.BrowserContextView{}, err
	}

	v, err = a.BrowserContextByExternalID(ctx, ap.ID, name)
	if errors.Is(err, alloc.ErrBrowserContextNotFound) {
		return alloc.BrowserContextView{}, fmt.Errorf("application %s has no context of id or external id %s",
			strconv.Quote(ap.Name), strconv.Quote(name))
	}

	return v, err
}

// contextRunsUpTo is at most limit of the context's runs, newest first, a page at a time, and
// whether there are older ones.
func contextRunsUpTo(ctx context.Context, a *alloc.Allocator, applicationID, contextID string, limit int) (
	[]browser.ContextRun, bool, error,
) {
	var (
		out   []browser.ContextRun
		after alloc.ContextRunPlace
	)

	for {
		page, next, err := a.ContextRuns(ctx, applicationID, contextID, after, min(alloc.MaxContextRuns, limit-len(out)))
		if err != nil {
			return nil, false, err
		}

		out = append(out, page...)

		switch {
		case next == nil:
			return out, false, nil
		case len(out) >= limit:
			return out, true, nil
		}

		after = *next
	}
}

func contextRunOut(r *browser.ContextRun) contextRunJSON {
	out := contextRunJSON{Session: r.SessionID, State: string(r.State), KeepAlive: r.KeepAlive, Reason: string(r.Reason),
		CreatedAt: r.CreatedAt, Egress: string(r.Egress), SignIn: string(r.SignIn), SignInWhy: string(r.SignInReason),
		Preference: string(r.Preference)}

	if !r.EndedAt.IsZero() {
		ended := r.EndedAt
		out.EndedAt = &ended
	}

	if r.Egress == browser.EgressMeasured {
		at := r.MeasuredAt
		out.Address, out.MeasuredAt = r.Address, &at
	}

	return out
}

// egressWords is a run's address in the operator's words.
func egressWords(state browser.EgressState, addr string) string {
	switch state {
	case browser.EgressMeasured:
		return addr
	case browser.EgressUnmeasured:
		return "unknown (probed, nothing recorded)"
	case browser.EgressNotProbed:
		return "unknown (not probed)"
	case browser.EgressNotKept:
		return "no longer kept"
	case browser.EgressUnreadable:
		return "unreadable (not one billet wrote)"
	}

	return "unknown"
}

// preferenceWords is what became of a run's context's last address where it was placed.
func preferenceWords(p browser.EgressPreference) string {
	switch p {
	case browser.PreferenceAtLastAddress:
		return " (placed on a host last measured at its last address)"
	case browser.PreferenceLastAddressUnavailable:
		return " (no host at its last address could take it)"
	case browser.PreferenceNoHostAtLastAddress:
		return " (no host was last measured at its last address)"
	case browser.PreferenceNotRecorded:
		return " (placed before billet recorded its last address's use)"
	case browser.PreferenceUnreadable:
		return " (its placement's record is not one billet wrote)"
	}

	return ""
}

// lastEgressWords is a context's last address in the operator's words.
func lastEgressWords(e *browser.ContextEgress) string {
	if e == nil {
		return "none (no version saved)"
	}

	return egressWords(e.Egress, e.Address) + ", its saving session " + e.Session + "'s"
}

// signInWords is a run's sign-in in the operator's words.
func signInWords(r *browser.ContextRun) string {
	switch r.SignIn {
	case browser.RunSignedIn:
		return "signed in"
	case browser.RunSignedOut:
		return "signed out"
	case browser.RunUnknown:
		return "unknown (" + string(r.SignInReason) + ")"
	case browser.RunSignInPending:
		return "not answered yet"
	case browser.RunSignInNotProbed:
		return "not probed"
	case browser.RunSignInNotKept:
		return "no longer kept"
	case browser.RunSignInUnreadable:
		return "unreadable (not one billet wrote)"
	}

	return string(r.SignIn)
}

// parseNames parses a command that takes up to want positional arguments, each on either side of
// the flags, as ParseWithName does one; every argument after a "--" is a name.
func parseNames(fs *flag.FlagSet, args []string, want int) ([]string, error) {
	var after []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, after = args[:i], args[i+1:]
	}

	var names []string

	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}

		if fs.NArg() == 0 {
			break
		}

		names, args = append(names, fs.Arg(0)), fs.Args()[1:]
	}

	names = append(names, after...)
	if len(names) > want {
		return nil, fmt.Errorf("unexpected argument %q", names[want])
	}

	return names, nil
}

// reloginDays is the window `contexts relogins` reads when --days names none.
const reloginDays = 7

// reloginCountJSON is one class's runs as --json prints them.
type reloginCountJSON struct {
	Class     string   `json:"class"`
	Answered  int      `json:"answered"`
	SignedOut int      `json:"signed_out"`
	Rate      *float64 `json:"rate,omitempty"`
	Unknown   int      `json:"unknown"`
}

// reloginJSON is one changed-address re-login as --json prints it.
type reloginJSON struct {
	ContextID   string    `json:"context_id"`
	ExternalID  string    `json:"external_id"`
	SessionID   string    `json:"session_id"`
	At          time.Time `json:"at"`
	FromAddress string    `json:"from_address"`
	ToAddress   string    `json:"to_address"`
}

// reloginsJSON is what --json prints.
type reloginsJSON struct {
	Since    time.Time          `json:"since"`
	Until    time.Time          `json:"until"`
	Classes  []reloginCountJSON `json:"classes"`
	Relogins []reloginJSON      `json:"relogins"`
	More     bool               `json:"more,omitempty"`
}

// reloginClassWords is a class as the report prints it.
var reloginClassWords = map[browser.ReloginClass]string{
	browser.ReloginSameAddress:    "at the same address as its context's last measured answer",
	browser.ReloginChangedAddress: "at another address than its context's last measured answer",
	browser.ReloginNotComparable:  "not comparable (not measured, or no measured answer before it)",
}

// cmdApplicationsContextsRelogins prints an application's re-login report (#1565): its contexts'
// keep-alive runs answered in the window, by whether each context's address had changed since its
// last measured answer, and the changed-address re-logins. A correlation, never a cause.
func cmdApplicationsContextsRelogins(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications contexts relogins", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	most := int(alloc.MaxReloginWindow / (24 * time.Hour))
	days := fs.Int("days", reloginDays, fmt.Sprintf("the days before now the report covers, 1 to %d", most))
	asJSON := fs.Bool("json", false, "print the report as JSON")

	names, err := parseNames(fs, args, 1)

	switch {
	case errors.Is(err, flag.ErrHelp):
		return err
	case err != nil:
		return fmt.Errorf("%w; %s", err, applicationContextsUsage)
	case len(names) != 1:
		return errors.New(applicationContextsUsage)
	case *days < 1 || *days > most:
		return fmt.Errorf("--days is 1 to %d, the days a run's address is kept", most)
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, names[0])
	if err != nil {
		return err
	}

	report, err := a.ReloginReport(ctx, ap.ID, time.Duration(*days)*24*time.Hour)
	if errors.Is(err, alloc.ErrReloginTooManyRuns) {
		return fmt.Errorf("%w; ask fewer --days", err)
	}

	if err != nil {
		return err
	}

	if *asJSON {
		out := reloginsJSON{Since: report.Since, Until: report.Until, More: report.More,
			Classes: make([]reloginCountJSON, 0, len(report.Counts)), Relogins: make([]reloginJSON, 0,
				len(report.Relogins))}

		for _, c := range report.Counts {
			count := reloginCountJSON{Class: string(c.Class), Answered: c.Answered, SignedOut: c.SignedOut,
				Unknown: c.Unknown}
			if rate, ok := c.Rate(); ok {
				count.Rate = &rate
			}

			out.Classes = append(out.Classes, count)
		}

		for _, r := range report.Relogins {
			out.Relogins = append(out.Relogins, reloginJSON{ContextID: r.ContextID, ExternalID: r.ExternalID,
				SessionID: r.SessionID, At: r.At, FromAddress: r.From, ToAddress: r.To})
		}

		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")

		return enc.Encode(out)
	}

	fmt.Fprintf(env.Stdout, "Application %s's keep-alive runs answered %s to %s, by their context's address "+
		"(a correlation, never a cause):\n", strconv.Quote(ap.Name), report.Since.UTC().Format(time.RFC3339),
		report.Until.UTC().Format(time.RFC3339))

	for _, c := range report.Counts {
		rate := "no answer to rate"
		if r, ok := c.Rate(); ok {
			rate = fmt.Sprintf("%.1f%% signed out", 100*r)
		}

		fmt.Fprintf(env.Stdout, "  %s: %d answered, %d signed out, %s; %d unknown\n", reloginClassWords[c.Class],
			c.Answered, c.SignedOut, rate, c.Unknown)
	}

	if len(report.Relogins) == 0 {
		fmt.Fprintln(env.Stdout, "No run was signed out at another address than its context's last.")

		return nil
	}

	fmt.Fprintln(env.Stdout, "Signed out at another address, newest first:")

	for _, r := range report.Relogins {
		fmt.Fprintf(env.Stdout, "  context %s (%s), session %s, %s: %s, then %s\n", strconv.Quote(r.ExternalID),
			r.ContextID, r.SessionID, r.At.UTC().Format(time.RFC3339), r.From, r.To)
	}

	if report.More {
		fmt.Fprintf(env.Stdout, "Older ones are not shown: the report lists the newest %d.\n", alloc.MaxRelogins)
	}

	return nil
}
