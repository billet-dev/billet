package host

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/retirement"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// A RETIRED CONTROLLER FINDS ITS LEDGER BY THE PARAMETER ITS CONFIG NAMED (#2382), once
// that config is archived; and one it can no longer read is pending, for the survivor.
func TestARetirementFindsItsLedgerByParameter(t *testing.T) {
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: "/srv/billet", State: &config.StateConfig{
		Backend: config.StatePostgres,
		Postgres: &config.PostgresStateConfig{
			DSNParameter: &config.DSNParameterConfig{Region: "us-west-2", Name: "/b/dsn"}},
	}}}
	loc := retireLocator(cfg, "/etc/billet/server.env", "/srv/archive")

	if want := (retirement.LocatorParameter{Region: "us-west-2", Name: "/b/dsn"}); loc.DSNParameter != want {
		t.Fatalf("the locator names %+v, want %+v", loc.DSNParameter, want)
	}

	restore := retireParameterDSN
	t.Cleanup(func() { retireParameterDSN = restore })

	var failure error
	retireParameterDSN = func(_ context.Context, region, name string) (state.DSN, error) {
		if region != "us-west-2" || name != "/b/dsn" {
			t.Errorf("read %s in %s", name, region)
		}

		return "postgres://x", failure
	}

	if dsn, why, r := retireLocatorDSN(t.Context(), processEnv(), loc); string(dsn) != "postgres://x" || why != "" || r != nil {
		t.Errorf("a parameter it can read answered %q, %+v", why, r)
	}

	failure = errors.New("AccessDeniedException")
	if _, why, r := retireLocatorDSN(t.Context(), processEnv(), loc); why != "AccessDeniedException" || r != nil {
		t.Errorf("a parameter it cannot read answered %q, %+v, want it pending", why, r)
	}
}

// AN ENVIRONMENT FILE BESIDE A PARAMETER IS STILL READ WHOLE, and holds no connection string.
func TestAnEnvironmentFileBesideAParameterIsStillRead(t *testing.T) {
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: "/srv/billet", State: &config.StateConfig{
		Backend: config.StatePostgres,
		Postgres: &config.PostgresStateConfig{
			DSNParameter: &config.DSNParameterConfig{Region: "not a region", Name: "/b/dsn"}},
	}}}
	path := filepath.Join(t.TempDir(), "server.env")
	writeFile(t, path, "export X=1\n", 0o640)

	if _, err := ledgerDSNFrom(t.Context(), cfg, path); err == nil || !strings.Contains(err.Error(), "server.env") {
		t.Errorf("a file outside the grammar answered %v, want it refused", err)
	}
}

// A CONTROLLER WHOSE DSN IS A PARAMETER HAS NO VARIABLE TO REPORT, which is known, not a
// variable that is absent.
func TestReleaseInspectReportsNoVariableForAParameter(t *testing.T) {
	f := newInspectFixture(t)
	f.writeConfig(t, strings.Replace(f.postgresConfig(), "dsn_env: BILLET_PG_DSN",
		"dsn_ssm_parameter: {region: us-west-2, name: /b/dsn}", 1))
	f.touchBeforeStart(t, f.configPath)
	f.unitRunning(t, "billet-server.service", "server", f.configPath, nil)
	f.process(t, []string{f.binPath, "server", "--config", f.configPath}, nil)

	if got := mustKnown(t, "dsn_env", f.report(t).Services["server"].DSNEnv); got != nil {
		t.Errorf("dsn_env = %+v, want none", got)
	}
}

// A BACKUP WHOSE CONNECTION STRING COULD NOT BE READ FAILS, and never falls back to an
// identity-only archive, which off-site would be the newest one a replacement restores from.
func TestABackupThatCannotReadItsParameterWritesNothing(t *testing.T) {
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir(), State: &config.StateConfig{
		Backend:  config.StatePostgres,
		Postgres: &config.PostgresStateConfig{DSNEnv: "BILLET_TEST_NO_DSN_HERE"},
	}}}

	db, err := state.OpenAdmin(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	src, err := ledgerSource(t.Context(), cfg, db)
	if err == nil || src.external != nil || src.dump != nil || !strings.Contains(err.Error(), "BILLET_TEST_NO_DSN_HERE") {
		t.Errorf("ledgerSource answered %+v, %v; want a failure and no archive", src, err)
	}
}
