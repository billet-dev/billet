package setup

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hosttype"
	"github.com/billet-dev/billet/internal/jailuid"
)

// TestMain runs every git this package's tests start, the command's own included, on
// the throwaway checkout's configuration alone: a machine's global or system git
// configuration (CI's runner has a url.https://github.com/.pushInsteadOf rule) would
// rewrite the tests' remotes and decide what they assert.
//
// AND EVERY GENERATION DESCRIBES A HOST THAT IS NOT EC2's, whatever the runner is: a
// runner on a probed EC2 type would otherwise generate that type's measured ceiling, and
// a test that wants one sets it.
//
// AND ON A HOST WHOSE JAIL-UID REGISTRY HOLDS NOTHING (#1336), whatever the runner's holds or
// lets this account read: a test that wants one steers initJailUIDs itself.
func TestMain(m *testing.M) {
	readHostType = func() hosttype.Answer { return hosttype.Answer{Kind: hosttype.NotEC2} }
	initJailUIDs = func() jailuid.Registry { return jailuid.Registry{Dir: "/nonexistent/billet-test-jail-uids"} }
	// AND WHOSE CEPH ANSWERS NOTHING (#2398), whatever cluster the runner reaches: a test that wants one sets it.
	readCephFSID = func(context.Context, config.CephConfig) (string, error) {
		return "", errors.New("this test reaches no cluster")
	}
	for key, value := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"} {
		if err := os.Setenv(key, value); err != nil {
			os.Stderr.WriteString("set " + key + ": " + err.Error() + "\n")
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}
