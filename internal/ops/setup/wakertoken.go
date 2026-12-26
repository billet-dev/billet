package setup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/durablefile"
)

// wakerTokenBytes is how much randomness a waker token holds. The waker is given its plain SHA-256,
// which only a token nobody could guess is safe behind.
const wakerTokenBytes = 32

// cmdInitWakerToken makes a token for a browser deployment's waker (#2256): into a new file of the
// caller's alone, its SHA-256 on standard output for the Terraform module's waker_token_sha256s. The
// token is printed nowhere, and none an operator chose is taken.
func cmdInitWakerToken(_ context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet init waker-token", env.Stdout)
	out := fs.String("out", "", "the file to write the token to, which must not exist; it is made readable by you alone")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *out == "" {
		return errors.New("--out names the file to write the token to; it is never printed")
	}

	raw := make([]byte, wakerTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("make a waker token: %w", err)
	}

	token := base64.RawURLEncoding.EncodeToString(raw)

	dir, name := filepath.Split(*out)
	if name == "" {
		return fmt.Errorf("--out %q names a directory, not a file", *out)
	}

	if dir == "" {
		dir = "."
	}

	// RESOLVED AS THE KERNEL WOULD, never cleaned: "link/.." is the link's target's parent, and the operator
	// opens the path they gave, which the kernel is asked for first.
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("open the directory of --out: %w", err)
	}

	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("find the directory of --out: %w", err)
	}

	// A CLOSED STDOUT IS THIS COMMAND'S TO ANSWER, once the token is on disk.
	cli.ReportBrokenPipes()

	// NEVER OVER A FILE THAT EXISTS, which may be a token in use, and whole or not at all.
	if _, err := (durablefile.Installer{}).InstallNew(dir, name, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, token)

		return err
	}); err != nil {
		return fmt.Errorf("write the waker token: %w", err)
	}

	digest := sha256.Sum256([]byte(token))
	if _, err := fmt.Fprintln(env.Stdout, hex.EncodeToString(digest[:])); err != nil {
		return fmt.Errorf("the waker token is in %s, but its SHA-256 could not be printed (hash the file's own bytes for "+
			"it, or remove the file and run this again): %w", *out, err)
	}

	fmt.Fprintf(env.Stderr, "wrote the token to %s, readable by you alone; the line above is its SHA-256, for the "+
		"browser-deployment module's waker_token_sha256s. Put the file's contents in your application's secret store "+
		"and delete the file.\n", *out)

	return nil
}
