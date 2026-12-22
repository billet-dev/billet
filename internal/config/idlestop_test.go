package config

import (
	"strings"
	"testing"
	"time"
)

// idleStopConfig is a browser deployment that runs no job, serves applications' keys alone,
// runs its sessions on a lambda-microvm node in the same file, and stops its host after the
// window idle names.
func idleStopConfig(t *testing.T, idle string) string {
	t.Helper()

	body := noGitHubConfig(t, keysOnlyEdge+"  browsers:\n    golden_images: [chrome@verified]\n"+
		"  idle_stop:\n    after: "+idle+"\n")

	swapped := strings.Replace(body, firecrackerNode, lambdaMicroVMNode, 1)
	if swapped == body {
		t.Fatal("the fixture's node block has changed, so no lambda-microvm node was put in it")
	}

	return swapped + "release:\n  automatic: false\n"
}

// AN IDLE STOP IS TAKEN FOR A BROWSER DEPLOYMENT ON ONE HOST, with its window read whole.
func TestAnIdleStopIsTakenForABrowserDeploymentOnOneHost(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, idleStopConfig(t, "15m")))
	if err != nil {
		t.Fatalf("a browser deployment with an idle stop was refused: %v", err)
	}

	if after, err := cfg.Server.IdleStop.AfterDuration(); err != nil || after != 15*time.Minute {
		t.Errorf("its window reads %s, %v; want 15m", after, err)
	}
}

// AN IDLE WINDOW OUTSIDE ITS BOUNDS, OR NONE, IS REFUSED.
func TestAnIdleWindowOutsideItsBoundsIsRefused(t *testing.T) {
	t.Parallel()

	for _, idle := range []string{"4m59s", "24h1s", "soon", `""`, "-15m"} {
		if _, err := Load(writeConfig(t, idleStopConfig(t, idle))); err == nil ||
			!strings.Contains(err.Error(), "server.idle_stop.after") {
			t.Errorf("a window of %s: %v, want refused naming server.idle_stop.after", idle, err)
		}
	}

	for _, idle := range []string{"5m", "24h"} {
		if _, err := Load(writeConfig(t, idleStopConfig(t, idle))); err != nil {
			t.Errorf("a window of %s, at its bound, was refused: %v", idle, err)
		}
	}
}

// AN IDLE STOP IS REFUSED WHEREVER ITS NODE, ITS LEDGER OR ITS WORK MIGHT NOT BE THIS HOST'S
// ALONE, each refusal naming what makes it so.
func TestAnIdleStopIsRefusedWhereItsHostIsNotAlone(t *testing.T) {
	t.Parallel()

	base := idleStopConfig(t, "15m")

	for name, tc := range map[string]struct {
		config, want string
	}{
		"jobs":       {strings.Replace(base, "  jobs: false\n", "  jobs: true\n", 1), "runs jobs"},
		"remote":     {strings.Replace(base, "listen: 127.0.0.1:7717", "listen: 0.0.0.0:7717", 1), "not a literal loopback"},
		"localhost":  {strings.Replace(base, "listen: 127.0.0.1:7717", "listen: localhost:7717", 1), "not a literal loopback"},
		"postgresql": {idleStopPostgres(t, base), "keeps its ledger on postgres"},
		"no browsers": {strings.Replace(base, "  browsers:\n    golden_images: [chrome@verified]\n", "", 1),
			"runs no browser sessions"},
		"no edge": {strings.Replace(base, keysOnlyEdge, "", 1), "serves no edge"},
		"a tls router": {strings.Replace(base, "  jobs: false\n", "  jobs: false\n  tls_router:\n"+
			"    node_addr: billet.example.com:443\n    enroll_addr: enroll.example.com:443\n", 1), "tls_router"},
		"a firecracker node": {strings.Replace(base, lambdaMicroVMNode, firecrackerNode, 1), "no lambda-microvm node"},
		"a remote gateway":   {strings.Replace(base, localNodeGateway, remoteNodeGateway, 1), "gateway.control"},
		"automatic releases": {strings.Replace(base, "release:\n  automatic: false\n", "", 1), "release.automatic"},
		"github":             {withGitHub(t, base), "serves GitHub"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(writeConfig(t, tc.config))
			if err == nil || !strings.Contains(err.Error(), "server.idle_stop") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: %v, want refused naming server.idle_stop and %q", name, err, tc.want)
			}
		})
	}
}

