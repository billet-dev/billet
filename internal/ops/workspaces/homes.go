package workspaces

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// homes is `billet workspaces homes`: a person's credential home, removed when they leave
// (#1465).
func homes(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("billet workspaces homes: try remove, removals, abandon, keys or settle-key")
	}

	switch args[0] {
	case "remove":
		return removeHome(ctx, env, args[1:])
	case "removals":
		return homeRemovals(ctx, env, args[1:])
	case "abandon":
		return abandonHomeRemoval(ctx, env, args[1:])
	case "keys":
		return homeKeys(ctx, env, args[1:])
	case "settle-key":
		return settleHomeKey(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown workspaces homes command %q; try remove, removals, abandon, keys or settle-key", args[0])
}

// ownerFlags are an owner named by GitHub's numeric ids, never a login: a person who left
// may have no login GitHub still resolves, and another may have taken theirs. Each is a decimal id
// written as one (ownerID), never flag.Int64's guess of a base, which reads 010 as 8.
func ownerFlags(fs *flag.FlagSet) (*int64, *int64) {
	org, user := new(ownerID), new(ownerID)

	fs.Var(org, "org", "the owner's GitHub organisation, by its numeric id (required)")
	fs.Var(user, "user", "the owner's GitHub user, by their numeric id (required)")

	return (*int64)(org), (*int64)(user)
}

// ownerID is a GitHub numeric id on the command line: decimal, positive, and written as the id is (no sign,
// no leading zero, no base prefix), so no spelling of one names another.
type ownerID int64

func (g *ownerID) String() string {
	if g == nil {
		return "0"
	}

	return strconv.FormatInt(int64(*g), 10)
}

func (g *ownerID) Set(s string) error {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != s {
		return fmt.Errorf("%q is no GitHub id: write the positive decimal id, as a workspace's show names it", s)
	}

	*g = ownerID(id)

	return nil
}

func requireOwner(org, user int64) error {
	if org <= 0 || user <= 0 {
		return errors.New("name the owner by GitHub's numeric ids: --org ID --user ID (a workspace's show names them)")
	}

	return nil
}

// removeHome is `billet workspaces homes remove`.
func removeHome(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces homes remove", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	org, user := ownerFlags(fs)
	by := fs.String("by", "", "the operator removing it, recorded with the removal (required)")
	removalID := fs.String("removal", "", "carry on this open removal and no other: refused, and none begun, "+
		"where it is not the owner's open one")

	// EACH OF THESE ONCE, AND A REMOVAL NAMED ON THE LINE IS ONE THE PARSE SET: a flag given no value takes the
	// next argument as its own, so `--by --removal=ID` would leave the removal named unread, and a command
	// that would then begin a removal of its own is refused instead.
	byGiven, removalGiven := flagOccurrences(args, "by"), flagOccurrences(args, "removal")

	switch {
	case byGiven > 1:
		return errors.New("--by is given more than once; give it once")
	case removalGiven > 1:
		return errors.New("--removal is given more than once; give it once")
	case flagOccurrences(args, "org") > 1 || flagOccurrences(args, "user") > 1:
		// THE OWNER WHOSE HOME GOES IS NAMED ONCE: a second id would replace the first.
		return errors.New("--org and --user are each given once; give the owner's ids once")
	}

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	// AN OWNER'S FLAG ON THE LINE IS ONE THE PARSE SET, never another flag's value.
	parsed := 0

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "org" || f.Name == "user" {
			parsed++
		}
	})

	if flagOccurrences(args, "org")+flagOccurrences(args, "user") != parsed {
		return errors.New("--org or --user on the command line was taken as another flag's value: give every " +
			"flag its value")
	}

	if err := requireOwner(*org, *user); err != nil {
		return err
	}

	if err := requireOperator(*by); err != nil {
		return err
	}

	// A REMOVAL NAMED AS NOTHING IS NO REMOVAL NAMED, never one omitted: `--removal ""` or an empty variable
	// would otherwise begin a removal where the operator meant to carry one on.
	named := false

	fs.Visit(func(f *flag.Flag) { named = named || f.Name == "removal" })

	if removalGiven > 0 && !named {
		return errors.New("--removal on the command line was taken as another flag's value: give every flag its " +
			"value, quoting a name that is empty")
	}

	if named && strings.TrimSpace(*removalID) == "" {
		return errors.New("--removal names no removal; pass the id `billet workspaces homes removals --open` lists, " +
			"or leave it out to begin one")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	// ONLY A BACKEND WHOSE HOMES CAN BE REMOVED OPENS THE LEDGER.
	if b := cfg.HomesBackend(); b != config.HomesCephFS && b != config.HomesEFS {
		_, err := app.RemoveHomeRemoval(ctx, cfg, nil, nil, *org, *user, operatorName(*by), *removalID)

		return err
	}

	a, db, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	removal, err := app.RemoveHomeRemoval(ctx, cfg, a, db, *org, *user, operatorName(*by), *removalID)

	switch {
	case errors.Is(err, alloc.ErrHomeReadStale):
		return fmt.Errorf("owner %d/%d's home was read before a removal of it was carried out, so what they have now "+
			"is not known and nothing was begun. Read `%s` and go on with an open removal only by its id "+
			"(--removal); run without one, this command begins a removal of whatever home the owner has by then: %w",
			*org, *user, listCommand(*cfgPath, *org, *user), err)
	case errors.Is(err, app.ErrRemovalUnread) && removal.ID != "":
		return fmt.Errorf("what became of removal %s of owner %d/%d's home could not be read: it may be done, "+
			"abandoned or open. Read it with `%s`, and go on with it only by its id, `%s`, which carries on that "+
			"removal and no other: %w", removal.ID, *org, *user, listCommand(*cfgPath, *org, *user),
			resumeCommand(*cfgPath, *org, *user, removal.ID), err)
	case errors.Is(err, app.ErrRemovalUnread):
		return fmt.Errorf("what became of a removal of owner %d/%d's home could not be read: it may be done, "+
			"abandoned or open. Read it with `%s`, and go on with an open one only by its id (--removal): %w", *org,
			*user, listCommand(*cfgPath, *org, *user), err)
	case errors.Is(err, app.ErrHomeUnreachable) && removal.Open:
		return fmt.Errorf("removal %s of owner %d/%d's home cannot go on: %w. Whatever the file system keeps at their "+
			"home can no longer be reached from here, and running this again does nothing more. Keep the removal "+
			"open, since no workspace of theirs is created there while it is, and establish by hand what remains at their "+
			"home and whether a new home of theirs is there; once it is seen to, abandon the removal (billet "+
			"workspaces homes abandon %s)", removal.ID, *org, *user, err, removal.ID)
	case errors.Is(err, app.ErrRemovalElsewhere) && !removal.Open && named:
		return fmt.Errorf("owner %d/%d's removal %s, begun on another backend or file system, is no longer open (%s); "+
			"it is not carried on, and none is begun in its place: %w", *org, *user, removal.ID, removal.Detail, err)
	case errors.Is(err, app.ErrRemovalElsewhere) && !removal.Open:
		return fmt.Errorf("owner %d/%d's removal %s, begun on another backend or file system, is no longer open (%s); "+
			"running this again begins a removal here: %w", *org, *user, removal.ID, removal.Detail, err)
	case errors.Is(err, app.ErrRemovalElsewhere):
		return fmt.Errorf("owner %d/%d's open removal %s was begun on another backend or file system than this "+
			"control plane's homes, so it is not carried on here and no other is begun: abandon it (billet "+
			"workspaces homes abandon %s) once its home there is seen to: %w", *org, *user, removal.ID, removal.ID,
			err)
	case errors.Is(err, alloc.ErrHomeRemovalDamaged):
		return fmt.Errorf("removal %s of owner %d/%d's home holds what this ledger never writes, as a ledger edited "+
			"by hand or damaged would, so whether a step of it still runs cannot be told: neither a run nor an "+
			"abandon acts on it. Restore a ledger whose record of it reads: %w", removal.ID, *org, *user, err)
	case err != nil && removal.Abandoned:
		// AS IT NOW STANDS, with no word of a run's that would say to run it again.
		return fmt.Errorf("removal %s of owner %d/%d's home was abandoned while this command ran: %s", removal.ID,
			*org, *user, removal.Detail)
	case err != nil && removal.ID != "" && !removal.Open:
		// DONE, whatever this command's own run could not do: another run finished it.
		fmt.Fprintf(env.Stdout, "Removed owner %d/%d's home (removal %s): %s.\n", *org, *user, removal.ID,
			removal.Detail)

		return nil
	case errors.Is(err, app.ErrHomeGoneUnrecorded):
		return fmt.Errorf("owner %d/%d's home is proved gone, and removal %s's record could not be written done; "+
			"`%s` says whether it is still open, and `%s` records an open one done: %w",
			*org, *user, removal.ID, listCommand(*cfgPath, *org, *user), resumeCommand(*cfgPath, *org, *user, removal.ID),
			err)
	case errors.Is(err, alloc.ErrRemovalNotTheControllers):
		// NEVER THIS LEDGER'S ID TO RESUME, nor that the owner's workspaces are held: the live ledger may have no
		// such removal.
		return fmt.Errorf("removal %s of owner %d/%d's home was not carried out. This command's ledger holds it and "+
			"the active controller's does not hold the same: either server.state in %s reaches another ledger, a copy "+
			"or a restored one, or the removal moved while this ran. See that server.state names the ledger the "+
			"control plane serves, read what that one holds with `%s`, and go on only with a removal it lists: %w",
			removal.ID, *org, *user, *cfgPath, listCommand(*cfgPath, *org, *user), err)
	case err != nil && removal.ID != "":
		return fmt.Errorf("removal %s of owner %d/%d's home is open, and nothing is reported removed; no "+
			"workspace of theirs is created there while it is open. Run `%s`, which goes on from where it was and "+
			"with no other removal, or abandon it: %w", removal.ID, *org, *user,
			resumeCommand(*cfgPath, *org, *user, removal.ID), err)
	case err != nil:
		return err
	case removal.Abandoned:
		return fmt.Errorf("removal %s of owner %d/%d's home was abandoned while it ran: %s", removal.ID, *org,
			*user, removal.Detail)
	case removal.Open:
		return fmt.Errorf("removal %s of owner %d/%d's home is still open, and nothing is reported removed; run "+
			"`%s` to go on: %s", removal.ID, *org, *user, resumeCommand(*cfgPath, *org, *user, removal.ID), removal.Detail)
	}

	fmt.Fprintf(env.Stdout, "Removed owner %d/%d's home (removal %s): %s.\n", *org, *user, removal.ID,
		removal.Detail)

	return nil
}

