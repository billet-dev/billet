package guestreport

// A REPORT'S MEMORY PEAK, AND WHETHER IT WAS KEPT WHOLE (#1043): the two rules a job's guest memory is read
// by, here once, for the node that derives them from the report it encoded, the operator's backfill that
// derives them from a report the ledger kept, and the readers that judge and show a report. Every number
// is the guest's own unverified view.

// MemoryPeak is a report's sample whose memory in use was the largest fraction of what its VM saw: its
// MemTotal less MemAvailable, and its MemTotal.
type MemoryPeak struct {
	UsedBytes  int64
	TotalBytes int64
}

// PeakMemory is r's memory peak, the first of equal ones, and whether any sample said one: a sample with a
// negative level, or none seen, says nothing.
func PeakMemory(r *Report) (MemoryPeak, bool) {
	var (
		best MemoryPeak
		frac float64
		seen bool
	)

	for i := range r.Samples {
		s := &r.Samples[i]

		total := s.MemUsedBytes + s.MemAvailableBytes
		if s.MemUsedBytes < 0 || s.MemAvailableBytes < 0 || total <= 0 {
			continue
		}

		if f := float64(s.MemUsedBytes) / float64(total); !seen || f > frac {
			best, frac, seen = MemoryPeak{UsedBytes: s.MemUsedBytes, TotalBytes: total}, f, true
		}
	}

	return best, seen
}

// Whole says r holds every batch its node accepted: the kept and the repeated account for all of them,
// since a batch the merge refused, a resend with other content and one dropped past the assembly each
// leave one unaccounted for.
func Whole(r *Report, accepted int64) bool { return r.Batches+r.Duplicates == accepted }

// KeptWhole says a report its node accepted batches for, encoded and decoded, is complete: the node
// accepted the agent's last batch, the report holds every batch the node accepted, and the node did not
// restart while the job ran. A report that is anything less may have lost its peak.
func KeptWhole(r *Report, accepted int64, finalSeen, nodeRestarted bool) bool {
	return accepted > 0 && !nodeRestarted && finalSeen && Whole(r, accepted)
}

// Memory is what a report's memory comes to, by the two rules above: whether it was kept whole, how many
// samples it holds, and its peak where a sample said one.
type Memory struct {
	KeptWhole bool
	Samples   int64
	Peak      MemoryPeak
	HasPeak   bool
}

// MemoryOf is r's memory, for a report its node accepted accepted batches for, finalSeen and nodeRestarted
// as the node counted them: the one derivation the node makes as it records a report and the operator's
// backfill makes of a report kept before.
func MemoryOf(r *Report, accepted int64, finalSeen, nodeRestarted bool) Memory {
	peak, ok := PeakMemory(r)

	return Memory{KeptWhole: KeptWhole(r, accepted, finalSeen, nodeRestarted), Samples: int64(len(r.Samples)),
		Peak: peak, HasPeak: ok}
}

// DecodeMemory is the memory of a report's encoded bytes as its head decodes, and false for no bytes or a
// head that does not decode, which a reader then judges itself: what the node keeps beside a report it
// records, and the operator's backfill beside one kept before.
func DecodeMemory(data []byte, accepted int64, finalSeen, nodeRestarted bool) (Memory, bool) {
	if len(data) == 0 {
		return Memory{}, false
	}

	head, err := DecodeHead(data)
	if err != nil {
		return Memory{}, false
	}

	return MemoryOf(&head, accepted, finalSeen, nodeRestarted), true
}