// idleStopPostgres is base with its ledger on PostgreSQL rather than a state directory.
func idleStopPostgres(t *testing.T, base string) string {
	t.Helper()

	const sqlite = "  state_dir: /var/lib/billet/server\n"
	if !strings.Contains(base, sqlite) {
		t.Fatal("the fixture has no state_dir to replace")
	}

	return strings.Replace(base, sqlite, "  identity_dir: /var/lib/billet/server\n  state:\n    backend: postgres\n"+
		"    postgres:\n      dsn_env: BILLET_STATE_DSN\n", 1)
}

// WORKSPACES AND A POOL ARE REFUSED BESIDE AN IDLE STOP, read by its own rule: a deployment
// that serves no GitHub refuses both already, for its own reason, so the rule is asked alone.
func TestAnIdleStopRefusesWorkspacesAndAPool(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, idleStopConfig(t, "15m")))
	if err != nil {
		t.Fatal(err)
	}

	if errs := cfg.validateIdleStop(); len(errs) != 0 {
		t.Fatalf("the base refused: %v", errs)
	}

	for name, change := range map[string]func(*ServerConfig){
		"server.workspaces": func(s *ServerConfig) { s.Workspaces = &WorkspacesConfig{} },
		"server.pool":       func(s *ServerConfig) { s.Pool = &PoolConfig{} },
	} {
		withIt := *cfg
		server := *cfg.Server
		change(&server)
		withIt.Server = &server

		errs := withIt.validateIdleStop()
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), name) {
			t.Errorf("%s beside an idle stop: %v, want one refusal naming it", name, errs)
		}
	}
}

// withGitHub is base with validConfig's github section put back before its node.
func withGitHub(t *testing.T, base string) string {
	t.Helper()

	_, after, found := strings.Cut(validConfig, "github:\n")
	if !found {
		t.Fatal("the fixture has no github section")
	}

	section, _, found := strings.Cut(after, "node:\n")
	if !found {
		t.Fatal("the fixture has no node section after github")
	}

	withIt := strings.Replace(base, "node:\n", "github:\n"+section+"node:\n", 1)
	if withIt == base {
		t.Fatal("the base has no node section to put github before")
	}

	return withIt
}

// idleStopWakeConfig is idleStopConfig with the wake block wake (its lines, each indented under
// wake) and a bucket to back up to.
func idleStopWakeConfig(t *testing.T, wake string) string {
	t.Helper()

	return idleStopWakeOnly(t, wake) + idleBackupBlock
}

// idleBackupBlock is a backup.s3 block an idle stop's backup goes to.
const idleBackupBlock = "backup:\n  s3:\n    bucket: dev-backups\n    region: us-west-2\n"

// idleStopWakeOnly is idleStopConfig with the wake block wake and no backup.
func idleStopWakeOnly(t *testing.T, wake string) string {
	t.Helper()

	body := idleStopConfig(t, "15m")

	with := strings.Replace(body, "  idle_stop:\n    after: 15m\n", "  idle_stop:\n    after: 15m\n    wake:\n"+wake, 1)
	if with == body {
		t.Fatal("the fixture's idle_stop block has changed, so no wake was put in it")
	}

	return with
}

const goodWake = "      role: arn:aws:iam::123456789012:role/dev-wake\n      prefix: dev-wake\n"

