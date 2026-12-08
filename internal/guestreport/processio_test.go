package guestreport

import (
	"errors"
	"testing"
)

// A BATCH SAYS HOW ITS PROCESSES WERE MEASURED, in one word or not at all: the word
// survives the codec, and any other is refused.
func TestABatchSaysHowItsProcessesWereMeasured(t *testing.T) {
	t.Parallel()

	b := batchAt(1)
	b.ProcessIO = ProcessIOThreads
	data, err := EncodeBatch(b)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeBatch(data)
	if err != nil || got.ProcessIO != ProcessIOThreads {
		t.Errorf("decoded %q, %v; want %q", got.ProcessIO, err, ProcessIOThreads)
	}

	for _, bad := range []string{"whole", "Threads", " threads"} {
		b.ProcessIO = bad
		if _, err := EncodeBatch(b); !errors.Is(err, ErrMalformed) {
			t.Errorf("a batch measured %q encoded: %v", bad, err)
		}
	}
}

// A REPORT'S ROWS ALL MEAN ONE THING: a batch of process samples measured otherwise
// than the first kept one is refused from the merge, and the report's schema is how
// that first one measured them. A batch with no process samples measured nothing and
// is kept whatever it says: an agent's resend stripped of its rows, to a node rolled
// back since its hello or past its budget, never costs the batch.
func TestAReportsRowsAllMeanOneThing(t *testing.T) {
	t.Parallel()

	// goesBack is b with its samples before the batch before it, which Merge refuses.
	goesBack := func(b Batch) Batch {
		for i := range b.Samples {
			b.Samples[i].AtMillis -= 60_000
		}

		return b
	}

	measured := func(seq uint64, io string, rows bool) Batch {
		b := batchAt(seq)
		b.ProcessIO = io
		if !rows {
			b.Processes = nil
		}

		return b
	}

	for _, c := range []struct {
		name    string
		batches []Batch
		refused int64
		schema  int
	}{
		{"one measured otherwise among threads", []Batch{measured(1, ProcessIOThreads, true),
			measured(2, ProcessIOThreads, true), measured(3, "", true), measured(4, ProcessIOThreads, true)},
			1, SchemaThreadIO},
		{"a final resend stripped of its rows", []Batch{measured(1, ProcessIOThreads, true),
			measured(2, ProcessIOThreads, true), measured(3, "", false)}, 0, SchemaThreadIO},
		{"a first batch with no rows says nothing", []Batch{measured(1, "", false),
			measured(2, ProcessIOThreads, true), measured(3, ProcessIOThreads, true)}, 0, SchemaThreadIO},
		{"the first rows whole, then threads", []Batch{measured(1, "", true),
			measured(2, ProcessIOThreads, true)}, 1, SchemaBase},
		{"no rows at all", []Batch{measured(1, "", false), measured(2, "", false)}, 0, SchemaBase},
		// THE FIRST KEPT ONE DECIDES: a first batch of samples refused (its samples
		// go back) decides nothing.
		{"the first rows refused", []Batch{measured(1, "", false), goesBack(measured(2, ProcessIOThreads, true)),
			measured(3, "", true)}, 1, SchemaBase},
		{"whole throughout", []Batch{measured(1, "", true), measured(2, "", true)}, 0, SchemaBase},
		// THE ORDER RECEIVED DOES NOT DECIDE IT: the lowest number does.
		{"threads, received last", []Batch{measured(3, ProcessIOThreads, true), measured(2, ProcessIOThreads, true),
			measured(1, ProcessIOThreads, true)}, 0, SchemaThreadIO},
	} {
		r, schema, err := MergeSchema(c.batches)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if r.Refused != c.refused || schema != c.schema {
			t.Errorf("%s: refused %d with schema %d; want %d refused and schema %d", c.name, r.Refused, schema,
				c.refused, c.schema)
		}
		if merged, err := Merge(c.batches); err != nil || merged.Refused != r.Refused || merged.Batches != r.Batches {
			t.Errorf("%s: Merge kept %d and refused %d (%v); want what MergeSchema did", c.name, merged.Batches,
				merged.Refused, err)
		}
	}
}
