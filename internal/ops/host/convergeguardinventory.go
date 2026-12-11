package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/regularfile"
)

// `billet converge-guard inventory judge|record` holds a host to the newest inventory
// a converge applied to it (#1651). A converge started from an older commit (a CI run
// queued behind a newer one, a laptop's stale checkout, a re-run) once undid a
// production change on a reference node and drained it to do so; nothing in billet
// noticed it was going backwards.
//
// THE REVISION IS THE INVENTORY COMMIT'S COMMITTER TIME, in Unix seconds, which the
// role derives from the checkout it converges from (or an operator or a workflow
// supplies): it orders the way a deployment's main does, for a CI run and a laptop
// alike. Equal is allowed, strictly older refused unless the operator says
// `--allow-older` (a rollback is a deliberate act).
//
// THE RECORD LIVES IN THE UPGRADE ROOT, `<root>/inventory.json`, inside the trust
// boundary the guard's root is proved by, and is written only under the transaction
// lock by the converge that holds the guard (`--expect-id`), relative to the root's
// descriptor, staged, flushed and renamed, the root flushed after. `judge` takes no
// lock and creates nothing, as `status` does.
//
// THREE ANSWERS: a record, none (the name positively absent), or one that cannot be
// read, which `judge` refuses as it refuses an older revision, the override being the
// way past both.

const (
	inventoryRecordName = "inventory.json"
	inventoryTmpName    = "inventory.json.tmp"
	inventorySchema     = 1
	// maxInventoryBytes bounds a record read: a record is a number and four short
	// strings.
	maxInventoryBytes = 4 << 10
)

// inventoryRecord is `inventory.json`: the revision a converge applied, the commit it
// names when the role knew one, when it was recorded and by which holder of the guard.
type inventoryRecord struct {
	Schema     int    `json:"schema"`
	Revision   int64  `json:"revision"`
	Commit     string `json:"commit,omitempty"`
	RecordedAt string `json:"recorded_at"`
	Holder     string `json:"holder"`
}

// The verdicts `judge` answers, a closed vocabulary the role reads strictly. Every one
// but older and unreadable lets the converge go on.
const (
	inventoryNone              = "none"
	inventoryUnsupplied        = "unsupplied"
	inventoryNewer             = "newer"
	inventoryEqual             = "equal"
	inventoryOlder             = "older"
	inventoryOlderAllowed      = "older-allowed"
	inventoryUnreadable        = "unreadable"
	inventoryUnreadableAllowed = "unreadable-allowed"
	inventoryRecorded          = "recorded"
	// inventoryUnchanged is a record that already says this revision and commit, which
	// is left as it is.
	inventoryUnchanged = "unchanged"
	// inventoryDeferred is a guard a controller's retirement holds (its transition
	// marker), under which nothing is recorded: a retirement holds its host to the
	// files it started with.
	inventoryDeferred = "deferred"
)

// inventoryAnswer is the one JSON object `judge` and `record` print.
type inventoryAnswer struct {
	Schema   int              `json:"schema"`
	Verdict  string           `json:"verdict"`
	Revision int64            `json:"revision"`
	Commit   string           `json:"commit,omitempty"`
	Recorded *inventoryRecord `json:"recorded"`
	Reason   string           `json:"reason,omitempty"`
}

// errInventoryRefused is a converge whose inventory is older than the host's, or whose
// host's record cannot be read, without the override.
var errInventoryRefused = errors.New("the inventory is refused on this host")

var inventoryCommitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// cmdGuardInventory is `billet converge-guard inventory`.
func cmdGuardInventory(env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: billet converge-guard inventory judge|record")
	}

	switch args[0] {
	case "judge":
		return cmdInventoryJudge(env, args[1:])
	case "record":
		return cmdInventoryRecord(env, args[1:])
	}

	return fmt.Errorf("unknown converge-guard inventory command %q; try judge or record", args[0])
}

// inventoryFlags are the flags both commands read: the revision and commit this
// converge applies, and the operator's override.
type inventoryFlags struct {
	revision   *int64
	commit     *string
	allowOlder *bool
}

func addInventoryFlags(flags *flag.FlagSet) inventoryFlags {
	return inventoryFlags{
		revision: flags.Int64("revision", 0, "the inventory's revision, its commit's committer time in Unix "+
			"seconds; 0 or absent is none supplied"),
		commit: flags.String("commit", "", "the inventory's commit, 40 or 64 lower-case hex digits, when known"),
		allowOlder: flags.Bool("allow-older", false, "converge an inventory older than the one this host last "+
			"applied, or over a record that cannot be read: a rollback, said on purpose"),
	}
}

