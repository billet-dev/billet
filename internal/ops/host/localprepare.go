package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/billet-dev/billet/internal/cli"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/initconfig"
	"github.com/billet-dev/billet/internal/lifeops"
	"github.com/billet-dev/billet/internal/retirement"
	"github.com/billet-dev/billet/internal/wirecert"
)

// hostPrepareAnswer is what `billet local prepare --json` prints: the published
// authority status the installer decides its starts and enables from, and what
// the bootstrap did.
type hostPrepareAnswer struct {
	Schema  int    `json:"schema"`
	Status  string `json:"status"`
	Closed  bool   `json:"closed"`
	Variant string `json:"variant,omitempty"`
	Created bool   `json:"created_identity_dir"`
	// IdentityDirAbsent says the configured identity directory is absent and
	// was LEFT absent, because a global lock or a status existed beside it: a
	// retired or damaged host, never a fresh one, and nothing the installer
	// runs afterwards may recreate it.
	IdentityDirAbsent bool     `json:"identity_dir_absent"`
	Repaired          []string `json:"repaired"`
	Account           string   `json:"account"`
	// UpdateTimers is what the configuration asks of billet-upgrade.timer and
	// billet-images-refresh.timer, which the package's postinstall acts on (#2222).
	UpdateTimers string `json:"update_timers"`
}

// The answers UpdateTimers gives: enable them (no configuration yet, or one that
// updates itself), disable them (one that says `release.automatic: false`, whose
// runs would do nothing), or leave them as they are (a configuration that could
// not be read, which says neither).
const (
	updateTimersEnable  = "enable"
	updateTimersDisable = "disable"
	updateTimersLeave   = "leave"
)

// updateTimersFor reads what the configuration at path asks of the update timers, from
// its release block alone: a host pinned before it is commissioned (the packaged
// template's App ids still zero, which a full load refuses) is pinned all the same. An
// absent configuration is a fresh install's, which billet's default updates; one that
// cannot be read, parsed, or whose release block is invalid is could-not-tell, and
// leaves the timers as they are.
func updateTimersFor(path string) string {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) { //nolint:gosec // G703: the operator's own --config path
		return updateTimersEnable
	} else if err != nil {
		return updateTimersLeave
	}

	data, err := os.ReadFile(path) //nolint:gosec // G304: the service configuration's own path, read by root
	if err != nil {
		return updateTimersLeave
	}

	cfg, err := config.ParseUnvalidated(path, data)
	if err != nil || len(config.ValidateRelease(cfg.Release)) > 0 {
		return updateTimersLeave
	}

	if !cfg.Release.AutomaticUpdates() {
		return updateTimersDisable
	}

	return updateTimersEnable
}

// newPrepareAnswer is what `billet local prepare --json` prints for a bootstrap's result.
func newPrepareAnswer(res retirement.BootstrapResult, acct string, cfgPath string) hostPrepareAnswer {
	ans := hostPrepareAnswer{
		Schema: 1, Status: "absent", Created: res.Created, IdentityDirAbsent: res.IdentityDirAbsent,
		Repaired: res.Repaired, Account: acct, UpdateTimers: updateTimersFor(cfgPath),
	}

	if res.Presence == retirement.StatusPresent {
		ans.Status = string(res.Status.Phase)
		ans.Closed = res.Status.Phase.Closed()
		ans.Variant = string(res.Status.Variant)
	}

	return ans
}