// resumeCommand is the command that goes on with removal id and no other (#2278): run without --removal, the
// command would begin a removal of whatever home the owner has by then, should another run have finished this one.
func resumeCommand(cfgPath string, org, user int64, id string) string {
	return fmt.Sprintf("billet workspaces homes remove --config %s --org %d --user %d --removal %s --by NAME", cfgPath,
		org, user, id)
}

// listCommand is the command that lists owner org/user's removals under the configuration cfgPath.
func listCommand(cfgPath string, org, user int64) string {
	return fmt.Sprintf("billet workspaces homes removals --config %s --org %d --user %d", cfgPath, org, user)
}

// requireOperator refuses an operator's name that is missing, or one too long to be recorded
// once operatorName prefixes it.
func requireOperator(by string) error {
	switch {
	case strings.TrimSpace(by) == "":
		return errors.New("a home's removal names who removed it: pass --by NAME")
	case strings.HasPrefix(strings.TrimSpace(by), "-"):
		// AN OPTION TAKEN AS A NAME: `--by $NAME --removal=ID` with $NAME empty gives --by the next option,
		// and the removal named would go unread.
		return fmt.Errorf("--by %q reads as an option, not a name: pass --by NAME, the name quoted", by)
	case len(operatorName(by)) > alloc.MaxHomeRemovalAsker:
		return fmt.Errorf("--by is too long: a removal records at most %d bytes of who asked",
			alloc.MaxHomeRemovalAsker-len(operatorName("")))
	}

	return nil
}

