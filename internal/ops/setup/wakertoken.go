package setup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"github.com/billet-dev/billet/internal/cli"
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

	// O_EXCL, so a token already in use is never written over.
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("make the waker token's file: %w", err)
	}

	_, err = f.WriteString(token)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return errors.Join(fmt.Errorf("write the waker token: %w", err), os.Remove(*out))
	}

	digest := sha256.Sum256([]byte(token))
	fmt.Fprintln(env.Stdout, hex.EncodeToString(digest[:]))
	fmt.Fprintf(env.Stderr, "wrote the token to %s, readable by you alone; the line above is its SHA-256, for the "+
		"browser-deployment module's waker_token_sha256s. Put the file's contents in your application's secret store "+
		"and delete the file.\n", *out)

	return nil
}
