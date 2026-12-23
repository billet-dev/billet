// Package kmsg reads the kernel's log, /dev/kmsg, as records: the one reader and the one
// parser of it, for a fork's barrier in a guest (internal/guestunique), what a guest's
// kernel says of its owner's home (internal/guesthome), a Lambda
// MicroVM's proof of a fork (internal/guestmicrovm) and a node's root pool
// (internal/thinroot). A leaf: the standard library and x/sys/unix.
package kmsg

import (
	"strconv"
	"strings"
)

// ForkReseed is the record the kernel logs when it reseeds its random number generator
// on a VMGenID notification, a restore from a snapshot (drivers/char/random.c's
// add_vmfork_randomness): what a fork's barrier counts.
const ForkReseed = "random: crng reseeded due to virtual machine fork"

// Record is one record of the kernel's own log: its sequence number, its time in
// microseconds since boot as the kernel stamped it, and its message.
type Record struct {
	Seq     uint64
	Micros  uint64
	Message string
}

// Log is what one read of the kernel's log found: the kernel's own records, oldest first;
// the sequence number of the first record of any facility the read reached, and of the
// last; and whether a record was overwritten while the read went on past its first, or one
// past its first could not be parsed, so that a sequence number after First may be
// missing from Records.
type Log struct {
	Records     []Record
	First, Last uint64
	Read        bool
	Lost        bool
}

// Holds answers whether the read holds every record of the kernel's own after seq: it
// reached the record right after seq, or one before it, and lost none past its first,
// overwritten or unparsed.
func (l Log) Holds(seq uint64) bool {
	return l.Read && !l.Lost && l.First <= seq+1
}

// Parse reads one record of /dev/kmsg:
// "PRIORITY,SEQUENCE,TIMESTAMP,FLAGS;MESSAGE", the message up to the first newline, and
// after it lines of the record's dictionary, which are not the message. The header
// holds no ';', so the first ends it; the kernel escapes a newline or anything
// unprintable in the message itself. Only the kernel's own record is one.
func Parse(raw []byte) (Record, bool) {
	r, kernel, ok := parse(raw)

	return r, ok && kernel
}

// parse is Parse, answering a record of any facility with whether it is the kernel's.
func parse(raw []byte) (Record, bool, bool) {
	head, rest, ok := strings.Cut(string(raw), ";")
	if !ok {
		return Record{}, false, false
	}

	fields := strings.Split(head, ",")
	if len(fields) < 4 {
		return Record{}, false, false
	}

	priority, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return Record{}, false, false
	}

	seq, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return Record{}, false, false
	}

	micros, err := strconv.ParseUint(fields[2], 10, 64)
	if err != nil {
		return Record{}, false, false
	}

	message, _, _ := strings.Cut(rest, "\n")

	// THE KERNEL'S OWN, facility 0: a process with /dev/kmsg open for writing can log a
	// record with any message, under a facility of its own.
	return Record{Seq: seq, Micros: micros, Message: message}, priority>>3 == 0, true
}
