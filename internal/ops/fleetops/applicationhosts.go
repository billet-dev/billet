package fleetops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/cli"
)

// hostsListed is how many of an application's recording sessions `billet applications hosts`
// reads at most.
const hostsListed = 50

// cmdApplicationsRecordHosts opens, moves or closes the window in which an application's browser
// sessions record the hostnames their requests name (#1587), for at most a day at a time.
func cmdApplicationsRecordHosts(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications record-hosts", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	within := fs.Duration("for", 0, "how long sessions started from now record their hosts, at most 24h")
	off := fs.Bool("off", false, "close the window: no session started from now records; one recording already "+
		"goes on recording until it ends")

	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	switch {
	case *off && *within != 0:
		return errors.New("billet applications record-hosts: give --for or --off, not both")
	case !*off && (*within < time.Second || *within > alloc.MaxHostRecording):
		return fmt.Errorf("billet applications record-hosts: give --for, a duration from 1s to %s, or --off",
			alloc.MaxHostRecording)
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forWriting)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	if *off {
		cleared, err := a.ClearHostRecording(ctx, ap.ID, operatorBy())
		if err != nil {
			return err
		}

		if !cleared {
			fmt.Fprintf(env.Stdout, "Application %s's sessions were not recording their hosts.\n", strconv.Quote(ap.Name))

			return nil
		}

		fmt.Fprintf(env.Stdout, "Application %s's sessions started from now record nothing; a session recording "+
			"already goes on until it ends. What was recorded is kept 7 days after each session ends.\n",
			strconv.Quote(ap.Name))

		return nil
	}

	until := time.Now().Add(*within).Truncate(time.Second)

	if err := a.SetHostRecording(ctx, ap.ID, until, operatorBy()); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Application %s's sessions started until %s record the hostnames their requests "+
		"name, and say so (records_hosts). Read them with `billet applications hosts %s`; each is kept 7 days "+
		"after its session ends.\n", strconv.Quote(ap.Name), until.UTC().Format(time.RFC3339), named)

	return nil
}

// hostRecordJSON is a session's record as `hosts --json` prints it.
type hostRecordJSON struct {
	Session      string     `json:"session"`
	CreatedAt    time.Time  `json:"created_at"`
	State        string     `json:"state"`
	Reason       string     `json:"reason,omitempty"`
	Hosts        []hostJSON `json:"hosts"`
	NotHostnames int        `json:"not_hostnames"`
	Dropped      int        `json:"dropped"`
	ReadAt       *time.Time `json:"read_at,omitempty"`
}

type hostJSON struct {
	Host     string `json:"host"`
	Requests int    `json:"requests"`
	Answered bool   `json:"answered"`
}

