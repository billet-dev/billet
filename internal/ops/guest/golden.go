package guest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestclone"
	"github.com/billet-dev/billet/internal/guestgolden"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/guestsecrets"
	"github.com/billet-dev/billet/internal/guestunique"
	"github.com/billet-dev/billet/internal/workspace"
)

// golden is `billet guest golden build`.
func golden(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 && args[0] == "build" {
		return goldenBuild(ctx, env, args[1:])
	}

	if len(args) > 0 && args[0] == "start" {
		return goldenStart(ctx, env, args[1:])
	}

	return errors.New("usage: billet guest golden build --repository OWNER/NAME --commit SHA --digest " +
		"sha256:HEX --timeout SECONDS (run inside an application's golden build), or billet guest golden " +
		"start (run inside a workspace restored from one)")
}

// goldenBuild is `billet guest golden build`, which an application's golden build's agent
// runs before its hold (#518): it takes the build's token at a receiver of its own, clones
// the commit into the repository's checkout path, drops the token, reads the declaration
// from the commit, and records what became of the build for the hold. It exits 0 once the
// outcome is recorded, whatever the outcome; anything else leaves the hold with no record,
// which it answers as unfit for its build.
func goldenBuild(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet guest golden build", env.Stdout)
	repository := fs.String("repository", "", "the repository, owner/name, as the build's metadata names it")
	commit := fs.String("commit", "", "the whole commit the declaration was admitted at")
	digest := fs.String("digest", "", "the declaration's digest as admitted")
	timeout := fs.String("timeout", "", "the build's build.timeout, in whole seconds")
	outcome := fs.String("outcome", guestgolden.OutcomePath, "where the outcome is recorded")
	transcriptPath := fs.String("transcript", guestgolden.TranscriptPath,
		"where a failed build's transcript is kept")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	log := slog.New(slog.NewTextHandler(env.Stderr, nil))

	// AN EARLIER RECORD IS NEVER THIS ATTEMPT'S: removed before anything else, so a build that
	// cannot record leaves its hold no record at all, which it answers unfit; and so is an
	// earlier transcript, which a build that builds never leaves for its golden to carry.
	if err := os.Remove(*outcome); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("billet guest golden build: remove an earlier outcome: %w", err)
	}

	if err := os.Remove(*transcriptPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("billet guest golden build: remove an earlier transcript: %w", err)
	}

	transcript := &guestgolden.Transcript{}
	ctx = guestgolden.WithTranscript(ctx, transcript)

	seconds, err := strconv.Atoi(*timeout)
	if err != nil {
		seconds = 0
	}

	req := guestgolden.Request{Repository: *repository, Commit: *commit, Digest: *digest,
		Timeout: time.Duration(seconds) * time.Second}

	result := guestgolden.Outcome{State: guestgolden.Failed, Reason: guesthold.RefusedBuild}

	if checkout, store, err := goldenCheckout(req.Repository, log); err != nil {
		log.Warn("the build's checkout could not be made, so the build is unfit", "error", err)
		transcript.Step("the build's checkout could not be made")
	} else {
		steps := goldenSteps(store, log)
		steps.Stack = stackSteps(req.Repository, req.Commit)
		started := time.Now()
		result = guestgolden.Build(ctx, req, checkout, steps)

		// BUILT ONLY WITHIN ITS BOUND, as it is recorded.
		if result.State == guestgolden.Built && time.Since(started) > req.Timeout {
			result = timedOut(result)
		}

		// BEFORE THE OUTCOME, which is what the hold answers unfit from: its transcript is there
		// to be asked for once it does.
		keepTranscript(*transcriptPath, transcript, result, log)

		if err := guestgolden.WriteOutcome(*outcome, result); err != nil {
			return fmt.Errorf("billet guest golden build: %w", err)
		}

		// AND STILL WITHIN IT ONCE RECORDED: a record that crossed the bound is replaced, and its
		// transcript kept only once the record says failed, so no moment holds a built record
		// beside a transcript a capture would carry.
		if result.State == guestgolden.Built && time.Since(started) > req.Timeout {
			result = timedOut(result)

			if err := guestgolden.WriteOutcome(*outcome, result); err != nil {
				return fmt.Errorf("billet guest golden build: %w", err)
			}

			keepTranscript(*transcriptPath, transcript, result, log)
		}

		log.Info("the build's outcome is recorded", "state", result.State, "reason", result.Reason)

		return nil
	}

	keepTranscript(*transcriptPath, transcript, result, log)

	if err := guestgolden.WriteOutcome(*outcome, result); err != nil {
		return fmt.Errorf("billet guest golden build: %w", err)
	}

	log.Info("the build's outcome is recorded", "state", result.State, "reason", result.Reason)

	return nil
}