// abandonHomeRemoval is `billet workspaces homes abandon`: an operator gives up an open removal
// this deployment can no longer carry out (its homes moved to another backend or cluster),
// so starts of the owner's workspaces stop waiting on it. It proves nothing: the home may
// remain where the removal was begun.
func abandonHomeRemoval(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces homes abandon", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "the operator abandoning it, recorded with the removal (required)")
	untagged := fs.Bool("untagged-by-hand", false, "an EFS removal's billet:removal tag was taken off its access "+
		"point by hand, where this control plane no longer reaches its file system")

	id, err := oneID(fs, args, "billet workspaces homes abandon <removal> --by NAME")
	if err != nil {
		return err
	}

	if err := requireOperator(*by); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	// AN EFS REMOVAL'S AUTHORITY COMES OFF ITS ACCESS POINT FIRST (#1465), by hand where this control plane
	// no longer reaches its file system, which its operator then says.
	if err := app.AbandonHomeRemoval(ctx, cfg, a, id, operatorName(*by), *untagged); err != nil {
		return err
	}

	fmt.Fprintf(env.Stdout, "Abandoned removal %s. Nothing was proved removed: the home may remain where it was "+
		"begun, and is removed there by a removal begun again; the owner's starts no longer wait on this one, so "+
		"remove nothing there by hand now, where a start may have given the owner a new home under its name.\n", id)

	return nil
}