func (f inventoryFlags) check() error {
	switch {
	case *f.revision < 0:
		return fmt.Errorf("--revision %d is no revision; it is a commit's time in Unix seconds", *f.revision)
	case *f.commit != "" && !inventoryCommitPattern.MatchString(*f.commit):
		return errors.New("--commit is not a commit id of 40 or 64 lower-case hex digits")
	case *f.commit != "" && *f.revision == 0:
		return errors.New("--commit names the commit of a --revision, and there is none")
	}

	return nil
}

// cmdInventoryJudge answers whether this converge's inventory may be applied here,
// reading the record without a lock and creating nothing.
func cmdInventoryJudge(env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet converge-guard inventory judge", env.Stdout)
	f := addInventoryFlags(flags)

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if err := f.check(); err != nil {
		return err
	}

	rec, ok, readErr := readInventory()

	answer := judgeInventory(*f.revision, rec, ok, readErr, *f.allowOlder)
	answer.Commit = *f.commit

	if err := printInventoryAnswer(env, answer); err != nil {
		return err
	}

	if answer.Verdict == inventoryOlder || answer.Verdict == inventoryUnreadable {
		return fmt.Errorf("%w: %s", errInventoryRefused, answer.Reason)
	}

	return nil
}

// judgeInventory is the judgement: a record that cannot be read first, whatever was
// supplied, since it may be the one that says this inventory is older; then none
// supplied; then the record's absence; then the order of the two revisions.
func judgeInventory(revision int64, rec inventoryRecord, ok bool, readErr error, allowOlder bool) inventoryAnswer {
	answer := inventoryAnswer{Schema: inventorySchema, Revision: revision}

	if ok {
		answer.Recorded = &rec
	}

	switch {
	case readErr != nil && allowOlder:
		answer.Verdict = inventoryUnreadableAllowed
		answer.Reason = fmt.Sprintf("the record of the inventory this host applied cannot be read (%v); "+
			"converging past it, as --allow-older says", readErr)
	case readErr != nil:
		answer.Verdict = inventoryUnreadable
		answer.Reason = fmt.Sprintf("the record of the inventory this host applied cannot be read (%v), so "+
			"whether this inventory is older cannot be told; fix or remove %s, or converge with "+
			"billet_inventory_allow_older=true", readErr, filepath.Join(upgradeRoot, inventoryRecordName))
	case revision == 0:
		answer.Verdict = inventoryUnsupplied
		answer.Reason = "this converge names no inventory revision, so it is not held to the one this host " +
			"last applied and records none"
	case !ok:
		answer.Verdict = inventoryNone
	case revision > rec.Revision:
		answer.Verdict = inventoryNewer
	case revision == rec.Revision:
		answer.Verdict = inventoryEqual
	case allowOlder:
		answer.Verdict = inventoryOlderAllowed
		answer.Reason = fmt.Sprintf("this inventory (revision %d) is older than the one this host last applied "+
			"(revision %d%s, recorded %s by %s); converging it, as --allow-older says", revision, rec.Revision,
			commitSuffix(rec.Commit), rec.RecordedAt, rec.Holder)
	default:
		answer.Verdict = inventoryOlder
		answer.Reason = fmt.Sprintf("this inventory (revision %d) is older than the one this host last applied "+
			"(revision %d%s, recorded %s by %s); converge a newer checkout, or say "+
			"billet_inventory_allow_older=true to roll the host back on purpose", revision, rec.Revision,
			commitSuffix(rec.Commit), rec.RecordedAt, rec.Holder)
	}

	return answer
}

func commitSuffix(commit string) string {
	if commit == "" {
		return ""
	}

	return ", commit " + commit
}