// A WAKE IS TAKEN WITH ITS ROLE AND PREFIX, its group and dead-letter queue as written, and
// with none the controller only judges (#2256 part B2).
func TestAWakeIsTakenWithItsRoleAndPrefix(t *testing.T) {
	t.Parallel()

	full := goodWake + "      group: billet-dev\n      dead_letter: arn:aws:sqs:us-west-2:123456789012:dev-wake-dlq\n"

	cfg, err := Load(writeConfig(t, idleStopWakeConfig(t, full)))
	if err != nil {
		t.Fatalf("a wake with every field was refused: %v", err)
	}

	w := cfg.Server.IdleStop.Wake
	if w == nil || w.Role != "arn:aws:iam::123456789012:role/dev-wake" || w.Prefix != "dev-wake" ||
		w.Group != "billet-dev" || w.DeadLetter != "arn:aws:sqs:us-west-2:123456789012:dev-wake-dlq" {
		t.Fatalf("the wake reads %+v", w)
	}

	if _, err := Load(writeConfig(t, idleStopWakeConfig(t, goodWake))); err != nil {
		t.Errorf("a wake with its role and prefix alone was refused: %v", err)
	}

	// A PREFIX AT ITS BOUND leaves a whole schedule name within Scheduler's 64 characters.
	long := strings.Replace(goodWake, "prefix: dev-wake", "prefix: "+strings.Repeat("p", 43), 1)
	if _, err := Load(writeConfig(t, idleStopWakeConfig(t, long))); err != nil {
		t.Errorf("a prefix of 43 characters was refused: %v", err)
	}

	if 43+IdleWakeSuffixLen != 64 {
		t.Errorf("a stop's schedule name is %d characters at its longest, not Scheduler's 64", 43+IdleWakeSuffixLen)
	}

	cfg, err = Load(writeConfig(t, idleStopConfig(t, "15m")))
	if err != nil || cfg.Server.IdleStop.Wake != nil {
		t.Errorf("an idle stop without a wake reads %+v, %v; want none", cfg.Server.IdleStop, err)
	}
}

// A WAKE SCHEDULER WOULD REFUSE IS REFUSED HERE, each by the field it names.
func TestAWakeSchedulerWouldRefuseIsRefused(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ wake, names string }{
		"no role":               {"      prefix: dev-wake\n", "wake.role"},
		"a user, not a role":    {strings.Replace(goodWake, ":role/", ":user/", 1), "wake.role"},
		"a role of no account":  {strings.Replace(goodWake, "123456789012", "1234", 1), "wake.role"},
		"no prefix":             {"      role: arn:aws:iam::123456789012:role/dev-wake\n", "wake.prefix"},
		"a prefix too long":     {strings.Replace(goodWake, "prefix: dev-wake", "prefix: "+strings.Repeat("p", 44), 1), "wake.prefix"},
		"a prefix with a slash": {strings.Replace(goodWake, "prefix: dev-wake", "prefix: dev/wake", 1), "wake.prefix"},
		"a group with a space":  {goodWake + "      group: \"dev wake\"\n", "wake.group"},
		"a dead letter not SQS": {goodWake + "      dead_letter: arn:aws:sns:us-west-2:123456789012:dlq\n", "wake.dead_letter"},
	} {
		if _, err := Load(writeConfig(t, idleStopWakeConfig(t, c.wake))); err == nil ||
			!strings.Contains(err.Error(), "server.idle_stop."+c.names) {
			t.Errorf("a wake with %s: %v, want refused naming server.idle_stop.%s", name, err, c.names)
		}
	}
}

// A WAKE WITHOUT A BUCKET TO BACK UP TO IS REFUSED (#2256 part D): a host that stops is backed up
// off itself first, or it does not stop. An idle stop with no wake needs none.
func TestAWakeWithoutABackupIsRefused(t *testing.T) {
	t.Parallel()

	if _, err := Load(writeConfig(t, idleStopWakeOnly(t, goodWake))); err == nil ||
		!strings.Contains(err.Error(), "server.idle_stop.wake needs backup.s3") {
		t.Errorf("a wake with no backup.s3: %v, want refused naming it", err)
	}

	if _, err := Load(writeConfig(t, idleStopWakeConfig(t, goodWake))); err != nil {
		t.Errorf("a wake with backup.s3 was refused: %v", err)
	}

	if _, err := Load(writeConfig(t, idleStopConfig(t, "15m"))); err != nil {
		t.Errorf("an idle stop with no wake and no backup was refused: %v", err)
	}
}

