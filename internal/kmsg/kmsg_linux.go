//go:build linux

package kmsg

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// Read reads every record the kernel's log still holds, oldest first, from /dev/kmsg
// opened afresh, which starts at the oldest record kept: one record a read, a record
// overwritten while it was read skipped (EPIPE), and the end EAGAIN. A log written as fast
// as it is read is read for at most bound: what was read, and an error.
func Read(bound time.Duration) (Log, error) {
	fd, err := unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return Log{}, err
	}
	defer unix.Close(fd)

	return readLog(func(buf []byte) (int, error) { return unix.Read(fd, buf) }, bound, time.Now)
}

// readLog is Read's loop over read, one record a call, as /dev/kmsg answers.
func readLog(read func([]byte) (int, error), bound time.Duration, now func() time.Time) (Log, error) {
	var log Log

	buf := make([]byte, 8192)
	began := now()

	for {
		// A LOG THAT DOES NOT END is not read to its end: every read counts, a record of
		// another facility's and an overwritten one among them, and so does what passed.
		if now().Sub(began) > bound {
			return log, errors.New("the kernel's log did not end")
		}

		n, err := read(buf)

		switch {
		case errors.Is(err, unix.EAGAIN):
			return log, nil
		case errors.Is(err, unix.EPIPE):
			// AN OVERWRITTEN RECORD before the first read is where the log now begins;
			// after it, a range of records the read will never see.
			log.Lost = log.Lost || log.Read

			continue
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return log, err
		}

		r, kernel, ok := parse(buf[:n])
		if !ok {
			// A RECORD THIS PARSER CANNOT READ is a record the read does not hold: what it
			// says of what follows the first read is could-not-tell, never whole.
			log.Lost = log.Read || log.Lost

			continue
		}

		if !log.Read {
			log.First, log.Read = r.Seq, true
		}

		log.Last = r.Seq

		if kernel {
			log.Records = append(log.Records, r)
		}
	}
}