// cmdLocalPrepare moves a host onto the global authority exclusion, or repairs
// its metadata: the privileged bootstrap the package's postinstall, `local up`
// and the host role run. IT AUTHORISES NOTHING ELSE. A closed status (a retired
// controller) is published back to the caller, which then refuses whatever a
// closed authority forbids, and the record is restored either way.
//
// Linux only, root only. The account is the packaged one unless the caller
// names another (the role passes the account it validated); the identity
// directory is the configuration's server directory when a configuration
// exists, else the packaged default, so a fresh package install prepares the
// directory the server will use before any metadata exists beside it.
func cmdLocalPrepare(ctx context.Context, env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet local prepare", env.Stdout)
	cfgPath := addServiceConfigFlag(flags)
	account := flags.String("account", initconfig.ServiceGroup, "the service account the units run as")
	group := flags.String("group", "", "the service group (defaults to the account's name)")
	asJSON := flags.Bool("json", false, "print the answer as JSON")
	wait := flags.Duration("wait", time.Minute, "how long to wait for a lock another billet holds")
	backupWait := flags.Duration("backup-wait", retirement.BackupWait,
		"how long to wait in all while `billet local backup` holds the authority lock")

	if err := flags.Parse(args); err != nil {
		return err
	}

	if !retirement.Supported(cli.HostOS) {
		return fmt.Errorf("billet local prepare: the global authority exclusion is Linux's; a %s host keeps "+
			"the identity directory's own lock and needs no preparation", cli.HostOS)
	}

	if os.Geteuid() != 0 {
		return errors.New("billet local prepare: only root prepares a host (run it with sudo)")
	}

	if *group == "" {
		*group = *account
	}

	identityDir := serverIdentityDirForPrepare(*cfgPath)

	acct, err := lookupServiceAccount(*account, *group)
	if err != nil {
		return err
	}

	res, err := retirement.Bootstrap(ctx, retirement.BootstrapRequest{
		Account:     acct,
		IdentityDir: identityDir,
		InnerLock:   wirecert.AuthorityLockPath(identityDir),
		Wait:        *wait,
		BackupWait:  *backupWait,
		Waiting:     waitingOnBackup(env, "billet local prepare", *backupWait),
	})
	if err != nil {
		return fmt.Errorf("billet local prepare: %w", err)
	}

	ans := newPrepareAnswer(res, fmt.Sprintf("%s:%s", acct.User, acct.Group), *cfgPath)

	if *asJSON {
		enc := json.NewEncoder(env.Stdout)

		return enc.Encode(ans)
	}

	fmt.Fprintf(env.Stdout, "prepared %s for %s\n", identityDir, ans.Account)

	if res.Created {
		fmt.Fprintf(env.Stdout, "created  %s\n", identityDir)
	}

	if res.IdentityDirAbsent {
		fmt.Fprintf(env.Stdout, "absent   %s is absent beside existing authority metadata and was left so; a retirement "+
			"moved it or the host is damaged, and nothing here recreates it\n", identityDir)
	}

	for _, path := range res.Repaired {
		fmt.Fprintf(env.Stdout, "own      %s\n", path)
	}

	if ans.Closed {
		fmt.Fprintf(env.Stdout, "closed   this controller's authority is closed (retirement at %s); nothing here starts it\n", ans.Status)
	}

	return nil
}

// serverIdentityDirForPrepare is the server's identity directory: the
// configuration's when one loads, else the packaged default, because the
// package's postinstall runs before any configuration says anything true.
func serverIdentityDirForPrepare(cfgPath string) string {
	if cfg, err := config.Load(cfgPath); err == nil && cfg.Server != nil && cfg.Server.IdentityDir != "" {
		return cfg.Server.IdentityDir
	}

	// THE PACKAGED DIRECTORY, NOT THE CALLING ACCOUNT'S. This command is root's
	// and Linux's, and what it prepares is the host the units run on, whose
	// state lives beside the exclusion's own metadata under /var/lib/billet.
	// `config.DefaultServerStateDir` answers the USER's config directory, which
	// for root is /root/.config/billet: the package's postinstall, which runs
	// before any configuration is seeded, prepared a directory no service would
	// ever open and failed on its missing parent (found by CI, 2026-09-12).
	return filepath.Join(retirement.Root, "server")
}

// lookupServiceAccount resolves the account the installer validated into the
// record the exclusion consults; an account that does not exist is a refusal
// naming it, never a guess.
func lookupServiceAccount(user, group string) (retirement.ServiceAccount, error) {
	uid, gid, err := converge().Identity(lifeops.UpRequest{ServiceUser: user, ServiceGroup: group})
	if err != nil {
		return retirement.ServiceAccount{}, fmt.Errorf("billet local prepare: the service account %s:%s: %w", user, group, err)
	}

	return retirement.ServiceAccount{User: user, UID: uid, Group: group, GID: gid}, nil
}

// waitingOnBackup says on standard error, never on standard output, which --json
// answers, that cmd goes on waiting for a backup holding the authority lock.
func waitingOnBackup(env cli.Env, cmd string, bound time.Duration) func(string) {
	return func(holder string) {
		fmt.Fprintf(env.Stderr, "%s: the authority lock is held by %s, a backup; waiting for it to finish, "+
			"up to %s in all\n", cmd, holder, bound)
	}
}