// WHAT A STOP LEAVES ITS HOST WITH IS OFF IT IN AWS (#2256 part D): a backup at an endpoint of its
// own, or browser contexts kept in a directory on the host or at an endpoint of their own, could be
// on the very host that stops. Contexts in an AWS bucket are taken.
func TestAWakeRefusesWhatCouldStayOnItsHost(t *testing.T) {
	t.Parallel()

	const browsersLine = "  browsers:\n    golden_images: [chrome@verified]\n"

	withContexts := func(t *testing.T, store string) string {
		t.Helper()

		body := idleStopWakeConfig(t, goodWake)

		with := strings.Replace(body, browsersLine, browsersLine+"    contexts:\n      store:\n"+store+
			"      save_timeout: 5m\n", 1)
		if with == body {
			t.Fatal("the fixture's browsers block has changed, so no contexts were put in it")
		}

		return with
	}

	for name, tc := range map[string]struct {
		body func(t *testing.T) string
		want string
	}{
		"a backup at an endpoint of its own": {func(t *testing.T) string {
			t.Helper()

			return idleStopWakeOnly(t, goodWake) + idleBackupBlock + "    endpoint: http://127.0.0.1:9000\n"
		}, "needs backup.s3 in AWS, without an endpoint"},
		"contexts in a directory": {func(t *testing.T) string {
			t.Helper()

			return withContexts(t, "        directory: /var/lib/billet/contexts\n")
		}, "keeps browser contexts in a directory"},
		"contexts at an endpoint of their own": {func(t *testing.T) string {
			t.Helper()

			return withContexts(t, "        s3:\n          bucket: ctx\n          region: us-west-2\n"+
				"          endpoint: http://127.0.0.1:9000\n")
		}, "keeps browser contexts at an endpoint of its own"},
	} {
		if _, err := Load(writeConfig(t, tc.body(t))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Load = %v, want refused naming %q", name, err, tc.want)
		}
	}

	if _, err := Load(writeConfig(t, withContexts(t, "        s3:\n          bucket: ctx\n          region: us-west-2\n"))); err != nil {
		t.Errorf("contexts in an AWS bucket were refused: %v", err)
	}
}

// A WAKE IS TAKEN ONLY WHERE THE CONVERGE GUARD LOOKS FOR ITS STOP (#2329): a controller keeping its
// identity elsewhere would never stop, so its configuration is refused rather than left inert. An
// idle stop that only judges is taken anywhere.
func TestAWakeNeedsThePackagedIdentityDirectory(t *testing.T) {
	t.Parallel()

	const packaged = "  state_dir: /var/lib/billet/server\n"

	at := func(body, dir string) string {
		t.Helper()

		if strings.Count(body, packaged) != 1 {
			t.Fatal("the fixture names its state_dir differently, so none was changed")
		}

		return strings.Replace(body, packaged, "  state_dir: "+dir+"\n", 1)
	}

	if _, err := Load(writeConfig(t, at(idleStopWakeConfig(t, goodWake), "/srv/billet/server"))); err == nil ||
		!strings.Contains(err.Error(), "server.idle_stop.wake needs the identity directory to be "+PackagedServerDir) {
		t.Errorf("a wake with its identity elsewhere: %v, want refused naming %s", err, PackagedServerDir)
	}

	if _, err := Load(writeConfig(t, at(idleStopWakeConfig(t, goodWake), PackagedServerDir+"/"))); err != nil {
		t.Errorf("a wake with the packaged directory spelled with a slash was refused: %v", err)
	}

	if _, err := Load(writeConfig(t, at(idleStopConfig(t, "15m"), "/srv/billet/server"))); err != nil {
		t.Errorf("an idle stop with no wake, its identity elsewhere, was refused: %v", err)
	}
}
