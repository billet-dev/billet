package host

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/junioryono/billet/internal/archivestore"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/regularfile"
)

// nodeBackupEnvFile is the archive store's credential on a host with no instance role,
// under /etc/billet: never archived, read by the backup's unit and by these commands.
const nodeBackupEnvFile = "backup.env"

// openNodeArchiveStore builds the archive store a node host's archives go to, with the
// credential the environment gives, then the one in /etc/billet/backup.env, then the
// instance role's: a restore run by hand on a host with no instance role reads the file
// the unit reads. A test answers for it.
var openNodeArchiveStore = func(cfg *config.Config, paths nodeDirs) (archiveStore, bool, error) {
	if cfg.Backup == nil || cfg.Backup.S3 == nil {
		return nil, false, nil
	}

	creds, err := nodeArchiveCredentials(filepath.Join(paths.etcBillet, nodeBackupEnvFile))
	if err != nil {
		return nil, true, err
	}

	store, err := archivestore.NewS3(*cfg.Backup.S3, creds)
	if err != nil {
		return nil, true, err
	}

	return store, true, nil
}

// nodeArchiveCredentials is the credential chain a node host's archive store signs with.
// The file is read without following a link, must be readable by its owner alone, and
// holds AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and, for a temporary credential,
// AWS_SESSION_TOKEN. One that is absent leaves the environment and the instance role; one
// readable beyond its owner, or one that cannot be read, refuses, and is never read as
// absent.
func nodeArchiveCredentials(p string) (awscreds.Source, error) {
	f, info, err := regularfile.Open(p, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return awscreds.Default(), nil
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", p, err)
	}

	defer func() { _ = f.Close() }()

	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds an AWS secret and is readable beyond its owner (%s): make it 0600", p,
			info.Mode().Perm())
	}

	body, err := regularfile.ReadAllLimited(f, p, 64<<10)
	if err != nil {
		return nil, err
	}

	var static awscreds.Static

	for _, line := range strings.Split(string(body), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(key, "#") {
			continue
		}

		value = strings.Trim(strings.TrimSpace(value), `"'`)

		switch strings.TrimSpace(strings.TrimPrefix(key, "export ")) {
		case "AWS_ACCESS_KEY_ID":
			static.AccessKeyID = value
		case "AWS_SECRET_ACCESS_KEY":
			static.SecretAccessKey = value
		case "AWS_SESSION_TOKEN":
			static.SessionToken = value
		}
	}

	return awscreds.Chain{awscreds.Env{}, static, &awscreds.IMDS{}}, nil
}
