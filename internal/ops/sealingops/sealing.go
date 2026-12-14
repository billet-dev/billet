package sealingops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/claimrecord"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostauthority"
	"github.com/billet-dev/billet/internal/retirement"
	"github.com/billet-dev/billet/internal/sealing"
)

// Package sealingops is `billet sealing`: the custody of the keys that seal what
// billet keeps at rest on someone's behalf (#1024). A local key-encryption key is a
// file under the identity directory, the ledger names it by id and fingerprint, and
// the two never travel in one archive.
//
// cmd/billet dispatches to it and nothing else imports it.

// Run is `billet sealing`.
func Run(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || args[0] != "key" {
		return errors.New("usage: billet sealing key status|init|rotate|retire|export|import")
	}

	return sealingKey(ctx, env, args[1:])
}

func sealingKey(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: billet sealing key status|init|rotate|retire|export|import")
	}

	switch args[0] {
	case "status":
		return keyStatus(ctx, env, args[1:])
	case "init":
		return keyInit(ctx, env, args[1:])
	case "rotate":
		return keyRotate(ctx, env, args[1:])
	case "retire":
		return keyRetire(ctx, env, args[1:])
	case "export":
		return keyExport(ctx, env, args[1:])
	case "import":
		return keyImport(ctx, env, args[1:])
	}

	return fmt.Errorf("unknown sealing key command %q; try status, init, rotate, retire, export or import", args[0])
}

// keyConfig is the configuration a key command acts for, refused, for a command that
// writes or reads key files, where the keys are not kept as files: a key held in AWS
// KMS is the answer there, and a command about one is not refused.
func keyConfig(cfgPath string, files bool) (*config.Config, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}

	if cfg.Server == nil {
		return nil, errors.New("sealing keys are the control plane's, and this config has no server section")
	}

	if files {
		if err := app.SealingKeysHere(cfg); err != nil {
			return nil, err
		}
	}

	return cfg, nil
}

// keyDeployment is the deployment whose identity directory this is, peeked and
// never minted: a key command does not commission a host.
func keyDeployment(cfg *config.Config) (string, error) { return app.SealingDeployment(cfg) }

// withKeys runs fn under the identity directory's exclusion, taken before the
// directory is first read, with the deployment read and the ledger opened under it,
// and hands back to the service account every key file fn touched, a failure's
// included.
func withKeys(ctx context.Context, env cli.Env, cfgPath string, touchesKeyFiles bool,
	fn func(cfg *config.Config, deployment string, a *alloc.Allocator) (touched []string, err error),
) error {
	cfg, err := keyConfig(cfgPath, touchesKeyFiles)
	if err != nil {
		return err
	}

	// THE EXCLUSION BEFORE THE FIRST ACCESS, the identity's read included: a
	// deployment read before it could be another one's by the time the lock is held.
	acc, err := hostauthority.Open(ctx, cfg.Server.IdentityDir, hostauthority.Intent{Wait: hostauthority.Wait})
	if err != nil {
		return err
	}

	defer func() {
		if rerr := acc.Release(); rerr != nil {
			fmt.Fprintf(env.Stdout, "warn     could not release the authority exclusion: %v\n", rerr)
		}
	}()

	deployment, err := keyDeployment(cfg)
	if err != nil {
		return err
	}

	a, _, closeDB, err := app.OpenOperatorWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	touched, err := fn(cfg, deployment, a)

	// WHERE KEY FILES ARE REFUSED NOTHING IS HANDED BACK: nothing here wrote one, and
	// a key directory left behind is not this deployment's to give away.
	if app.SealingKeysHere(cfg) != nil {
		return err
	}

	dirs, files := app.SealingKeyArtefacts(cfg.Server.IdentityDir, touched)

	switch herr := acc.HandBackNamed(dirs, files); {
	case errors.Is(herr, hostauthority.ErrNotHandedBack):
		fmt.Fprintf(env.Stdout, "WARN     %v: the key files are readable by root alone\n", herr)
	case herr != nil:
		err = errors.Join(err, herr)
	}

	return err
}

