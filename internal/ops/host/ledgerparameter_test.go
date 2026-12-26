package host

import (
	"context"
	"errors"
	"os"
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

	if want := (retirement.JournalLocator{Backend: "postgres", EnvironmentFile: "/etc/billet/server.env",
		IdentityDir: "/srv/billet", Archive: "/srv/archive",
		DSNParameter: retirement.LocatorParameter{Region: "us-west-2", Name: "/b/dsn"}}); loc != want {
		t.Fatalf("the locator is %+v, want %+v", loc, want)
	}

	// AND IT IS THE LOCATOR THE JOURNAL IS WRITTEN WITH, which only a PostgreSQL run reaches.
	src, err := os.ReadFile("serverretirerequest.go")
	if err != nil || !strings.Contains(string(src), "Locator: retireLocator(plan.cfg, m.environmentFile, plan.archive),") {
		t.Errorf("the journal's locator is not retireLocator's (%v)", err)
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

// AN OPERATOR WHO STOPS THE CONVERGE as the parameter is read has not left a pending row.
func TestATailStoppedAtItsParameterIsNotPending(t *testing.T) {
	restore := retireParameterDSN
	t.Cleanup(func() { retireParameterDSN = restore })

	j := retirement.Journal{Locator: retirement.JournalLocator{Backend: "postgres",
		DSNParameter: retirement.LocatorParameter{Region: "us-west-2", Name: "/b/dsn"}}}

	for name, stopped := range map[string]bool{"stopped": true, "unreadable": false} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			retireParameterDSN = func(context.Context, string, string) (state.DSN, error) {
				if stopped {
					cancel()
				}

				return "", errors.New("no answer")
			}

			var answer retireTailAnswer

			_, r := retireTailRow(ctx, processEnv(), retireMode{}, j, &answer)
			if pending := answer.Row == retireRowPending; pending == stopped || (r != nil) != stopped {
				t.Errorf("answered row %q and refusal %+v", answer.Row, r)
			}
		})
	}
}

// AN ENVIRONMENT FILE NAMED BESIDE A PARAMETER IS NOT READ (#2382): the role names the
// server's file on every PostgreSQL controller, and one with a parameter may have none.
func TestAnEnvironmentFileBesideAParameterIsNotRead(t *testing.T) {
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: "/srv/billet", State: &config.StateConfig{
		Backend: config.StatePostgres,
		Postgres: &config.PostgresStateConfig{
			DSNParameter: &config.DSNParameterConfig{Region: "us-west-2", Name: "/b/dsn"}},
	}}}

	// ENDED BEFORE IT BEGAN, so the read reaches no network and still says what it was of.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := ledgerDSNFrom(ctx, cfg, filepath.Join(t.TempDir(), "server.env"))
	if err == nil || !strings.Contains(err.Error(), "/b/dsn") || strings.Contains(err.Error(), "server.env") {
		t.Errorf("answered %v, want the parameter's own failure", err)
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
func TestABackupWithNoConnectionStringIsNotIdentityOnly(t *testing.T) {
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
	if err == nil || src.external != nil || src.dump != nil || src.snapshot != nil || !strings.Contains(err.Error(), "BILLET_TEST_NO_DSN_HERE") {
		t.Errorf("ledgerSource answered %+v, %v; want a failure and no archive", src, err)
	}
}
