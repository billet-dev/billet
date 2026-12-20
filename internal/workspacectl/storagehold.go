package workspacectl

import (
	"context"
	"errors"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
)

// storageHolds holds a golden build server.workspaces.max_storage refused (#516 stage 4c) until room is freed:
// asked again only once what the limit sums falls, or fewer of its charges are a size the ledger cannot tell,
// or its bound passes (a change or a cadence that would owe it anew), never on every pass; a build refused
// again with nothing freed would be refused the same. Keyed by what its caller asks for.
type storageHolds struct {
	held map[string]storageMark
}

// storageMark is what the limit summed when a build was refused, and until when that holds it.
type storageMark struct {
	charged, unknown int64
	until            time.Time
	// owed is what the build was owed for where its caller says (a rebuild's commit and reason): owed anew,
	// it is asked again whatever room was freed.
	owed string
}

func newStorageHolds() *storageHolds { return &storageHolds{held: map[string]storageMark{}} }

// refusedForStorage says err is the deployment's storage limit's refusal of a build.
func refusedForStorage(err error) bool { return errors.Is(err, alloc.ErrStorageCap) }

// hold records key's build refused for storage at now, held until until or room is freed. What the limit sums
// is read after the refusal: room freed between the two is seen only at until, never a build asked early.
func (h *storageHolds) hold(ctx context.Context, a *alloc.Allocator, key, owed string, until time.Time) error {
	charges, err := a.WorkspaceStorageCharges(ctx)
	if err != nil {
		return err
	}

	h.held[key] = storageMark{charged: charges.Total(), unknown: charges.Unknown + charges.GoldensUnknown,
		until: until, owed: owed}

	return nil
}

// holds says key's build is still held at now for owed: refused for storage, before its bound, owed for the
// same, and with no room freed since. A hold that no longer holds is forgotten; one whose charges cannot be
// read holds, could-not-tell never asking early.
func (h *storageHolds) holds(ctx context.Context, a *alloc.Allocator, key, owed string, now time.Time) (bool,
	error,
) {
	mark, ok := h.held[key]
	if !ok {
		return false, nil
	}

	if mark.owed != owed || !now.Before(mark.until) {
		delete(h.held, key)

		return false, nil
	}

	charges, err := a.WorkspaceStorageCharges(ctx)
	if err != nil {
		return true, err
	}

	if charges.Total() < mark.charged || charges.Unknown+charges.GoldensUnknown < mark.unknown {
		delete(h.held, key)

		return false, nil
	}

	return true, nil
}