func keyStatus(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sealing key status", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := keyConfig(*cfgPath, false)
	if err != nil {
		return err
	}

	// AN OBSERVER: no exclusion, nothing created.
	deployment, err := keyDeployment(cfg)
	if err != nil {
		return err
	}

	a, closeDB, err := app.OpenReportWith(ctx, cfg)
	if err != nil {
		return err
	}

	// THE KEYS AND WHAT WAITS ON THEM IN ONE READ, then the ledger closed before KMS is
	// asked anything.
	keys, dangling, err := a.SealingKeysInUse(ctx)
	closeDB()

	if err != nil {
		return err
	}

	// EACH KEY'S FINDING IS SAID EVEN WHEN THE KEY DIRECTORY COULD NOT BE LISTED: the
	// listing only finds files the ledger does not name, so it is said and decides
	// nothing.
	report, listErr := app.CompareSealingKeys(keys, cfg.Server.IdentityDir, deployment, app.SealingKeysHere(cfg))
	report.Dangling = dangling
	app.ProbeRemoteSealingKeys(ctx, deployment, &report)

	printKeyReport(env.Stdout, report, sealing.Dir(cfg.Server.IdentityDir))

	if listErr != nil {
		fmt.Fprintf(env.Stdout, "could not list this host's key files beside the ledger's: %v\n", listErr)
	}

	return keyVerdict(report)
}

// keyVerdict fails a report in which a key values wait on (the current key, or one a
// data key is wrapped under, whatever its state) is proved unusable here or could not
// be checked, and says which; and one whose data keys name a key the ledger does not
// register at all.
func keyVerdict(report app.SealingKeysReport) error {
	if len(report.Dangling) > 0 {
		return fmt.Errorf("the ledger wraps data keys under %d keys it does not register (%s): nothing sealed under "+
			"them opens anywhere", len(report.Dangling), strings.Join(report.Dangling, ", "))
	}

	var proved, unknown int

	blocking := report.Blocking()
	for i := range blocking {
		if app.ProvedUnusable(blocking[i].Held) {
			proved++
		} else {
			unknown++
		}
	}

	switch {
	case proved > 0:
		return fmt.Errorf("%d of the ledger's keys that values are sealed under cannot be opened on this host as "+
			"the ledger recorded them (and %d could not be asked): import a key file with `billet sealing key import "+
			"--from <archive>`, and give this host's AWS credentials the use of a key held in KMS", proved, unknown)
	case unknown > 0:
		return fmt.Errorf("whether %d of the ledger's keys that values are sealed under open on this host is not "+
			"known: a key file could not be read, or KMS could not be asked", unknown)
	}

	return nil
}

// heldWords says what this host holds of a registered key.
func heldWords(held error, dir string) string {
	switch {
	case held == nil:
		return "held"
	case errors.Is(held, sealing.ErrKeyAbsent):
		return "ABSENT: no file under " + dir + " holds it"
	case errors.Is(held, sealing.ErrKeyMismatch):
		return "WRONG KEY: the file under its name is not the key the ledger recorded"
	case errors.Is(held, app.ErrSealingKeysNotHere):
		return "REFUSED: the store identity backend keeps no key files"
	default:
		return "UNREADABLE: " + held.Error()
	}
}

func printKeyReport(out io.Writer, report app.SealingKeysReport, dir string) {
	if len(report.Keys) == 0 {
		fmt.Fprintf(out, "The ledger names no sealing key yet; `billet sealing key init` makes the first.\n")
	}

	for i := range report.Keys {
		k := &report.Keys[i]

		held := heldWords(k.Held, dir)
		if k.Remote {
			held = remoteWords(k.Held, k.Probed, app.WaitedOn(k.Key), k.Key.Ref)
		}

		fmt.Fprintf(out, "key %s  %-8s  made %s by %s  %s\n", k.Key.ID, k.Key.State, k.Key.CreatedAt,
			dash(k.Key.CreatedBy), held)
	}

	for _, id := range report.Unnamed {
		fmt.Fprintf(out, "file %s  named by no row of this ledger (a mint that lost a race, or another ledger's); "+
			"left where it is\n", id)
	}
}