// cmdInventoryRecord records the inventory this converge applied, under the
// transaction lock and only for the converge holding the guard.
func cmdInventoryRecord(env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet converge-guard inventory record", env.Stdout)
	f := addInventoryFlags(flags)
	expectID := flags.String("expect-id", "", "the id of the guard this converge holds")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if err := f.check(); err != nil {
		return err
	}

	switch {
	case *f.revision == 0:
		return errors.New("--revision is required: a converge that names none records none")
	case !guardHex32.MatchString(*expectID):
		return errors.New("--expect-id is required, the 32-hex id of the guard this converge holds")
	}

	root, err := prepareUpgradeRoot()
	if err != nil {
		return err
	}

	defer root.close()

	shape, err := classifyClaimAt(root.dir)
	if err != nil {
		return err
	}

	switch {
	case shape.Kind != claimGuard:
		return fmt.Errorf("the inventory is recorded only by the converge holding this host's guard, and %s", shape)
	case shape.RecordErr != "":
		return fmt.Errorf("the guard's record cannot be read (%s), so whether this converge holds it cannot be told",
			shape.RecordErr)
	case shape.Guard.ID != *expectID:
		return fmt.Errorf("the guard is %s's (id %s), not this converge's (id %s)", shape.Guard.Holder,
			shape.Guard.ID, *expectID)
	case shape.Guard.Transition != nil:
		return printInventoryAnswer(env, inventoryAnswer{Schema: inventorySchema, Verdict: inventoryDeferred,
			Revision: *f.revision, Commit: *f.commit, Reason: "a controller's retirement holds this guard, and " +
				"nothing is recorded under it"})
	}

	// THE RECORD JUDGED AGAIN UNDER THE LOCK: the converge was judged before it changed
	// anything, and nothing has changed the record since but a converge this guard
	// excluded; a judgement that refuses now records nothing.
	current, ok, readErr := readInventoryAt(root.dir)

	answer := judgeInventory(*f.revision, current, ok, readErr, *f.allowOlder)
	if answer.Verdict == inventoryOlder || answer.Verdict == inventoryUnreadable {
		if err := printInventoryAnswer(env, answer); err != nil {
			return err
		}

		return fmt.Errorf("%w: %s", errInventoryRefused, answer.Reason)
	}

	// A RECORD THAT ALREADY SAYS IT is left as it is, its time and holder the first
	// converge's: a converge of the same inventory again changes nothing on the host, and one
	// naming no commit never drops the one recorded.
	if ok && current.Revision == *f.revision && (*f.commit == "" || current.Commit == *f.commit) {
		return printInventoryAnswer(env, inventoryAnswer{Schema: inventorySchema, Verdict: inventoryUnchanged,
			Revision: current.Revision, Commit: current.Commit, Recorded: &current})
	}

	rec := inventoryRecord{Schema: inventorySchema, Revision: *f.revision, Commit: *f.commit,
		RecordedAt: guardNow().UTC().Format(time.RFC3339), Holder: shape.Guard.Holder}

	if err := writeInventoryAt(root.dir, rec); err != nil {
		return err
	}

	return printInventoryAnswer(env, inventoryAnswer{Schema: inventorySchema, Verdict: inventoryRecorded,
		Revision: rec.Revision, Commit: rec.Commit, Recorded: &rec})
}

func printInventoryAnswer(env cli.Env, answer inventoryAnswer) error {
	body, err := json.Marshal(answer)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(env.Stdout, string(body))

	return err
}

// readInventory reads the record without a lock, the root opened by its name and
// never through a link: a root that does not exist holds no record, and one that
// cannot be opened is could-not-tell.
func readInventory() (inventoryRecord, bool, error) {
	root, err := os.OpenFile(upgradeRoot, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return inventoryRecord{}, false, nil
	case err != nil:
		return inventoryRecord{}, false, fmt.Errorf("open %s: %w", upgradeRoot, err)
	}

	defer func() { _ = root.Close() }()

	return readInventoryAt(root)
}

// readInventoryAt reads the record through the root's descriptor: opened identity
// first, required regular and inside the trust boundary on the descriptor read,
// bounded, and decoded strictly, so a record another account could write, a member
// billet never writes or a second value is one that cannot be read, never none.
func readInventoryAt(root *os.File) (inventoryRecord, bool, error) {
	path := filepath.Join(root.Name(), inventoryRecordName)

	f, info, err := regularfile.OpenAt(root, inventoryRecordName)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return inventoryRecord{}, false, nil
	case err != nil:
		return inventoryRecord{}, false, fmt.Errorf("open %s: %w", path, err)
	}

	defer func() { _ = f.Close() }()

	if err := requireTrustedFile(path, info); err != nil {
		return inventoryRecord{}, false, err
	}

	body, err := regularfile.ReadAllLimited(f, path, maxInventoryBytes)
	if err != nil {
		return inventoryRecord{}, false, err
	}

	rec, err := decodeInventory(body)
	if err != nil {
		return inventoryRecord{}, false, fmt.Errorf("%s: %w", path, err)
	}

	return rec, true, nil
}

