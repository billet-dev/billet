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

// storageMark is what the limit summed when a build was refused, and until when that holds it; a charged of -1
// is a baseline not yet read.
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

// hold records key's build refused for storage at now, held until until or room is freed. It is held before
// what the limit sums is read, and one that could not be read is read at the next pass, held meanwhile; it is
// read after the refusal, so room freed between the two is seen only at until, never a build asked early.
func (h *storageHolds) hold(ctx context.Context, a *alloc.Allocator, key, owed string, until time.Time) error {
	h.held[key] = storageMark{charged: -1, until: until, owed: owed}

	return h.baseline(ctx, a, key)
}

// baseline reads what the limit sums into key's hold, where it has none yet.
func (h *storageHolds) baseline(ctx context.Context, a *alloc.Allocator, key string) error {
	mark := h.held[key]
	if mark.charged >= 0 {
		return nil
	}

	charges, err := a.WorkspaceStorageCharges(ctx)
	if err != nil {
		return err
	}

	mark.charged, mark.unknown = charges.Total(), charges.Unknown+charges.GoldensUnknown
	h.held[key] = mark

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

	// A BASELINE NOT YET READ IS READ NOW, and holds this pass whatever it says.
	if mark.charged < 0 {
		return true, h.baseline(ctx, a, key)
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