// remoteWords says what this host can do with a key held in AWS KMS, as a probe
// answered; a key values do not wait on (waited false) is never asked.
func remoteWords(held error, probed, waited bool, ref string) string {
	switch {
	case !probed && !waited:
		return "held in AWS KMS as " + ref + "; retired and wraps nothing, so not asked"
	case !probed:
		return "held in AWS KMS as " + ref + "; not asked here"
	case held == nil:
		return "held in AWS KMS as " + ref + ", and answers from this host"
	case errors.Is(held, sealing.ErrKeyUnusable):
		return "held in AWS KMS as " + ref + ", which REFUSES to use it (disabled, pending deletion or gone): " +
			held.Error()
	case errors.Is(held, sealing.ErrWrongKey):
		return "held in AWS KMS as " + ref + ", which did not open the data key it made: " + held.Error()
	default:
		return "held in AWS KMS as " + ref + ", and COULD NOT BE ASKED from this host, so whether it opens here is " +
			"not known: " + held.Error()
	}
}

// refuseKeyFile refuses an act on key id when it is a key file and the store identity
// backend keeps none.
func refuseKeyFile(ctx context.Context, cfg *config.Config, a *alloc.Allocator, id string) error {
	why := app.SealingKeysHere(cfg)
	if why == nil {
		return nil
	}

	keys, err := a.SealingKeys(ctx)
	if err != nil {
		return err
	}

	for i := range keys {
		if keys[i].ID == id && keys[i].Provider == alloc.SealingLocal {
			return fmt.Errorf("key %s is a key file: %w", id, why)
		}
	}

	return nil
}

// claimRecordDir is where the controller's claim record is read; a test points it at a
// directory of its own.
var claimRecordDir = claimrecord.Dir

// notTheControllerUsage is the override's help.
const notTheControllerUsage = "make the key file on this host though it is not proved to hold the controller " +
	"claim (no running controller here recorded it); the key then exists on this host alone until it is exported " +
	"and imported on every other controller"

// claimFence holds a key file made on this host to the controller claim (#1530): a key
// made on a standby of a PostgreSQL ledger exists there alone, and every other controller
// opens nothing sealed under it. The proof is the record this host's running controller
// wrote when it claimed (claimrecord), its process proved still running, at the epoch
// the ledger holds now; the key's write reads the claim again in its own transaction.
// A record that proves nothing is could-not-tell, which refuses unless the operator
// passes --not-the-controller; a proved record of a standby (which the server writes
// while it waits for the claim), or of an epoch the ledger has moved past, refuses
// whatever the flag says. A SQLite ledger has one controller and is not asked.
func claimFence(ctx context.Context, out io.Writer, cfg *config.Config, deployment string, a *alloc.Allocator,
	notTheController bool, dir string,
) ([]alloc.SealingWriteOption, error) {
	if cfg.Server.LedgerBackend() != config.StatePostgres {
		return nil, nil
	}

	record, err := claimrecord.Read(dir)
	if err == nil && record.Deployment != deployment {
		err = fmt.Errorf("%w: its record is deployment %s's, not %s's", claimrecord.ErrNotProved,
			record.Deployment, deployment)
	}

	if err == nil {
		err = claimrecord.Prove(record)
	}

	if err != nil {
		held := heldBy(ctx, a)
		if !notTheController {
			return nil, fmt.Errorf("whether this host holds the controller claim could not be told (%w)%s. A key "+
				"file made on a standby exists there alone, and no other controller opens what is sealed under it: "+
				"run this on the host whose billet server holds the claim, or, only if this host is that one, pass "+
				"--not-the-controller to make it here anyway", err, held)
		}

		fmt.Fprintf(out, "WARN     whether this host holds the controller claim could not be told (%v)%s; the key is "+
			"made here anyway (--not-the-controller)\n", err, held)

		return nil, nil
	}

	// A PROVED STANDBY IS NO CONTROLLER, whatever the flag says.
	if record.Standby {
		return nil, fmt.Errorf("%w: this host's billet server (%s) is a standby%s; run this on the host whose billet "+
			"server holds the claim", alloc.ErrNotTheController, claimrecord.Describe(record), heldBy(ctx, a))
	}

	// BEFORE ANY KEY FILE IS WRITTEN, a claim another host holds now refuses; the write
	// itself is held to the record's epoch, read again in its own transaction.
	holder, epoch, err := a.ControllerClaim(ctx)
	if err != nil {
		return nil, err
	}

	switch {
	case holder == "" && epoch == 0:
		return nil, fmt.Errorf("%w: the ledger records no controller claim now, and this host's controller (%s) "+
			"recorded epoch %d", alloc.ErrNotTheController, claimrecord.Describe(record), record.Epoch)
	case epoch != record.Epoch:
		return nil, fmt.Errorf("%w: %s holds it at epoch %d, and this host's controller (%s) recorded epoch %d; "+
			"run this on the host whose billet server holds the claim", alloc.ErrNotTheController, holder, epoch,
			claimrecord.Describe(record), record.Epoch)
	}

	return []alloc.SealingWriteOption{alloc.AtControllerEpoch(record.Epoch)}, nil
}