// homeRemovals is `billet workspaces homes removals`: an owner's removals, newest first; every open
// removal, an owner's own requests among them, with --open; or the trail of every move, an owner's or
// everyone's, with --history (#1465).
func homeRemovals(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces homes removals", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	org, user := ownerFlags(fs)
	open := fs.Bool("open", false, "every removal not yet proved done, of every owner, oldest first, an owner's own "+
		"requests among them")
	history := fs.Bool("history", false, "the trail of every move of removals (requested, carried out, "+
		"abandoned), newest first: an owner's with --org and --user, else everyone's")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	// AN OWNER NAMED, EVEN AS ZERO, IS AN OWNER ASKED FOR: never everyone's by a zero given, nor by an owner's
	// flag another flag took as its value.
	named, parsed := false, 0

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "org" || f.Name == "user" {
			named = true
			parsed++
		}
	})

	if given := flagOccurrences(args, "org") + flagOccurrences(args, "user"); given != parsed {
		return errors.New("--org and --user are each given once, with their values: one was taken as another " +
			"flag's value, or given twice")
	}

	// A LISTING ASKED FOR IS ONE THE PARSE SET, so a listing swallowed by another flag never leaves another
	// listed in its place.
	for _, f := range []string{"open", "history"} {
		set := false

		fs.Visit(func(v *flag.Flag) { set = set || v.Name == f })

		// ONCE AND SET: given twice, or never set though given, the line did not say what the parse made of it.
		if (flagOccurrences(args, f) == 1) != set {
			return fmt.Errorf("--%s is given once, standing on its own: it was taken as another flag's value, or "+
				"given twice", f)
		}
	}

	switch {
	case *open && *history:
		return errors.New("--open and --history are two listings; ask for one")
	case *open && named:
		return errors.New("--open lists every owner's; an owner's own removals are listed without it")
	case named || !*open && !*history:
		if err := requireOwner(*org, *user); err != nil {
			return err
		}
	}

	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	switch {
	case *history:
		return homeRemovalHistory(ctx, env, a, *org, *user)
	case *open:
		return openHomeRemovals(ctx, env, a)
	}

	removals, err := a.HomeRemovals(ctx, *org, *user, listLimit)
	if err != nil {
		return err
	}

	if len(removals) == 0 {
		fmt.Fprintf(env.Stdout, "No removal of owner %d/%d's home is recorded.\n", *org, *user)

		return nil
	}

	for i := range removals {
		printHomeRemoval(env, &removals[i])
	}

	return nil
}