// cmdApplicationsHosts prints what an application's recording sessions recorded (#1587), newest
// first, and a list of allowed hosts made of every host a request to which was answered, for the
// operator to edit and run.
func cmdApplicationsHosts(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet applications hosts", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	session := fs.String("session", "", "only this session's record")
	asJSON := fs.Bool("json", false, "print the records as JSON")

	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	_, a, closeDB, err := openApplications(ctx, env, *cfgPath, forReading)
	if err != nil {
		return err
	}
	defer closeDB()

	ap, err := applicationNamed(ctx, a, named)
	if err != nil {
		return err
	}

	var recs []alloc.SessionHostRecord

	if *session != "" {
		// ONE SESSION IS READ BY ITSELF, whatever its age among the application's records, and only
		// as the application's.
		rec, ok, err := a.SessionHostRecordWithHosts(ctx, *session)
		if err != nil {
			return err
		}

		if !ok || rec.ApplicationID != ap.ID {
			return fmt.Errorf("billet applications hosts: application %s has no recorded session %s",
				strconv.Quote(ap.Name), *session)
		}

		recs = []alloc.SessionHostRecord{rec}
	} else if recs, err = a.SessionHostRecordsOf(ctx, ap.ID, hostsListed); err != nil {
		return err
	}

	if *asJSON {
		out := make([]hostRecordJSON, 0, len(recs))
		for i := range recs {
			r := &recs[i]
			j := hostRecordJSON{Session: r.SessionID, CreatedAt: r.CreatedAt, State: hostsStateWord(r.State),
				Reason: r.Reason, Hosts: []hostJSON{}, NotHostnames: r.NotHostnames, Dropped: r.Dropped}
			if !r.ReadAt.IsZero() {
				at := r.ReadAt
				j.ReadAt = &at
			}

			for _, h := range r.Hosts {
				j.Hosts = append(j.Hosts, hostJSON{Host: h.Host, Requests: h.Requests, Answered: h.Answered})
			}

			out = append(out, j)
		}

		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")

		return enc.Encode(out)
	}

	if len(recs) == 0 {
		fmt.Fprintf(env.Stdout, "Application %s has no recorded session; `billet applications record-hosts %s --for "+
			"2h` records the sessions started after it.\n", strconv.Quote(ap.Name), named)

		return nil
	}

	answered := map[string]bool{}

	for i := range recs {
		r := &recs[i]
		fmt.Fprintf(env.Stdout, "session %s, started %s: %s\n", r.SessionID,
			r.CreatedAt.UTC().Format(time.RFC3339), hostsRecordWords(r))

		for _, h := range r.Hosts {
			word := "answered"
			if !h.Answered {
				word = "never answered"
			} else {
				answered[h.Host] = true
			}

			fmt.Fprintf(env.Stdout, "  %-60s %6d requests, %s\n", h.Host, h.Requests, word)
		}
	}

	list := make([]string, 0, len(answered))
	for h := range answered {
		list = append(list, h)
	}

	slices.Sort(list)

	switch {
	case len(list) == 0:
		fmt.Fprintln(env.Stdout, "No recorded host was answered, so there is no list to suggest.")
	case len(list) > application.MaxAllowedHosts:
		fmt.Fprintf(env.Stdout, "The answered hosts number %d, more than the %d a list holds: choose the ones the "+
			"flow needs.\n", len(list), application.MaxAllowedHosts)
	default:
		fmt.Fprintf(env.Stdout, "Every answered host, as a list to edit before you run it (what the browser said, "+
			"which decides nothing):\n  billet applications allowed-hosts %s --host %s\n", named,
			strings.Join(list, " --host "))
	}

	return nil
}

// hostsStateWord is a record's state as an operator reads it.
func hostsStateWord(state string) string {
	switch state {
	case alloc.HostsToRead:
		return "not_read"
	case alloc.HostsAsked:
		return "asked"
	}

	return state
}

// hostsRecordWords is what a record says of itself.
func hostsRecordWords(r *alloc.SessionHostRecord) string {
	switch r.State {
	case alloc.HostsRecorded:
		words := fmt.Sprintf("%d hosts", len(r.Hosts))
		if r.NotHostnames > 0 {
			words += fmt.Sprintf(", %d requests named no hostname", r.NotHostnames)
		}

		if r.Dropped > 0 {
			words += fmt.Sprintf(", %d more hosts past the %d recorded", r.Dropped, alloc.MaxSessionHosts)
		}

		return words
	case alloc.HostsNotRecord:
		switch r.Reason {
		case alloc.HostsNodeTooOld:
			return "recorded nothing: its node's process is older than recording (node wire 121)"
		case alloc.HostsEngineTooOld:
			return "recorded nothing: its browser golden's engine is older than recording; rebuild the golden"
		case alloc.HostsNotRecording:
			return "recorded nothing: its browser was started again without recording"
		case alloc.HostsNeverStarted:
			return "recorded nothing: its browser never started"
		}

		return "its browser could not be asked before its release"
	case alloc.HostsAsked:
		return "its browser was being asked"
	}

	return "not read yet (it is read before its release; a session whose host ended it was never read)"
}