// heldBy is who the ledger says holds the controller claim, as a clause, or nothing
// when it cannot be read or names none: said to help an operator find the host, never
// decided on.
func heldBy(ctx context.Context, a *alloc.Allocator) string {
	holder, epoch, err := a.ControllerClaim(ctx)
	if err != nil || holder == "" {
		return ""
	}

	return fmt.Sprintf("; the ledger says %s holds the claim, at epoch %d", holder, epoch)
}

// onlyHere is said after a key is made: until it is exported, this host holds the
// only copy, and every other controller of the deployment opens nothing sealed
// under it.
func onlyHere(out io.Writer, id string) {
	fmt.Fprintf(out, "Key %s exists on this host only. Export it now, apart from the ledger's backups, and import it "+
		"on every other controller of this deployment: `billet sealing key export --to <dir>`. Until "+
		"then no backup of the ledger, and no other controller, opens a value sealed under it.\n", id)
}

func keyInit(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sealing key init", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")
	kms := fs.String("kms", "", "the ARN of a symmetric AWS KMS key to hold the first key in, in place of a file "+
		"under the identity directory")
	notTheController := fs.Bool("not-the-controller", false, notTheControllerUsage)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return withKeys(ctx, env, *cfgPath, *kms == "", func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		if *kms != "" {
			// A CURRENT KEY FILE IS NEVER READ UNDER THE STORE IDENTITY BACKEND.
			id, minted, err := app.MintKMSSealingKey(ctx, a, cfg.Server.IdentityDir, deployment, *kms,
				operatorName(*by), app.SealingKeysHere(cfg))
			if err != nil {
				return nil, err
			}

			if !minted {
				fmt.Fprintf(env.Stdout, "The ledger's current sealing key is already %s, and this host can use it; "+
					"nothing was made.\n", id)

				return nil, nil
			}

			fmt.Fprintf(env.Stdout, "Named sealing key %s, held in AWS KMS as %s, current in the ledger. It is no file "+
				"here, so no key archive carries it: every controller uses it with its own AWS credentials.\n", id, *kms)

			return nil, nil
		}

		return initKeyFile(ctx, env.Stdout, cfg, deployment, a, operatorName(*by), *notTheController)
	})
}

// mintSealingKey and rotateSealingKey are internal/app's, variables so a test can see
// what the key's write was held to.
var (
	mintSealingKey   = app.MintSealingKey
	rotateSealingKey = app.RotateSealingKey
)