// decodeInventory reads one record, every member as billet writes it.
func decodeInventory(body []byte) (inventoryRecord, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	var rec inventoryRecord
	if err := dec.Decode(&rec); err != nil {
		return inventoryRecord{}, fmt.Errorf("not a record of an applied inventory: %w", err)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return inventoryRecord{}, errors.New("not a record of an applied inventory: more follows the record")
	}

	switch {
	case rec.Schema != inventorySchema:
		return inventoryRecord{}, fmt.Errorf("a record of schema %d, not %d", rec.Schema, inventorySchema)
	case rec.Revision <= 0:
		return inventoryRecord{}, fmt.Errorf("a record of revision %d, which is no revision", rec.Revision)
	case rec.Commit != "" && !inventoryCommitPattern.MatchString(rec.Commit):
		return inventoryRecord{}, errors.New("a record whose commit is not a commit id")
	case checkHolder(rec.Holder) != nil:
		return inventoryRecord{}, errors.New("a record whose holder is not a name")
	}

	if _, err := time.Parse(time.RFC3339, rec.RecordedAt); err != nil {
		return inventoryRecord{}, errors.New("a record whose time is not a time")
	}

	return rec, nil
}

// writeInventoryAt installs the record relative to the root's descriptor: a temporary
// created exclusively (one a crash left, inside the trust boundary and of one link, is
// removed by its name first), written, flushed, renamed over the record, and the root
// flushed, so a crash leaves the old record or the new, never neither.
func writeInventoryAt(root *os.File, rec inventoryRecord) error {
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the inventory record: %w", err)
	}

	body = append(body, '\n')

	f, err := openInventoryTmpAt(root)
	if err != nil {
		return err
	}

	defer func() { _ = f.Close() }()

	if _, err := f.Write(body); err != nil {
		return fmt.Errorf("write the inventory record: %w", err)
	}

	if err := guardSync(f); err != nil {
		return fmt.Errorf("flush the inventory record: %w", err)
	}

	if err := unix.Renameat(int(root.Fd()), inventoryTmpName, int(root.Fd()), inventoryRecordName); err != nil {
		return fmt.Errorf("publish the inventory record: %w", err)
	}

	return syncDirFD(root)
}

// openInventoryTmpAt creates the temporary exclusively relative to the root; one a
// crash left is judged on an identity descriptor (a regular file inside the trust
// boundary with one name) and removed by its name before the fresh one is made.
func openInventoryTmpAt(root *os.File) (*os.File, error) {
	tmp := filepath.Join(root.Name(), inventoryTmpName)
	flags := unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_NOFOLLOW | unix.O_CLOEXEC

	fd, err := unix.Openat(int(root.Fd()), inventoryTmpName, flags, 0o600)
	if err == nil {
		return os.NewFile(uintptr(fd), tmp), nil
	}

	if !errors.Is(err, unix.EEXIST) {
		return nil, fmt.Errorf("create %s: %w", tmp, err)
	}

	stale, info, err := regularfile.OpenAt(root, inventoryTmpName)
	if err != nil {
		return nil, fmt.Errorf("examine %s a crash left: %w", tmp, err)
	}

	defer func() { _ = stale.Close() }()

	if err := requireTrustedFile(tmp, info); err != nil {
		return nil, err
	}

	if links := linkCountOf(info); links != 1 {
		return nil, fmt.Errorf("%w: %s has %d names", errTrustBoundary, tmp, links)
	}

	if err := unix.Unlinkat(int(root.Fd()), inventoryTmpName, 0); err != nil {
		return nil, fmt.Errorf("remove %s a crash left: %w", tmp, err)
	}

	fd, err = unix.Openat(int(root.Fd()), inventoryTmpName, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", tmp, err)
	}

	return os.NewFile(uintptr(fd), tmp), nil
}

// inspectInventory is `billet release inspect`'s account of the inventory this host
// last applied: the record, null for none, unknown for one that cannot be read.
func inspectInventory() maybe {
	rec, ok, err := readInventory()

	switch {
	case err != nil:
		return unknown(err.Error())
	case !ok:
		return known(nil)
	}

	return known(rec)
}

// checkInventory is `billet check`'s line for the inventory this host last applied: a
// record is informational, none says nothing, and one that cannot be read is a warning,
// since the next converge is refused over it.
func checkInventory(env cli.Env) {
	rec, ok, err := readInventory()

	switch {
	// AN ACCOUNT THE ROOT KEEPS OUT says so: what the converge's billet, as root, reads
	// there is not this account's to tell.
	case errors.Is(err, fs.ErrPermission):
		fmt.Fprintf(env.Stdout, "inventory the record of what this host applied cannot be read by this account (%v); "+
			"run billet check as root to see it\n", err)
	case err != nil:
		fmt.Fprintf(env.Stdout, "inventory WARNING: the record of the inventory this host applied cannot be read "+
			"(%v); the next converge refuses unless billet_inventory_allow_older=true\n", err)
	case ok:
		fmt.Fprintf(env.Stdout, "inventory revision %d%s applied, recorded %s by %s\n", rec.Revision,
			commitSuffix(rec.Commit), rec.RecordedAt, rec.Holder)
	}
}
