package lease

import (
	"errors"
	"fmt"
	"time"
)

// GuestReportCodec is the one encoding of a guest report's Data this control
// plane keeps. The node writes it and the reader that decodes it is the node's
// own counterpart; the ledger never decodes it.
const GuestReportCodec = 1

// MaxGuestReportBytes bounds one lease's encoded guest report. Base64 makes it
// about 350 KiB on the wire, well inside the node wire's 1 MiB body limit.
const MaxGuestReportBytes = 256 << 10

// TestResultsCodec is the one encoding of a guest report's Tests this control plane
// keeps, and MaxTestResultsBytes bounds them. Base64 makes them about 87 KiB on the
// wire, which the node wire's 1 MiB body holds beside Data.
const (
	TestResultsCodec    = 1
	MaxTestResultsBytes = 64 << 10
)

// MaxGuestAgentVersion bounds the agent's version string, in bytes.
const MaxGuestAgentVersion = 64

// MaxGuestSchema bounds the schema number an agent may claim.
const MaxGuestSchema = 1<<16 - 1

// GuestReport is what the agent inside a job's guest told the node about the
// job, as the node collected it, carried to the ledger once when the compute is
// destroyed (VersionGuestReport).
//
// THE GUEST'S OWN, UNVERIFIED VIEW. The job is root in its VM and can say
// anything through the agent, so nothing in Data, AgentVersion or Schema may
// drive a decision about capacity, fencing, identity, custody or destruction;
// they are kept for a reader, labelled as the guest's. What the node itself
// counted (the batches it accepted and refused, the bytes it dropped, whether
// it saw the hello and the final batch, whether it restarted, and when on its
// own clock the first and last batch arrived) is the node's view of that
// channel, and is no more a measurement of the job than Data is.
//
// NEVER FOLDED INTO JobUsage, whose source is the host alone.
type GuestReport struct {
	// AgentVersion is what the agent said it is in its hello, empty when it said
	// nothing; Schema is the report's, which says how its process rows were
	// measured (guestreport.SchemaThreadIO, or SchemaBase), zero when there is none.
	AgentVersion string `json:"agent_version"`
	Schema       int    `json:"schema"`
	// Codec names how Data is encoded (GuestReportCodec), and Data is the
	// agent's batches as the node encoded them, opaque to the control plane and
	// at most MaxGuestReportBytes.
	Codec int    `json:"codec"`
	Data  []byte `json:"data"`
	// TestsCodec names how Tests is encoded (TestResultsCodec), and Tests is the
	// job's test suites and cases as the node encoded them, opaque to the control
	// plane and at most MaxTestResultsBytes; both are empty for a job that reported
	// no cases or a pairing below VersionJobTests. The ledger keeps them apart from
	// Data, for longer.
	TestsCodec int    `json:"tests_codec,omitempty"`
	Tests      []byte `json:"tests,omitempty"`
	// Accepted and Refused count the batches the node took from the agent and
	// the ones it would not take; DroppedBytes is what it took and could not
	// keep within Data's bound.
	Accepted     int64 `json:"accepted"`
	Refused      int64 `json:"refused"`
	DroppedBytes int64 `json:"dropped_bytes"`
	// Hello says the agent introduced itself, FinalSeen that its last batch
	// arrived, and NodeRestarted that the node's process restarted while the job
	// ran, so what it holds starts there.
	Hello         bool `json:"hello"`
	FinalSeen     bool `json:"final_seen"`
	NodeRestarted bool `json:"node_restarted"`
	// FirstReceived and LastReceived are when the first and last batch arrived,
	// on the node's clock; both zero when none did.
	FirstReceived time.Time `json:"first_received"`
	LastReceived  time.Time `json:"last_received"`
	// Memory is the guest's memory peak as its node read it from Data (#1043), nil where the node derived
	// none: a node below VersionGuestMemory, or a report with no Data. The guest's own unverified view,
	// which the ledger keeps as given beside the report.
	Memory *GuestMemory `json:"memory,omitempty"`
}

// GuestMemory is what a node read of a job's guest memory from the report it encoded (#1043), by the
// rules the readers judge a report by: KeptWhole says the report is complete, Samples is how many samples
// it holds, and PeakUsedBytes of PeakTotalBytes is the sample whose memory in use was the largest fraction
// of what the VM saw, both zero where no sample said one.
type GuestMemory struct {
	KeptWhole      bool  `json:"kept_whole"`
	Samples        int64 `json:"samples"`
	PeakUsedBytes  int64 `json:"peak_used_bytes,omitempty"`
	PeakTotalBytes int64 `json:"peak_total_bytes,omitempty"`
}

// Peak is the memory peak's used and total bytes, and whether a sample said one.
func (m *GuestMemory) Peak() (int64, int64, bool) {
	return m.PeakUsedBytes, m.PeakTotalBytes, m.PeakTotalBytes > 0
}

// Validate refuses a memory peak the ledger could not keep faithfully: a negative count, or a peak whose
// used is negative or past its total, or used with no total.
func (m *GuestMemory) Validate() error {
	switch {
	case m.Samples < 0:
		return errors.New("alloc: a guest memory peak has a negative sample count")
	case m.PeakTotalBytes == 0 && m.PeakUsedBytes != 0:
		return errors.New("alloc: a guest memory peak has a used size with no total")
	case m.PeakTotalBytes > 0 && m.Samples == 0:
		return errors.New("alloc: a guest memory peak was read from no sample")
	case m.PeakTotalBytes < 0 || m.PeakUsedBytes < 0 || m.PeakUsedBytes > m.PeakTotalBytes:
		return errors.New("alloc: a guest memory peak's sizes are not a part of a whole")
	}

	return nil
}