// initKeyFile makes the ledger's first key as a file on this host, held to the
// controller claim (claimFence); a key already current is answered and nothing is made,
// wherever this runs, so only a key about to be made is held to the claim.
func initKeyFile(ctx context.Context, out io.Writer, cfg *config.Config, deployment string, a *alloc.Allocator,
	by string, notTheController bool,
) ([]string, error) {
	if err := refuseOnRetiringHost(); err != nil {
		return nil, err
	}

	var fence []alloc.SealingWriteOption

	switch _, err := a.CurrentSealingKey(ctx); {
	case errors.Is(err, alloc.ErrNoSealingKey):
		if fence, err = claimFence(ctx, out, cfg, deployment, a, notTheController, claimRecordDir); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case cfg.Server.LedgerBackend() == config.StatePostgres:
		// A KEY IS CURRENT, so the mint answers it and writes nothing; held to no claim,
		// a registration this read did not foresee is refused by the write itself.
		fence = []alloc.SealingWriteOption{alloc.AtControllerEpoch(0)}
	}

	id, minted, wrote, err := mintSealingKey(ctx, a, cfg.Server.IdentityDir, deployment, by, fence...)
	if err != nil {
		return wrote, err
	}

	if !minted {
		fmt.Fprintf(out, "The ledger's current sealing key is already %s, and this host holds it; nothing was made.\n",
			id)

		return wrote, nil
	}

	fmt.Fprintf(out, "Made sealing key %s under %s and named it current in the ledger.\n", id,
		sealing.Dir(cfg.Server.IdentityDir))
	onlyHere(out, id)

	return wrote, nil
}

// rotateKeyFile makes a new key file on this host current, held to the controller claim
// (claimFence), and re-wraps every data key under it.
func rotateKeyFile(ctx context.Context, out io.Writer, cfg *config.Config, deployment string, a *alloc.Allocator,
	by string, notTheController bool,
) ([]string, error) {
	if err := refuseOnRetiringHost(); err != nil {
		return nil, err
	}

	fence, err := claimFence(ctx, out, cfg, deployment, a, notTheController, claimRecordDir)
	if err != nil {
		return nil, err
	}

	id, n, wrote, err := rotateSealingKey(ctx, a, app.SealingRing(ctx, cfg, deployment, a), cfg.Server.IdentityDir, by,
		fence...)
	if err != nil {
		return wrote, err
	}

	fmt.Fprintf(out, "Sealing key %s is current; %d data keys were re-wrapped under it, and nothing sealed was "+
		"touched. A rotation does not replace the data keys: it is no remedy for a key that leaked with a copy of the "+
		"ledger.\n", id, n)
	onlyHere(out, id)

	return wrote, nil
}

func keyRotate(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sealing key rotate", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")
	kms := fs.String("kms", "", "the ARN of a symmetric AWS KMS key to rotate to, in place of a new key file")
	notTheController := fs.Bool("not-the-controller", false, notTheControllerUsage)

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	return withKeys(ctx, env, *cfgPath, *kms == "", func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		if *kms != "" {
			id, n, err := app.RotateToKMSSealingKey(ctx, a, app.SealingRing(ctx, cfg, deployment, a),
				cfg.Server.IdentityDir, *kms, operatorName(*by), app.SealingKeysHere(cfg))
			if err != nil {
				return nil, err
			}

			fmt.Fprintf(env.Stdout, "Sealing key %s, held in AWS KMS as %s, is current; %d data keys were re-wrapped "+
				"under it, and nothing sealed was touched.\n", id, *kms, n)

			return nil, nil
		}

		return rotateKeyFile(ctx, env.Stdout, cfg, deployment, a, operatorName(*by), *notTheController)
	})
}

