package setup

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/jailuid"
)

// initJailUIDs is the registry `billet init` reads: the host's, or a test's.
var initJailUIDs = jailuid.Host

// chooseJailUIDMin is the jail_uid_min a new Firecracker node on chrootBase is given
// (#1336): zero, which writes none and leaves the default, where the default's range
// intersects nothing registered on another base; otherwise the lowest free block of the
// default's size. A base that does not exist yet is one no deployment shares. A registry
// it cannot read refuses, since a node of this config would be refused at its start
// where it could not tell either, and so does a host with no block left.
func chooseJailUIDMin(registry jailuid.Registry, chrootBase string) (int, error) {
	entries, err := registry.Read()
	if err != nil {
		return 0, fmt.Errorf("billet init: could not read this host's jail-uid registry, which says which uids "+
			"another deployment's microVMs run as; run it as root: %w", err)
	}

	if len(entries) == 0 {
		return 0, nil
	}

	base, err := jailuid.BaseOf(chrootBase)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, fmt.Errorf("billet init: %w", err)
	}

	chosen, ok := jailuid.Free(entries, base, config.DefaultJailUIDCount, config.DefaultJailUIDMin, config.MaxJailUID)
	if !ok {
		return 0, fmt.Errorf("billet init: no block of %d jail uids from %d to %d is free of every other "+
			"deployment's on this host (`billet node jail-uids`)", config.DefaultJailUIDCount,
			config.DefaultJailUIDMin, config.MaxJailUID)
	}

	if chosen == config.DefaultJailUIDMin {
		return 0, nil
	}

	return chosen, nil
}
