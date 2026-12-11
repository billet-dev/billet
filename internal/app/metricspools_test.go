package app

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/metrics"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// THE LEDGER'S POOLS SAY WHO WAITED FOR A CONNECTION, from a real ledger: with every
// reader connection lent to a read that holds it, one more read waits, and the reader
// pool's wait count and in-use say so; every sample names a family the source declares,
// with its one label, reader or writer.
func TestTheLedgerPoolsSayWhoWaitedForAConnection(t *testing.T) {
	t.Parallel()

	const readers = 4

	db, err := state.Open(t.Context(), ledgertest.Dir(t), state.WithReaderConns(readers))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	source := ledgerPoolSource(db)
	value := func(family, pool string) float64 {
		t.Helper()

		snap, err := source.read(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		for _, s := range snap[family] {
			if len(s.Labels) == 1 && s.Labels[0] == pool {
				return s.Value
			}
		}

		t.Fatalf("no %s sample for the %s pool in %v", family, pool, snap)

		return 0
	}

	before := value(familyPoolWaits, poolLabelReader)

	// EVERY READER LENT, then one more read.
	release := make(chan struct{})
	holding := sync.WaitGroup{}
	held := make(chan struct{}, 8)

	for range readers {
		holding.Go(func() {
			if err := db.View(t.Context(), func(state.Querier) error {
				held <- struct{}{}
				<-release

				return nil
			}); err != nil {
				t.Errorf("a read holding its reader: %v", err)
			}
		})
	}

	for range readers {
		select {
		case <-held:
		case <-time.After(10 * time.Second):
			t.Fatal("the readers were never all lent")
		}
	}

	if got := value(familyPoolInUse, poolLabelReader); got != float64(readers) {
		t.Errorf("with every reader lent, the reader pool says %v in use, want %d", got, readers)
	}

	holding.Go(func() {
		if err := db.View(t.Context(), func(state.Querier) error { return nil }); err != nil {
			t.Errorf("the read that waited: %v", err)
		}
	})

	for deadline := time.Now().Add(10 * time.Second); value(familyPoolWaits, poolLabelReader) <= before; time.Sleep(
		10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a read with every reader lent never waited")
		}
	}

	close(release)
	holding.Wait()

	if got := value(familyPoolWaited, poolLabelReader); got <= 0 {
		t.Errorf("the reader pool waited %v seconds in all after a read waited, want more than none", got)
	}

	// EVERY SAMPLE IS A DECLARED FAMILY'S, with its one label.
	snap, err := source.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	declared := map[string]metrics.Family{}
	for _, f := range source.families {
		declared[f.Name] = f
	}

	for family, samples := range snap {
		f, ok := declared[family]
		if !ok {
			t.Errorf("the source reported %s, which it does not declare", family)

			continue
		}

		for _, s := range samples {
			if len(s.Labels) != len(f.Labels) || !slices.Contains([]string{poolLabelReader, poolLabelWriter}, s.Labels[0]) {
				t.Errorf("%s reported labels %v, want one of reader or writer", family, s.Labels)
			}
		}
	}
}