func keyRetire(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sealing key retire", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	by := fs.String("by", "", "who is asking, recorded in the audit record")

	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	}

	if err := sealing.CheckID(id); err != nil {
		return fmt.Errorf("usage: billet sealing key retire <key> [--by NAME]: %w", err)
	}

	return withKeys(ctx, env, *cfgPath, false, func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		// A KEY FILE IS NEVER RETIRED UNDER THE STORE IDENTITY BACKEND, which keeps none:
		// its file is not this deployment's to move. A key in KMS is retired by the
		// ledger's proof alone, under either backend.
		if err := refuseKeyFile(ctx, cfg, a, id); err != nil {
			return nil, err
		}

		// NO FILE IS NAMED FOR HAND-BACK: a retirement moves a key by a hard link, which
		// keeps its owner, and the directory it may make is handed back with the others.
		moved, err := app.RetireSealingKey(ctx, a, cfg.Server.IdentityDir, deployment, id, operatorName(*by))
		if err != nil {
			return nil, err
		}

		if !moved {
			fmt.Fprintf(env.Stdout, "Retired sealing key %s: the ledger proved no data key is wrapped under it, and "+
				"no file of it is here to move.\n", id)

			return nil, nil
		}

		fmt.Fprintf(env.Stdout, "Retired sealing key %s: the ledger proved no data key is wrapped under it, and its "+
			"file is moved aside under %s, never deleted.\n", id,
			filepath.Join(sealing.Dir(cfg.Server.IdentityDir), sealing.RetiredName))

		return nil, nil
	})
}

func keyExport(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sealing key export", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	to := fs.String("to", "", "the directory to write the key archive under (created 0700 if absent)")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *to == "" {
		return errors.New("billet sealing key export needs --to <dir>, somewhere other than the " +
			"ledger's backups")
	}

	cfg, err := keyConfig(*cfgPath, true)
	if err != nil {
		return err
	}

	parent, err := filepath.Abs(*to)
	if err != nil {
		return err
	}

	if err := app.CheckKeyArchiveDestination(parent, cfg.Server.IdentityDir, app.PackagedBackupDir); err != nil {
		return fmt.Errorf("--to: %w", err)
	}

	deployment, err := keyDeployment(cfg)
	if err != nil {
		return err
	}

	a, closeDB, err := app.OpenReportWith(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeDB()

	// WHAT EACH KEY WRAPS, read with the registry: an export requires every key a data
	// key still names, a retired one included, and refuses a ledger whose data keys
	// name a key it does not register.
	keys, dangling, err := a.SealingKeysInUse(ctx)
	if err != nil {
		return err
	}

	if len(dangling) > 0 {
		return fmt.Errorf("the ledger wraps data keys under %d keys it does not register (%s): no key archive can "+
			"hold what opens them", len(dangling), strings.Join(dangling, ", "))
	}

	path, written, missing, err := app.ArchiveSealingKeys(keys, cfg.Server.IdentityDir, deployment, parent,
		time.Now())

	switch {
	case err != nil:
		return err
	case path == "" && len(keys) > 0 && len(missing) == 0:
		fmt.Fprintf(env.Stdout, "No key archive is needed: every key the ledger names is held in AWS KMS, which every "+
			"controller uses with its own AWS credentials.\n")

		return nil
	case path == "" && len(missing) > 0:
		fmt.Fprintf(env.Stdout, "No key archive is needed: every key file the ledger names is retired, wraps nothing, "+
			"and is held by no file here (%s).\n", strings.Join(missing, ", "))

		return nil
	case path == "":
		return errors.New("the ledger names no sealing key, so there is nothing to export")
	case !written:
		fmt.Fprintf(env.Stdout, "%s already holds exactly these keys; nothing was written.\n", path)
	default:
		fmt.Fprintf(env.Stdout, "Wrote the key archive %s.\n", path)
	}

	for _, id := range missing {
		fmt.Fprintf(env.Stdout, "Retired key %s is held by no file here, and wraps nothing; it is not in the "+
			"archive.\n", id)
	}

	// WRITTEN BY ROOT, IT IS ROOT'S: a backup run as the service account into the same
	// directory then cannot read it, and refuses rather than trusting it by its name.
	if written && os.Geteuid() == 0 {
		fmt.Fprintf(env.Stdout, "WARN     %s is root's: a backup run as the service account cannot read it, so "+
			"keep it out of the directory the packaged backup archives keys into\n", path)
	}

	fmt.Fprintf(env.Stdout, "Keep it apart from the ledger's backups: an archive of the ledger and one of its "+
		"keys together open every value.\n")

	return nil
}

