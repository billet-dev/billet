package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/rollout"
	"github.com/billet-dev/billet/internal/version"
	"github.com/billet-dev/billet/internal/wirecert"
)

// WHY A CONTROL PLANE'S OWN UPGRADE HAS NOT BEGUN IS ON ITS HOST, NEVER IN THE LEDGER:
// billet-upgrade's root service is what meets a converge guard or fails a preflight, and
// the server, which runs as another account, sees neither. So the command says it, from
// the claim on the host it runs on read as it stands and from what the service recorded
// of its last run (#2441). The upgrade root is root's alone, so a run that is not root's
// answers could-not-tell.

// The states of a control plane's own upgrade, on the host the command ran on.
const (
	// controllerUnknown is could-not-tell, with why.
	controllerUnknown = "unknown"
	// controllerGuarded is a converge guard on the host.
	controllerGuarded = "guarded"
	// controllerClaimed is any other claim on it, a transaction under way included.
	controllerClaimed = "claimed"
	// controllerManual is a host whose configuration leaves the rollout to a person.
	controllerManual = "manual"
	// controllerRefused is a host whose updater's last run failed.
	controllerRefused = "refused"
	// controllerOnTarget is a host that runs the target already.
	controllerOnTarget = "on_target"
	// controllerAhead is a host on a release newer than a target that allows no downgrade.
	controllerAhead = "ahead"
	// controllerDue is a host nothing was seen to hold.
	controllerDue = "due"
)

// controllerUpgrade is where the control plane's own upgrade stands on one host.
type controllerUpgrade struct {
	Host   string `json:"host"`
	State  string `json:"state"`
	Reason string `json:"reason"`
	// Holder and Since are the converge guard's, empty for every other state.
	Holder string `json:"holder"`
	Since  string `json:"since"`
}

// upgradeEvidence is what the host says before the ledger is read, which root gathers
// for the report it runs as the ledger's owner. State is empty where nothing was found.
type upgradeEvidence struct {
	controllerUpgrade

	// Attempt is the updater's last failure, nil where it recorded none.
	Attempt *upgradeAttempt `json:"attempt"`
}

// upgradeAttempt is a run of billet-upgrade that failed: when, and what it said.
type upgradeAttempt struct {
	At     string `json:"at"`
	Reason string `json:"reason"`
}

// attemptName is the updater's record of its last failure, under the upgrade root.
const attemptName = "last-attempt.json"

// maxAttemptReason bounds what is kept of a failure, whose head says the most.
const maxAttemptReason = 2048

func attemptPath() string { return filepath.Join(upgradeRoot, attemptName) }

// recordAttempt keeps why a run of the updater failed, or forgets the last failure once
// one did not. A record that could not be kept is said, and is not the run's outcome.
func recordAttempt(env cli.Env, failed error) {
	if failed == nil {
		if err := os.Remove(attemptPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(env.Stdout, "NOTE: the last run's failure is still recorded: %v\n", err)
		}

		return
	}

	reason := strings.ToValidUTF8(failed.Error(), "\uFFFD")
	if len(reason) > maxAttemptReason {
		cut := maxAttemptReason
		for !utf8.RuneStart(reason[cut]) {
			cut--
		}

		reason = reason[:cut] + " [cut]"
	}

	body, err := json.Marshal(upgradeAttempt{At: guardNow().UTC().Format(time.RFC3339Nano), Reason: reason})
	if err == nil {
		err = wirecert.WriteFileAtomic(attemptPath(), append(body, '\n'), 0o600)
	}

	if err != nil {
		fmt.Fprintf(env.Stdout, "NOTE: `billet rollout status` will not say why this run failed: %v\n", err)
	}
}

// readAttempt is the updater's last failure, nil where none is recorded.
func readAttempt() (*upgradeAttempt, error) {
	body, err := os.ReadFile(attemptPath())

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil //nolint:nilnil // no failure recorded is an answer of its own.
	case err != nil:
		return nil, fmt.Errorf("read the updater's last failure: %w", err)
	}

	var a upgradeAttempt
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, fmt.Errorf("read the updater's last failure in %s: %w", attemptPath(), err)
	}

	if _, err := time.Parse(time.RFC3339Nano, a.At); err != nil {
		return nil, fmt.Errorf("read when the updater last failed in %s: %w", attemptPath(), err)
	}

	return &a, nil
}

