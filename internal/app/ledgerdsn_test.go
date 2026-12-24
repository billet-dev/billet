package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awsjson"
	"github.com/billet-dev/billet/internal/awsssm"
	"github.com/billet-dev/billet/internal/config"
)

// THE CONNECTION STRING COMES FROM THE PARAMETER THE CONFIG NAMES (#2382), and a read that
// could not be made is an error naming the parameter, never an empty string and never what
// the parameter holds.
func TestTheLedgerDSNIsReadFromItsParameter(t *testing.T) {
	const dsn = "postgres://billet:hunter2@db/billet"

	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir(), State: &config.StateConfig{
		Backend: config.StatePostgres,
		Postgres: &config.PostgresStateConfig{
			DSNParameter: &config.DSNParameterConfig{Region: "us-west-2", Name: "/b/dsn"}},
	}}}

	restore := readDSNParameter
	t.Cleanup(func() { readDSNParameter = restore })

	for name, tc := range map[string]struct {
		param awsssm.Parameter
		err   error
		want  string
	}{
		"held":          {param: awsssm.Parameter{Type: "SecureString", Value: dsn}},
		"in the open":   {param: awsssm.Parameter{Type: "String", Value: dsn}, want: "is a String"},
		"empty":         {param: awsssm.Parameter{Type: "SecureString", Value: " \n"}, want: "is empty"},
		"absent":        {err: fmt.Errorf("%w: /b/dsn", awsssm.ErrNotFound), want: "holds no parameter"},
		"half read":     {err: fmt.Errorf("%w: trailer %q", awsjson.ErrUnreadAnswer, dsn), want: "could not be read"},
		"not an answer": {err: fmt.Errorf("%w: %q", awsjson.ErrUndecodable, dsn), want: "could not be read"},
		"not read":      {err: errors.New("AccessDeniedException"), want: "AccessDeniedException"},
	} {
		t.Run(name, func(t *testing.T) {
			readDSNParameter = func(ctx context.Context, region, name string) (awsssm.Parameter, error) {
				if region != "us-west-2" || name != "/b/dsn" {
					t.Errorf("read %s in %s", name, region)
				}
				if left, ok := ctx.Deadline(); !ok || time.Until(left) > dsnReadBound {
					t.Errorf("the read may last until %v (%v), want it bounded", left, ok)
				}

				return tc.param, tc.err
			}

			got, err := LedgerDSN(t.Context(), cfg)
			if tc.want == "" {
				if err != nil || string(got) != dsn {
					t.Errorf("the connection string was not the parameter's: %v", err)
				}

				return
			}

			if err == nil || got != "" || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "/b/dsn") || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("answered %v, want %q naming the parameter and nothing it holds", err, tc.want)
			}

			// AND NOTHING OPENS A LEDGER ON IT.
			if db, err := OpenLedger(t.Context(), cfg, LedgerInspect); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the ledger opened: %v, %v", db, err)
			}
		})
	}
}