func keyImport(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet sealing key import", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	from := fs.String("from", "", "the key archive to import, as `key export` or `local backup` wrote it")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *from == "" {
		return errors.New("billet sealing key import needs --from <archive>")
	}

	return withKeys(ctx, env, *cfgPath, true, func(cfg *config.Config, deployment string, a *alloc.Allocator) (
		[]string, error,
	) {
		src, err := app.PhysicalPath(*from)
		if err != nil {
			return nil, err
		}

		archive, err := sealing.ReadArchive(src, deployment)
		if err != nil {
			return nil, err
		}

		ledger, err := app.LedgerKeys(ctx, a)
		if err != nil {
			return nil, err
		}

		got, err := app.ImportSealingKeys(cfg.Server.IdentityDir, deployment, archive, ledger)
		printImport(env.Stdout, got)

		if err != nil {
			return got.Touched(), err
		}

		report, err := app.ReadSealingKeys(ctx, a, cfg.Server.IdentityDir, deployment, nil)
		if err != nil {
			return got.Touched(), err
		}

		printKeyReport(env.Stdout, report, sealing.Dir(cfg.Server.IdentityDir))

		if blocking := report.Blocking(); len(blocking) > 0 {
			return got.Touched(), fmt.Errorf("%d of the ledger's keys that values are sealed under are still not "+
				"held here", len(blocking))
		}

		return got.Touched(), nil
	})
}

func printImport(out io.Writer, got sealing.ImportResult) {
	for _, id := range got.Installed {
		fmt.Fprintf(out, "imported sealing key %s\n", id)
	}

	for _, id := range got.Already {
		fmt.Fprintf(out, "sealing key %s was already here, byte for byte\n", id)
	}

	for _, id := range got.Unrecorded {
		fmt.Fprintf(out, "sealing key %s is not imported: the ledger names no such key\n", id)
	}
}

// operatorName is who an operator's key command is recorded as.
func operatorName(by string) string {
	if by = strings.TrimSpace(by); by != "" {
		return "operator " + by
	}

	return "operator"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

// retirementHere is whether this platform has the global exclusion a retirement needs: a
// variable so a test on a platform without it still reads the status.
var retirementHere = retirement.SupportedHere

// errRetiringHost refuses a key file made on a host a retirement is taking out of service.
var errRetiringHost = errors.New("this host is retiring")

// refuseOnRetiringHost refuses a key file made on a host whose retirement has written its
// intent (#1598), from the status it publishes beside the global lock: a key made between
// the intent and the stop would be in the retired archive alone, never on the survivor,
// since the request judged the survivor's keys before the intent and a continuation judges
// nothing again. Asked under the global lock every key command holds (withKeys), which the
// request also holds from that judgement through writing the intent and its status, so a
// key either exists before the judgement sees the host's files or meets the status here.
// What cannot be read refuses, as a host whose retirement could not be told; --not-the-
// controller does not lift it.
func refuseOnRetiringHost() error {
	// A PLATFORM WITHOUT THE GLOBAL EXCLUSION HAS NO RETIREMENT to publish a status, as the
	// authority's own admission reads it.
	if !retirementHere() {
		return nil
	}

	st, presence, err := retirement.ReadStatus()

	switch presence {
	case retirement.StatusAbsent:
		return nil
	case retirement.StatusPresent:
		return fmt.Errorf("%w: its retirement is at %s, so a key file made here now would be in the retired archive "+
			"alone and never on the survivor; make it on the survivor once its billet server holds the claim",
			errRetiringHost, st.Phase)
	default:
		return fmt.Errorf("whether this host is retiring could not be told (%w), so no key file is made here: a key "+
			"made on a retiring host is in the retired archive alone", err)
	}
}