// printHomeRemoval writes one removal.
func printHomeRemoval(env cli.Env, r *alloc.HomeRemoval) {
	state := "removed " + r.FinishedAt

	switch {
	case r.Open:
		state = "OPEN (not proved done; workspaces there refused)"
	case r.Abandoned:
		state = "ABANDONED " + r.FinishedAt + " (nothing proved)"
	}

	// WHAT IT IS BOUND TO, which a removal carried out by hand is held to (#2278): an EFS removal's access point,
	// a CephFS removal's home's incarnation, with its generation and whether it held its guard (#2244).
	bound := r.Target
	if bound == "" {
		bound = "nothing"
	}

	if r.Backend == config.HomesCephFS && r.Target != "" {
		generation := r.Guard.Generation
		if generation == "" {
			generation = "none"
		}

		guarded := "unguarded"
		if r.Guard.Guarded {
			guarded = "guarded"
		}

		bound += " (generation " + generation + ", " + guarded + ")"
	}

	fmt.Fprintf(env.Stdout, "%s  owner %d/%d  %s at %s bound to %s  asked %s by %s  %s\n  %s\n", r.ID, r.Org, r.User,
		r.Backend, r.Place, bound, r.RequestedAt, r.RequestedBy, state, dash(r.Detail))
}

// openHomeRemovals is `homes removals --open`.
func openHomeRemovals(ctx context.Context, env cli.Env, a *alloc.Allocator) error {
	removals, err := a.OpenHomeRemovals(ctx, listLimit)
	if err != nil {
		return err
	}

	if len(removals) == 0 {
		fmt.Fprintln(env.Stdout, "No removal of a home is open.")

		return nil
	}

	for i := range removals {
		printHomeRemoval(env, &removals[i])
	}

	if len(removals) == listLimit {
		fmt.Fprintf(env.Stdout, "These are the oldest %d open; carry out or decline some to see the rest.\n", listLimit)
	}

	fmt.Fprintln(env.Stdout, "Carry one out with `billet workspaces homes remove --org ID --user ID --removal "+
		"<removal> --by NAME`, which carries on that removal and no other, or decline it with `billet workspaces "+
		"homes abandon <removal> --by NAME`.")

	return nil
}

// homeRemovalHistory is `homes removals --history`.
func homeRemovalHistory(ctx context.Context, env cli.Env, a *alloc.Allocator, org, user int64) error {
	events, err := a.HomeRemovalEvents(ctx, org, user, listLimit)
	if err != nil {
		return err
	}

	if len(events) == 0 {
		fmt.Fprintln(env.Stdout, "No move of a home's removal is recorded.")

		return nil
	}

	for i := range events {
		e := &events[i]

		actor := e.Actor.Name
		if e.Actor.Owner {
			actor = fmt.Sprintf("the owner (GitHub user %d)", e.Actor.ID)
		}

		fmt.Fprintf(env.Stdout, "%s  %-11s  owner %d/%d  removal %s  by %s\n  %s\n", e.At, e.Kind, e.Org, e.User,
			e.RemovalID, actor, dash(e.Detail))
	}

	if len(events) == listLimit {
		fmt.Fprintf(env.Stdout, "These are the newest %d moves; name an owner with --org and --user to read theirs "+
			"alone.\n", listLimit)
	}

	return nil
}

// flagOccurrences is how many arguments spell flag name, with or without its value after `=`, with one
// dash or two: what the command line said, whatever the parse made of it. Every argument is read, a `--`
// among them, since a flag given no value takes a `--` as its own; the commands that ask it take no
// positional arguments, so one after a real `--` is refused by the parse anyway.
func flagOccurrences(args []string, name string) int {
	n := 0

	for _, arg := range args {
		bare := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		if bare == arg {
			continue
		}

		if key, _, _ := strings.Cut(bare, "="); key == name {
			n++
		}
	}

	return n
}
