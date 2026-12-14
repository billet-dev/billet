package host

import (
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// checkKeyFilesDistinct says whether the config's App key paths are distinct files on this host, and answers
// a verdict when two are one.
func checkKeyFilesDistinct(env cli.Env, cfg *config.Config) error {
	paths := cfg.KeyPaths()
	if len(paths) < 2 {
		return nil
	}

	shared, unread := config.SharedKeyFiles(paths)
	if len(unread) > 0 {
		fmt.Fprintf(env.Stdout, "key files   could not tell whether %s name another App's key file\n",
			strings.Join(unread, ", "))
	}
	if len(shared) > 0 {
		fmt.Fprintf(env.Stdout, "key files   FAILED: %s\n", strings.Join(shared, "; "))

		return fmt.Errorf("two App keys are one file, and every App holds its own key: %s", strings.Join(shared, "; "))
	}
	if len(unread) == 0 {
		fmt.Fprintf(env.Stdout, "key files   %d App keys, each a file of its own\n", len(paths))
	}

	return nil
}