// Validate refuses a guest report the ledger could not keep faithfully: Data
// over its bound, an encoding this control plane does not know, a version that
// is not one short line of printable ASCII, a schema out of range, a negative
// count, or arrival times that are one-sided, out of order or outside what a
// timestamp can spell.
func (g GuestReport) Validate() error {
	if g.Codec != GuestReportCodec {
		return fmt.Errorf("alloc: guest report codec %d is not one this control plane keeps", g.Codec)
	}
	if len(g.Data) > MaxGuestReportBytes {
		return fmt.Errorf("alloc: a guest report of %d bytes is over the %d byte bound",
			len(g.Data), MaxGuestReportBytes)
	}
	if err := g.validateTests(); err != nil {
		return err
	}
	// NO SPACE AND NO CONTROL CHARACTER, because a reader prints it on one line
	// beside fields the guest does not control. The refusal names where, never
	// what: the guest wrote it, and a refusal travels back to the node and into
	// its log.
	if len(g.AgentVersion) > MaxGuestAgentVersion {
		return fmt.Errorf("alloc: a guest agent version of %d bytes is over the %d byte bound",
			len(g.AgentVersion), MaxGuestAgentVersion)
	}
	for i := range len(g.AgentVersion) {
		if c := g.AgentVersion[i]; c <= ' ' || c > '~' {
			return fmt.Errorf("alloc: the guest agent version is not printable ASCII at byte %d", i)
		}
	}
	if g.Schema < 0 || g.Schema > MaxGuestSchema {
		// THE RANGE, NOT THE VALUE: the guest chose it.
		return fmt.Errorf("alloc: a guest report's schema is outside 0 to %d", MaxGuestSchema)
	}
	if g.Accepted < 0 || g.Refused < 0 || g.DroppedBytes < 0 {
		return fmt.Errorf("alloc: a guest report has a negative count (accepted %d, refused %d, "+
			"dropped %d bytes)", g.Accepted, g.Refused, g.DroppedBytes)
	}
	if g.Memory != nil {
		if err := g.validateMemory(); err != nil {
			return err
		}
	}

	return g.validateTimes()
}

// validateMemory refuses a memory peak its own report contradicts, read from what the report says of itself
// and never from its bytes: a peak with no bytes to be read from, or one kept whole of a report whose node
// accepted nothing, missed the agent's last batch or restarted, which no reader would judge complete.
func (g GuestReport) validateMemory() error {
	if err := g.Memory.Validate(); err != nil {
		return err
	}

	switch {
	case len(g.Data) == 0:
		return errors.New("alloc: a guest memory peak was read from a report with no bytes")
	case g.Memory.KeptWhole && (g.Accepted <= 0 || !g.FinalSeen || g.NodeRestarted):
		return fmt.Errorf("alloc: a guest memory peak says its report was kept whole, and its report says "+
			"accepted %d, final %t, node restarted %t", g.Accepted, g.FinalSeen, g.NodeRestarted)
	}

	return nil
}

// validateTests refuses test results the ledger could not keep faithfully: an
// encoding this control plane does not know, a codec naming nothing, or bytes over
// their bound.
func (g GuestReport) validateTests() error {
	switch {
	case g.TestsCodec == 0 && len(g.Tests) == 0:
		return nil
	case g.TestsCodec != TestResultsCodec:
		return fmt.Errorf("alloc: test results codec %d is not one this control plane keeps", g.TestsCodec)
	case len(g.Tests) == 0:
		return errors.New("alloc: a guest report names a test results codec and carries none")
	case len(g.Tests) > MaxTestResultsBytes:
		return fmt.Errorf("alloc: test results of %d bytes are over the %d byte bound",
			len(g.Tests), MaxTestResultsBytes)
	}

	return nil
}

// WithoutTests is the report a wire below VersionJobTests carries.
func (g GuestReport) WithoutTests() GuestReport {
	g.TestsCodec, g.Tests = 0, nil

	return g
}

// WithoutMemory is g without its memory peak, for a plane whose wire predates it.
func (g GuestReport) WithoutMemory() GuestReport {
	g.Memory = nil

	return g
}

func (g GuestReport) validateTimes() error {
	// THE WALL CLOCK IN UTC, which is all the wire and the ledger keep: a
	// monotonic reading would order two times a clock step had reversed, and
	// the report would then be kept in-process and refused once it crossed the
	// wire.
	first, last := g.FirstReceived.UTC().Round(0), g.LastReceived.UTC().Round(0)
	if first.IsZero() && last.IsZero() {
		return nil
	}
	if first.IsZero() || last.IsZero() {
		return fmt.Errorf("alloc: a guest report names one arrival time and not the other "+
			"(first %s, last %s)", first.Format(time.RFC3339Nano), last.Format(time.RFC3339Nano))
	}
	// A YEAR RFC 3339 CAN SPELL, or the wire refuses to encode it and the
	// ledger to read it back.
	for _, t := range []time.Time{first, last} {
		if y := t.Year(); y < 1 || y > 9999 {
			return fmt.Errorf("alloc: a guest report's arrival time is in the year %d", y)
		}
	}
	if first.After(last) {
		return fmt.Errorf("alloc: a guest report's first batch arrived after its last (%s after %s)",
			first.Format(time.RFC3339Nano), last.Format(time.RFC3339Nano))
	}

	return nil
}
