package fleetops

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
)

// sessionsListed bounds what `billet sessions list` reads.
const sessionsListed = 1000

// Sessions is the operator's view of who is signed in at the edge (ADR-036), and
// the way to end a session from the controller's host: the edge reads each
// session's row at every request, so an end written here is refused on that
// session's next request, and the edge's watch ends what it was running.
func Sessions(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: billet sessions list [--json] | " +
			"billet sessions revoke <session or token id, or a prefix of 8 or more> | --subject <login or sub> --issuer <issuer> | --all | " +
			"billet sessions links [--json] | billet sessions unlink --subject <sub> --issuer <issuer>")
	}

	switch args[0] {
	case "list":
		return cmdSessionsList(ctx, env, args[1:])
	case "revoke":
		return cmdSessionsRevoke(ctx, env, args[1:])
	case "links":
		return cmdSessionsLinks(ctx, env, args[1:])
	case "unlink":
		return cmdSessionsUnlink(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown sessions command %q; try list, revoke, links or unlink", args[0])
}

// sessionJSON is one standing session in `billet sessions list --json`.
type sessionJSON struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Client and Resource are a token's: the client its person approved, and what
	// for (#517).
	Client      string `json:"client,omitempty"`
	Resource    string `json:"resource,omitempty"`
	Issuer      string `json:"issuer"`
	Subject     string `json:"subject"`
	SubjectID   string `json:"subject_id"`
	DisplayName string `json:"display_name"`
	CreatedAt   string `json:"created_at"`
	ExpiresAt   string `json:"expires_at"`
	// LinkedID and LinkedLogin are the GitHub account an issuer's subject linked,
	// as the session's row records it, absent for none; the edge counts it only
	// while the issuer sets link_github.
	LinkedID    int64  `json:"linked_id,omitempty"`
	LinkedLogin string `json:"linked_login,omitempty"`
}

func cmdSessionsList(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sessions list", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print the sessions as one JSON array")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	standing, err := a.EdgeSessions(ctx, time.Now(), sessionsListed)
	if err != nil {
		return err
	}

	tokens, err := a.EdgeTokens(ctx, time.Now(), sessionsListed)
	if err != nil {
		return err
	}

	if *asJSON {
		out := make([]sessionJSON, 0, len(standing))
		for i := range standing {
			s := &standing[i]
			out = append(out, sessionJSON{ID: s.ID, Kind: string(s.Kind), Issuer: s.Issuer, Subject: s.Subject,
				SubjectID: s.SubjectID, DisplayName: s.DisplayName, CreatedAt: s.CreatedAt.UTC().Format(time.RFC3339),
				ExpiresAt: s.ExpiresAt.UTC().Format(time.RFC3339), LinkedID: s.LinkedID, LinkedLogin: s.LinkedLogin})
		}
		for i := range tokens {
			t := &tokens[i]
			out = append(out, sessionJSON{ID: t.ID, Kind: "token", Issuer: "github", Subject: t.Subject,
				SubjectID: t.SubjectID, DisplayName: t.DisplayName, Client: t.ClientName, Resource: t.Resource,
				CreatedAt: t.CreatedAt.UTC().Format(time.RFC3339), ExpiresAt: t.ExpiresAt.UTC().Format(time.RFC3339)})
		}
		body, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return fmt.Errorf("encode the sessions: %w", err)
		}
		fmt.Fprintf(env.Stdout, "%s\n", body)

		return nil
	}

	if len(standing) == 0 && len(tokens) == 0 {
		fmt.Fprintln(env.Stdout, "Nobody is signed in.")

		return nil
	}

	defer printTokens(env, tokens)

	if len(standing) == 0 {
		fmt.Fprintln(env.Stdout, "No browser is signed in.")

		return nil
	}

	// EVERY NAME THE PERSON OR THEIR ISSUER CHOSE IS QUOTED, so none can forge a
	// line of this list.
	fmt.Fprintf(env.Stdout, "%-32s  %-6s  %-24s  %-20s  %-24s  %s\n", "SESSION", "KIND", "SUBJECT", "EXPIRES",
		"GITHUB", "ISSUER")
	for i := range standing {
		s := &standing[i]
		fmt.Fprintf(env.Stdout, "%-32s  %-6s  %-24s  %-20s  %-24s  %s\n", s.ID, s.Kind, strconv.Quote(s.Subject),
			s.ExpiresAt.UTC().Format(time.RFC3339), githubOf(s), strconv.Quote(s.Issuer))
	}
	if len(standing) == sessionsListed {
		fmt.Fprintf(env.Stdout, "(the first %d; there may be more)\n", sessionsListed)
	}

	return nil
}