// gatherUpgradeEvidence reads what holds this host's upgrade. It changes nothing.
func gatherUpgradeEvidence(cfg *config.Config) upgradeEvidence {
	name, err := guardHostname()
	if err != nil {
		name = "this host"
	}

	said := func(state, reason string) upgradeEvidence {
		return upgradeEvidence{controllerUpgrade: controllerUpgrade{Host: name, State: state, Reason: reason}}
	}

	shape, err := classifyClaim()

	switch {
	case err != nil:
		return said(controllerUnknown, unreadOnHost("could not tell whether anything holds its upgrade", err))
	case shape.Kind == claimGuard && shape.RecordErr != "":
		return said(controllerGuarded, fmt.Sprintf("a converge guard holds it, and its record cannot be read (%s); "+
			"`billet converge-guard status` there says more", shape.RecordErr))
	case shape.Kind == claimGuard && shape.Guard.Transition != nil:
		// A RETIREMENT'S GUARD IS LET GO BY THE RETIREMENT ALONE, whoever holds it.
		out := said(controllerGuarded, fmt.Sprintf("a retirement in progress on this host holds it, under a converge "+
			"guard held by %s since %s; `billet server retire --dry-run` there says where it is",
			shape.Guard.Holder, shape.Guard.ClaimedAt))
		out.Holder, out.Since = shape.Guard.Holder, shape.Guard.ClaimedAt

		return out
	case shape.Kind == claimGuard:
		out := said(controllerGuarded, fmt.Sprintf("a converge guard holds it: held by %s since %s; the upgrade "+
			"begins once that converge lets go", shape.Guard.Holder, shape.Guard.ClaimedAt))
		out.Holder, out.Since = shape.Guard.Holder, shape.Guard.ClaimedAt

		return out
	case shape.Kind == claimHostUpgrade:
		return said(controllerClaimed, shape.String()+"; `billet host-upgrade --status` there says where it stands")
	case shape.Kind != claimNone:
		return said(controllerClaimed, shape.String())
	case !cfg.Release.AutomaticUpdates():
		return said(controllerManual, "release.automatic is false there, so it waits for "+
			"`billet host-upgrade` to be run by hand")
	}

	attempt, err := readAttempt()
	if err != nil {
		return said(controllerUnknown, unreadOnHost("could not tell why its updater last failed", err))
	}

	out := said("", "")
	out.Attempt = attempt

	return out
}

// unreadOnHost says a failed read, and who could have made it where that was the trouble.
func unreadOnHost(what string, err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Sprintf("%s: %v; run this as root there", what, err)
	}

	return fmt.Sprintf("%s: %v", what, err)
}

// judgeControllerUpgrade is where the control plane's own upgrade stands, nil when no
// rollout is waiting for one.
func judgeControllerUpgrade(current *rollout.Rollout, e upgradeEvidence) *controllerUpgrade {
	if current == nil || current.State != rollout.StateOpen || current.ControllerPhase.Converged() {
		return nil
	}

	out := e.controllerUpgrade

	switch {
	case out.State == controllerClaimed || out.State == controllerUnknown:
		// A TRANSACTION UNDER WAY RUNS THE TARGET BEFORE IT HAS PROVED IT, so the claim
		// is asked before the release, and one that could not be read may be that one.
	case version.Same(current.TargetVersion, runningRelease()) && !installedDisagrees(current.TargetDigest):
		out = controllerUpgrade{Host: e.Host, State: controllerOnTarget,
			Reason: "it runs the target already; the control plane records that once it is serving on it"}
	case olderThanThisHost(current):
		out = controllerUpgrade{Host: e.Host, State: controllerAhead, Reason: fmt.Sprintf("it runs %s, newer than "+
			"the target, and the rollout allowed no downgrade, so its updater leaves it", runningRelease())}
	case out.State != "":
	case e.Attempt != nil && !before(e.Attempt.At, current.CreatedAt):
		out.State = controllerRefused
		out.Reason = fmt.Sprintf("its updater last failed at %s: %s", e.Attempt.At, e.Attempt.Reason)
	default:
		// NOT SEEN IS NOT PROVED ABSENT, so what was looked at is said with it.
		out.State = controllerDue
		out.Reason = "no claim holds it and its updater has recorded no failure since the rollout began; its next " +
			"scheduled run takes it (`billet check` there says whether that is on, and the updater's own log says " +
			"what stopped a run before it could record anything)"
	}

	return &out
}

// olderThanThisHost is whether the rollout's target is older than the release running here,
// and the rollout allowed no downgrade: the updater leaves such a host where it is.
func olderThanThisHost(current *rollout.Rollout) bool {
	order, ok := version.Compare(current.TargetVersion, runningRelease())

	return ok && order < 0 && !current.Policy.AllowDowngrade
}

// before is whether a is an earlier time than b; one that does not parse is not.
func before(a, b string) bool {
	x, err := time.Parse(time.RFC3339Nano, a)
	if err != nil {
		return false
	}

	y, err := time.Parse(time.RFC3339Nano, b)

	return err == nil && x.Before(y)
}

// sayControllerWaits is `rollout start`'s account of what already holds the control
// plane's own upgrade, silent where nothing was seen to.
func sayControllerWaits(env cli.Env, recorded *rollout.Rollout, e upgradeEvidence) {
	u := judgeControllerUpgrade(recorded, e)
	if u == nil || u.State == controllerDue || u.State == controllerOnTarget {
		return
	}

	fmt.Fprintf(env.Stdout, "\nThe control plane's own upgrade comes first:\n")
	printControllerUpgrade(env, u)
}

// printControllerUpgrade says it in the text report, on one line.
func printControllerUpgrade(env cli.Env, u *controllerUpgrade) {
	if u != nil {
		fmt.Fprintf(env.Stdout, "           on %s: %s\n", escapeControl(u.Host), escapeControl(u.Reason))
	}
}

// maxUpgradeEvidence bounds what a report reads of the evidence root hands it.
const maxUpgradeEvidence = 64 << 10

// readUpgradeEvidence is the evidence root handed the report it runs as the ledger's
// owner. What could not be read is could-not-tell, and never the report's failure.
func readUpgradeEvidence(r io.Reader) upgradeEvidence {
	var e upgradeEvidence

	err := json.NewDecoder(io.LimitReader(r, maxUpgradeEvidence)).Decode(&e)
	if err == nil && e.Host == "" {
		err = errors.New("it names no host")
	}

	if err != nil {
		return upgradeEvidence{controllerUpgrade: controllerUpgrade{Host: "this host", State: controllerUnknown,
			Reason: fmt.Sprintf("could not tell whether anything holds its upgrade: read what root saw: %v", err)}}
	}

	return e
}