// keepTranscript keeps a failed build's transcript at path for its hold to answer, said in the
// journal and failing nothing where it cannot be written. A build that built keeps none.
func keepTranscript(path string, t *guestgolden.Transcript, o guestgolden.Outcome, log *slog.Logger) {
	if o.State != guestgolden.Failed {
		return
	}

	// THE STEP IT FAILED AT, LAST, AND WHAT THAT STEP SAID JUST BEFORE IT (#1875): what the hold
	// answers is the transcript's last bytes, which a failed stack's diagnosis fills with its
	// containers' lines, pushing out the step's own.
	if said := t.FailedSaid(); said != "" {
		_, _ = fmt.Fprint(t, "== what the step it failed at said last:\n"+said)
	}

	if at := t.FailedAt(); at != "" {
		t.Step("the build failed: %s, at the step %q", o.Reason, at)
	} else {
		t.Step("the build failed: %s", o.Reason)
	}

	if err := guestgolden.WriteTranscript(path, t); err != nil {
		log.Warn("the failed build's transcript could not be kept", "error", err)
	}
}

// goldenCheckout makes the repository's checkout path, the workspace account's, which every
// fork of the golden mounts its own checkout over, and the store the build's token is held
// in.
func goldenCheckout(repository string, log *slog.Logger) (string, *guestsecrets.Store, error) {
	checkout, err := workspace.CheckoutDir(repository)
	if err != nil {
		return "", nil, err
	}

	u, err := user.Lookup(defaultSecretsUser)
	if err != nil {
		return "", nil, fmt.Errorf("find the workspace's account: %w", err)
	}

	uid, uerr := strconv.Atoi(u.Uid)
	gid, gerr := strconv.Atoi(u.Gid)

	if uerr != nil || gerr != nil || uid <= 0 || gid <= 0 {
		return "", nil, errors.New("the workspace's account is not one a checkout may be given to")
	}

	if err := makeCheckout("/", checkout, uid, gid); err != nil {
		return "", nil, err
	}

	store, err := secretsStore(guestsecrets.DefaultRoot, defaultSecretsUser, log)
	if err != nil {
		return "", nil, err
	}

	return checkout, store, nil
}

// makeCheckout makes dir, an absolute path, one component at a time by descriptor from base
// (the root, but for a test), following no link at any of them, and gives the last to
// uid:gid by its descriptor: a link the image left at /work or under it never hands another
// directory to the account. The components above the last are root's.
func makeCheckout(base, dir string, uid, gid int) error {
	rel, ok := strings.CutPrefix(dir, "/")
	if !ok || rel == "" || filepath.Clean(dir) != dir {
		return errors.New("a checkout is an absolute, clean path")
	}

	fd, err := unix.Open(base, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open the root to make the checkout: %w", err)
	}

	for _, name := range strings.Split(rel, "/") {
		if err := unix.Mkdirat(fd, name, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
			_ = unix.Close(fd)

			return fmt.Errorf("make the checkout: %w", err)
		}

		next, err := unix.Openat(fd, name, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)

		if err != nil {
			return fmt.Errorf("open the checkout, following no link: %w", err)
		}

		fd = next
	}
	defer unix.Close(fd)

	if err := unix.Fchown(fd, uid, gid); err != nil {
		return fmt.Errorf("give the checkout to the workspace's account: %w", err)
	}

	if err := unix.Fchmod(fd, 0o755); err != nil {
		return fmt.Errorf("set the checkout's mode: %w", err)
	}

	return nil
}