// printTokens lists the clients people approved (#517), each name a person or a
// client chose quoted, as the sessions' are.
func printTokens(env cli.Env, tokens []alloc.EdgeToken) {
	if len(tokens) == 0 {
		return
	}

	fmt.Fprintf(env.Stdout, "\n%-32s  %-24s  %-20s  %-28s  %s\n", "TOKEN", "SUBJECT", "EXPIRES", "CLIENT", "RESOURCE")
	for i := range tokens {
		t := &tokens[i]
		fmt.Fprintf(env.Stdout, "%-32s  %-24s  %-20s  %-28s  %s\n", t.ID, strconv.Quote(t.Subject),
			t.ExpiresAt.UTC().Format(time.RFC3339), strconv.Quote(t.ClientName), strconv.Quote(t.Resource))
	}
	if len(tokens) == sessionsListed {
		fmt.Fprintf(env.Stdout, "(the first %d tokens; there may be more)\n", sessionsListed)
	}
}

// minSessionPrefix is the shortest prefix a revoke takes for an id: one that
// names exactly one standing session.
const minSessionPrefix = 8

// sessionIDLength is a whole session id's length: 128 bits in hex.
const sessionIDLength = 32

func cmdSessionsRevoke(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sessions revoke", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	subject := fs.String("subject", "", "revoke every session of this GitHub login or issuer subject; needs --issuer")
	issuer := fs.String("issuer", "", "the issuer of --subject: github, or the issuer's identifier")
	all := fs.Bool("all", false, "revoke every standing session")
	// THE ID ON EITHER SIDE OF THE FLAGS, as an operator writes it.
	named, err := cli.ParseWithName(fs, args)
	if err != nil {
		return err
	}

	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	switch {
	case *all && (named != "" || given["subject"] || given["issuer"]):
		return errors.New("billet sessions revoke: --all revokes every session; give it alone")
	case given["subject"] != given["issuer"]:
		return errors.New("billet sessions revoke: --subject and --issuer name a subject together; give both")
	case given["subject"] && named != "":
		return errors.New("billet sessions revoke: give a session id or --subject, not both")
	case !*all && !given["subject"] && named == "":
		return errors.New("usage: billet sessions revoke <session id> | --subject <s> --issuer <i> | --all")
	case given["subject"] && (*subject == "" || *issuer == ""):
		return errors.New("billet sessions revoke: --subject and --issuer may not be empty")
	}

	a, closeDB, err := ControlPlaneAllocator(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	by := alertMuter()

	switch {
	case *all:
		n, sp, err := a.RevokeAllEdgeSessions(ctx, by)
		if err != nil {
			return err
		}
		t, tp, err := a.RevokeAllEdgeTokens(ctx, by)
		if err != nil {
			return err
		}
		paused := pausedSchedules(sp, tp)
		// NOBODY SIGNED IN IS WHAT --all ASKS FOR, so finding nobody is no failure;
		// it is said rather than counted as zero revocations.
		switch {
		case n == 0 && t == 0 && paused == 0:
			fmt.Fprintln(env.Stdout, "Nobody was signed in; nothing was revoked.")
		case n == 0 && t == 0:
			fmt.Fprintln(env.Stdout, "No session or token stood; those that had ended were revoked all the same.")
		default:
			fmt.Fprintf(env.Stdout, "Revoked %d sessions and %d tokens. Each is refused on its next request.\n", n, t)
		}
		saySchedulesPaused(env, paused)
	case given["subject"]:
		// A GITHUB LOGIN IS KEPT LOWER-CASED, as GitHub compares it; an issuer's sub
		// is the issuer's, compared exactly.
		who := *subject
		if *issuer == "github" {
			who = strings.ToLower(who)
		}
		n, sp, err := a.RevokeEdgeSessionsOf(ctx, *issuer, who, by)
		if err != nil {
			return err
		}
		var tp []string
		// A GITHUB PERSON'S TOKENS GO WITH THEIR SESSIONS: an offboarding that left
		// the clients they approved working would not be one.
		if *issuer == "github" {
			var t int64
			if t, tp, err = a.RevokeEdgeTokensOf(ctx, who, by); err != nil {
				return err
			}
			n += t
		}
		// WHAT THEY MADE IS PAUSED, ended credentials' too (#1421), and said even where nothing stood.
		paused := pausedSchedules(sp, tp)
		saySchedulesPaused(env, paused)
		// NOTHING ENDED IS NOT SUCCESS: an operator offboarding someone under a
		// spelling no session has must not read that they were signed out.
		if n == 0 && paused == 0 {
			return fmt.Errorf("billet sessions revoke: no standing session of %s from issuer %s; "+
				"`billet sessions list` shows each session's subject and issuer as they are kept",
				strconv.Quote(who), strconv.Quote(*issuer))
		}
		if n == 0 {
			fmt.Fprintf(env.Stdout, "No session or token of %s stood; those that had ended were revoked all the same.\n",
				strconv.Quote(who))

			return nil
		}
		fmt.Fprintf(env.Stdout, "Revoked %d sessions and tokens of %s. Each is refused on its next request.\n", n,
			strconv.Quote(who))
	default:
		id, err := sessionNamed(ctx, a, named)
		if err != nil {
			return err
		}
		ended, sp, err := a.RevokeEdgeSession(ctx, id, by)
		if err != nil {
			return err
		}
		what := "session"
		var tp []string
		// A TOKEN IS NAMED THE SAME WAY, from the same list, and ids of the two never
		// collide: each is 128 random bits.
		if !ended {
			if ended, tp, err = a.RevokeEdgeToken(ctx, id, by); err != nil {
				return err
			}
			if ended {
				what = "token"
			}
		}
		// A CREDENTIAL ENDED BEFORE IS REVOKED ALL THE SAME (#1421): what it made is paused.
		paused := pausedSchedules(sp, tp)
		saySchedulesPaused(env, paused)
		if !ended {
			if paused > 0 {
				fmt.Fprintf(env.Stdout, "%s had already ended.\n", id)

				return nil
			}

			return fmt.Errorf("billet sessions revoke: %s had already ended and paused nothing more, or there is no "+
				"session or token by that id", id)
		}
		fmt.Fprintf(env.Stdout, "Revoked %s %s. It is refused on its next request.\n", what, id)
		if what == "session" {
			fmt.Fprintln(env.Stdout, "The device grants it approved stand until they are revoked themselves, or with "+
				"--subject.")
		}
	}

	return nil
}

// sessionNamed is the one standing session an id or a prefix of one names.
func sessionNamed(ctx context.Context, a *alloc.Allocator, name string) (string, error) {
	name = strings.ToLower(name)
	if len(name) < minSessionPrefix || len(name) > sessionIDLength || strings.Trim(name, "0123456789abcdef") != "" {
		return "", fmt.Errorf("billet sessions revoke: %s is not a session id or a prefix of %d or more of its "+
			"hex digits; `billet sessions list` shows them", strconv.Quote(name), minSessionPrefix)
	}

	// A WHOLE ID NAMES ITS SESSION, standing or not: ending it says which.
	if len(name) == sessionIDLength {
		return name, nil
	}

	// A PREFIX IS LOOKED UP AMONG EVERY STANDING SESSION, never only the newest a
	// list shows: one older session sharing it would otherwise go unseen, and the
	// prefix be taken to name the newer one alone.
	found, err := a.EdgeSessionsWithPrefix(ctx, time.Now(), name)
	if err != nil {
		return "", err
	}

	tokens, err := a.EdgeTokensWithPrefix(ctx, time.Now(), name)
	if err != nil {
		return "", err
	}
	found = append(found, tokens...)

	switch len(found) {
	case 0:
		return "", fmt.Errorf("billet sessions revoke: no standing session's or token's id starts with %s", name)
	case 1:
		return found[0], nil
	}

	return "", fmt.Errorf("billet sessions revoke: more than one standing session's or token's id starts with %s; "+
		"give more of it", name)
}

// pausedSchedules is how many schedules the sessions' and the tokens' revocations paused, each once.
func pausedSchedules(sessions, tokens []string) int {
	n := len(sessions)

	for _, id := range tokens {
		if !slices.Contains(sessions, id) {
			n++
		}
	}

	return n
}

// saySchedulesPaused says how many schedules a revocation paused (#1421), and nothing where it
// paused none.
func saySchedulesPaused(env cli.Env, n int) {
	if n > 0 {
		fmt.Fprintf(env.Stdout, "Paused %d schedules the revoked credentials made or last changed; their "+
			"owners resume them by their own hand, from a sign-in made since.\n", n)
	}
}
