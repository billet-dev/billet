package app

import (
	"errors"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/sealing"
	"github.com/billet-dev/billet/internal/state"
)

// SealingFileEvidence is what this host's key directory holds for one key the ledger
// registers as a file: the fingerprint the file under its id carries, that no file is
// there, or why that could not be read. It is evidence and never a verdict: whoever
// reads it, a retirement on another host (#1531), holds it to its own read of the
// registry.
type SealingFileEvidence struct {
	ID string
	// Fingerprint is the file's, empty when Absent or Unread is set.
	Fingerprint string
	// Absent is a key no file holds, in the key directory or among the retired ones.
	Absent bool
	// Unread is why the file could not be read as this deployment's key.
	Unread error
}

// SealingFilesHeld is the evidence of every key records registers as a file, in the
// registry's order. A key held in a key-management service is no file and is left out.
func SealingFilesHeld(records []state.SealingKeyRecord, identityDir, deployment string) []SealingFileEvidence {
	out := []SealingFileEvidence{}

	for i := range records {
		if alloc.SealingProvider(records[i].Provider) != alloc.SealingLocal {
			continue
		}

		id := records[i].ID

		key, err := sealing.Read(sealing.Dir(identityDir), deployment, id)

		switch {
		case err == nil:
			out = append(out, SealingFileEvidence{ID: id, Fingerprint: sealing.Fingerprint(deployment, id, key)})
		case errors.Is(err, sealing.ErrKeyAbsent):
			out = append(out, SealingFileEvidence{ID: id, Absent: true})
		default:
			out = append(out, SealingFileEvidence{ID: id, Unread: err})
		}
	}

	return out
}