// goldenSteps are the build's steps in its guest: a receiver of its own taking a token and
// nothing else, the guest's credential helper's clone, and git's own read of the commit.
func goldenSteps(store *guestsecrets.Store, log *slog.Logger) guestgolden.Steps {
	// HELD ONCE THIS BUILD'S RECEIVER TOOK A TOKEN, never because a file is there: one an
	// earlier attempt left is not this attempt's.
	var taken atomic.Bool

	return guestgolden.Steps{
		Receive: func(ctx context.Context) (func() error, error) {
			listener, err := guestsecrets.Listen()
			if err != nil {
				return nil, err
			}

			serving, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)

			// A TOKEN AND NOTHING ELSE: a build's guest is given no secrets set and no home.
			handlers := guestsecrets.Handlers{
				Set: func(guestsecrets.Set) guestsecrets.Answer {
					return guestsecrets.Answer{Outcome: guestsecrets.Refused, Reason: guestsecrets.ReasonStore}
				},
				Token: tookToken(holdToken(store.HoldToken), &taken),
			}

			go func() { done <- guestsecrets.Serve(serving, listener, handlers, log) }()

			// STOPPED ONLY ONCE SERVE HAS RETURNED: it answers one exchange at a time and
			// closes its listener as it returns, so nothing lands after.
			return func() error {
				cancel()

				return <-done
			}, nil
		},
		TokenHeld: func() (bool, error) { return taken.Load(), nil },
		Clone: func(ctx context.Context, req guestclone.Request, dir string) guestclone.Outcome {
			return guestclone.Clone(ctx, req, dir, guestclone.Options{NoCheckout: true})
		},
		ReadFile: func(ctx context.Context, dir, commit, name string) ([]byte, error) {
			return guestclone.ReadFile(ctx, dir, commit, name, guestclone.Options{})
		},
		Drop: store.Drop,
	}
}

// tookToken is hold, recording in taken that it held a token.
func tookToken(hold func([]byte) guestsecrets.TokenAnswer, taken *atomic.Bool) func([]byte) guestsecrets.TokenAnswer {
	return func(document []byte) guestsecrets.TokenAnswer {
		answer := hold(document)
		if answer.Outcome == guestsecrets.Held {
			taken.Store(true)
		}

		return answer
	}
}

// applicationUnfit is why an application's build's guest cannot be captured, or nothing
// (#518): its token's receiver still listening, its store not dropped, or its build's
// outcome anything but built. Each could-not-tell is unfit.
func applicationUnfit(receiverListens func() (bool, error), dropped func() (bool, error), outcome string) string {
	if listens, err := receiverListens(); err != nil || listens {
		return guesthold.RefusedToken
	}

	if gone, err := dropped(); err != nil || !gone {
		return guesthold.RefusedToken
	}

	o, err := guestgolden.ReadOutcome(outcome)
	if err != nil {
		return guesthold.RefusedBuild
	}

	if o.State != guestgolden.Built {
		return o.Reason
	}

	return ""
}

// applicationClaim is the commit and digest an application's build's guest built, as its
// outcome records them, or nothing for a build that did not.
func applicationClaim(outcome string) (string, string) {
	o, err := guestgolden.ReadOutcome(outcome)
	if err != nil || o.State != guestgolden.Built {
		return "", ""
	}

	return o.Commit, o.Digest
}

// secretsReceiverListens reports whether anything holds the receiver's port: a bind that
// succeeds proves nothing does, and is let go at once. It never listens, so no push lands
// in it.
func secretsReceiverListens() (bool, error) {
	free, err := guestsecrets.PortFree()
	if err != nil {
		return false, err
	}

	return !free, nil
}

