package guestreport

import (
	"testing"
)

func memorySample(used, available int64) Sample {
	return Sample{MemUsedBytes: used, MemAvailableBytes: available}
}

func TestPeakMemoryIsTheLargestFractionNotTheLargestSize(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		samples []Sample
		want    MemoryPeak
		ok      bool
	}{
		"none": {},
		"every sample says nothing": {samples: []Sample{
			memorySample(-1, 10), memorySample(10, -1), memorySample(0, 0),
		}},
		// 6 of 8 is three quarters; 10 of 20 is half, though more bytes.
		"the fraction decides": {samples: []Sample{
			memorySample(10, 10), memorySample(6, 2), memorySample(4, 4),
		}, want: MemoryPeak{UsedBytes: 6, TotalBytes: 8}, ok: true},
		"the first of equal fractions": {samples: []Sample{
			memorySample(1, 1), memorySample(2, 2), memorySample(1, 3),
		}, want: MemoryPeak{UsedBytes: 1, TotalBytes: 2}, ok: true},
		"a sample saying nothing is passed over": {samples: []Sample{
			memorySample(-5, 1), memorySample(1, 3), memorySample(0, 0),
		}, want: MemoryPeak{UsedBytes: 1, TotalBytes: 4}, ok: true},
		"nothing used is a peak of nothing": {samples: []Sample{memorySample(0, 9)},
			want: MemoryPeak{UsedBytes: 0, TotalBytes: 9}, ok: true},
	}

	for name, c := range cases {
		got, ok := PeakMemory(&Report{Samples: c.samples})
		if got != c.want || ok != c.ok {
			t.Errorf("%s: PeakMemory = %+v, %v; want %+v, %v", name, got, ok, c.want, c.ok)
		}
	}
}

func TestKeptWholeNeedsEveryOneOfItsConditions(t *testing.T) {
	t.Parallel()

	whole := &Report{Batches: 4, Duplicates: 1}

	cases := map[string]struct {
		r                        *Report
		accepted                 int64
		finalSeen, nodeRestarted bool
		want                     bool
	}{
		"complete":                     {r: whole, accepted: 5, finalSeen: true, want: true},
		"nothing accepted":             {r: &Report{}, accepted: 0, finalSeen: true},
		"the last batch never came":    {r: whole, accepted: 5},
		"the node restarted":           {r: whole, accepted: 5, finalSeen: true, nodeRestarted: true},
		"a batch left unaccounted for": {r: whole, accepted: 6, finalSeen: true},
		"more kept than accepted":      {r: whole, accepted: 4, finalSeen: true},
	}

	for name, c := range cases {
		if got := KeptWhole(c.r, c.accepted, c.finalSeen, c.nodeRestarted); got != c.want {
			t.Errorf("%s: KeptWhole = %v, want %v", name, got, c.want)
		}
	}
}

func TestDecodeMemoryReadsWhatTheEncodedReportHolds(t *testing.T) {
	t.Parallel()

	batches := []Batch{batchAt(1), batchAt(2), batchAt(3)}
	// THE PEAK SITS IN THE MIDDLE BATCH, so a reader of the first or last samples alone would miss it.
	batches[1].Samples[4].MemUsedBytes, batches[1].Samples[4].MemAvailableBytes = 31<<30, 1<<30

	r, err := Merge(batches)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	data, err := Encode(r)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	m, ok := DecodeMemory(data, 3, true, false)
	if !ok {
		t.Fatal("DecodeMemory said nothing of an encoded report")
	}
	want := Memory{KeptWhole: true, Samples: 30, Peak: MemoryPeak{UsedBytes: 31 << 30, TotalBytes: 32 << 30},
		HasPeak: true}
	if m != want {
		t.Errorf("DecodeMemory = %+v, want %+v", m, want)
	}

	if m, _ := DecodeMemory(data, 4, true, false); m.KeptWhole {
		t.Error("a report holding three of four accepted batches was kept whole")
	}
	if _, ok := DecodeMemory(nil, 3, true, false); ok {
		t.Error("no bytes said a memory")
	}
	if _, ok := DecodeMemory([]byte("not a report"), 3, true, false); ok {
		t.Error("bytes that do not decode said a memory")
	}
}
