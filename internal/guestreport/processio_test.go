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

// A REPORT'S ROWS ALL MEAN ONE THING: a batch measured otherwise than the first is
// refused from the merge, and the report's schema is the first batch's.
func TestAReportsRowsAllMeanOneThing(t *testing.T) {
	t.Parallel()

	var batches []Batch
	for seq := uint64(1); seq <= 4; seq++ {
		b := batchAt(seq)
		b.ProcessIO = ProcessIOThreads
		batches = append(batches, b)
	}
	batches[2].ProcessIO = ""

	r, err := Merge(batches)
	if err != nil {
		t.Fatal(err)
	}
	if r.Refused != 1 || r.Batches != 3 {
		t.Errorf("kept %d and refused %d; want the one measured otherwise refused", r.Batches, r.Refused)
	}
	if got := ReportSchema(batches); got != SchemaThreadIO {
		t.Errorf("the report's schema is %d, want SchemaThreadIO", got)
	}

	// THE FIRST IN SEQUENCE DECIDES, whatever order they came in.
	reversed := []Batch{batches[3], batches[1], batches[0]}
	reversed[2].ProcessIO = ""
	if got := ReportSchema(reversed); got != SchemaBase {
		t.Errorf("the schema of batches whose first measured the whole process is %d, want SchemaBase", got)
	}
	// AND A LATER ONE MEASURED OTHERWISE never decides it.
	if got := ReportSchema([]Batch{batches[0], batches[2]}); got != SchemaThreadIO {
		t.Errorf("the schema of batches whose first measured by threads is %d, want SchemaThreadIO", got)
	}
	if got := ReportSchema(nil); got != SchemaBase {
		t.Errorf("the schema of no batches is %d, want SchemaBase", got)
	}
}