// asApplicationBuild makes fork an application's build's hold (#518): unfit for the build's
// own reason before anything the barrier says, and claiming only what the build recorded. A
// build whose agent saw it record nothing (unrecorded) is unfit for its build and claims
// nothing, whatever a record left from before says. A build that recorded built and that its
// barrier refused kept no transcript, so what it answers as its output is where its barrier
// refused (barrierSaid), never a transcript a build before it left.
func asApplicationBuild(fork *guesthold.Fork, listens, dropped func() (bool, error), outcome string,
	unrecorded bool, keep func() error, barrierSaid func() []byte,
) {
	barrier := fork.Unfit
	transcript := fork.Output

	var byBarrier atomic.Bool

	fork.Unfit = func() string {
		byBarrier.Store(false)

		if unrecorded {
			return guesthold.RefusedBuild
		}

		if why := applicationUnfit(listens, dropped, outcome); why != "" {
			return why
		}

		if barrier == nil {
			return ""
		}

		why := barrier()
		byBarrier.Store(why != "")

		return why
	}
	fork.Output = func() []byte {
		if byBarrier.Load() {
			if barrierSaid == nil {
				return nil
			}

			return barrierSaid()
		}

		if transcript == nil {
			return nil
		}

		return transcript()
	}
	fork.Claim = func() (string, string) {
		if unrecorded {
			return "", ""
		}

		commit, digest := applicationClaim(outcome)
		if commit == "" {
			return "", ""
		}

		// THE LAST EXCHANGE BEFORE ITS CAPTURE: what the golden keeps of its warm stack is
		// recorded here, in the hold's memory and so in every fork's, or nothing is claimed.
		if keep == nil || keep() != nil {
			return "", ""
		}

		return commit, digest
	}
}

// barrierOutput is what an application's build that recorded built answers as its output when
// its barrier refused it (#518): where it refused, in billet's words, for its golden's owner to
// read where a failed build's transcript would be, since a build that finished kept none. The
// guest's word, which decides nothing; a unit named only in a unit's grammar.
func barrierOutput(why guestunique.UnfitRefusal) []byte {
	if why.Word == "" {
		return nil
	}

	var what string

	switch why.Check {
	case guestunique.UnfitUnsettled:
		what = "its boot was not proved finished within its bound (systemctl is-system-running --wait), so " +
			"what it runs could not be judged: a unit the warm-up left starting, failing or waiting holds it"
	case guestunique.UnfitNotQuiet, guestunique.UnfitListening:
		what = "something starts a service on demand that could not be stopped, or listens again since it was"
	case guestunique.UnfitNoRecord:
		what = "its hold read no record of the kernel's log, so no fork of it could prove its reseed"
	case guestunique.UnfitUnbound:
		what = "what it runs could not be judged within its bound"
	case "unknown-unit":
		what = "it runs a unit the barrier does not know, which every fork would run as the golden's own"
		if strings.HasSuffix(why.Unit, ".service") {
			what += ": a warm-up must leave no service it installed running or enabled (systemctl disable --now)"
		}
	case "units-unlisted":
		what = "what it runs could not be listed"
	case "warm-stack-unread":
		what = "the warm stack its build recorded could not be read"
	case "warm-service-down":
		what = "a warm service its build recorded is not running"
	case "no-systemd":
		what = "systemd was not found running"
	case guestunique.UnfitDeviceKey:
		what = "snapd holds a key of the device's own, which every fork would share"
	default:
		what = "it refused at a check of its own"
	}

	out := "its build finished, and the barrier that makes each fork unique refused it as a golden (" +
		why.Word
	if why.Check != "" && guestunique.IsUnfitCheck(why.Check) {
		out += ", " + why.Check
	}

	out += "): " + what

	if guesthold.IsUnitName(why.Unit) {
		out += "; the unit: " + why.Unit
	}

	return []byte(out + "\n")
}

// transcriptOutput answers what a failed build kept of its transcript at path, its last
// guesthold.MaxOutput bytes, for the hold to answer once it answered unfit: none where there is
// none or it cannot be read, which is said in the journal.
func transcriptOutput(path string, log *slog.Logger) func() []byte {
	return func() []byte {
		out, err := guestgolden.ReadTranscriptTail(path, guesthold.MaxOutput)
		if err != nil {
			log.Warn("the failed build's transcript could not be read for its hold", "error", err)

			return nil
		}

		return out
	}
}

// timedOut is o, built past its bound: unfit for its timeout, naming what it read.
func timedOut(o guestgolden.Outcome) guestgolden.Outcome {
	return guestgolden.Outcome{State: guestgolden.Failed, Reason: guesthold.RefusedTimedOut, Commit: o.Commit,
		Digest: o.Digest}
}
