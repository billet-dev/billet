package hostupgrade

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

const (
	// maxFailureBytes bounds the failure's text as the journal's JSON writes it, where
	// one byte can become six. The rest of a journal is about a kilobyte.
	maxFailureBytes = 16 << 10
	// failureHead and failureTail are what is kept of a longer one: how it begins names
	// what failed, and a program that refuses says why last.
	failureHead = 4 << 10
	failureTail = maxFailureBytes - failureHead - 256
)

// failureLeftOut stands for a failure whose text the journal has no room for. Never
// empty: a journal without a failure is resumed as an upgrade and not as a rollback.
const failureLeftOut = "the failure's text was too long for this journal and is left out"

// render is the journal as Write puts it on the disk, always within what ReadJournal
// accepts: a journal that cannot be read back is one no resume can act on.
func (j *Journal) render() ([]byte, error) {
	kept := *j
	kept.Failure = boundedFailure(j.Failure)

	body, err := encodeJournal(&kept)
	if err != nil || len(body) <= maxJournalBytes {
		return body, err
	}

	if kept.Failure != "" {
		kept.Failure = failureLeftOut

		body, err = encodeJournal(&kept)
		if err != nil || len(body) <= maxJournalBytes {
			return body, err
		}
	}

	// REFUSED, AS A FULL DISK WOULD REFUSE IT, which leaves the journal before it on the
	// disk. Nothing but the failure is long: the parts' times grow by one short entry each
	// time a committed upgrade is resumed and its services do not stay up.
	return nil, fmt.Errorf("hostupgrade: the recovery journal would be %d bytes, more than the %d "+
		"that can be read back, so it is not written and the one before it stays", len(body), maxJournalBytes)
}

func encodeJournal(j *Journal) ([]byte, error) {
	body, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("hostupgrade: render the recovery journal: %w", err)
	}

	return append(body, '\n'), nil
}

// boundedFailure is text as it is, or the beginning and the end of one too long to keep.
func boundedFailure(text string) string {
	if headWithin(text, maxFailureBytes) == len(text) {
		return text
	}

	head := text[:headWithin(text, failureHead)]
	tail := text[tailWithin(text, failureTail):]

	return fmt.Sprintf("%s\n[%d bytes of this failure are left out of the journal]\n%s",
		head, len(text)-len(head)-len(tail), tail)
}

// headWithin is where the longest beginning of text ends that JSON writes in at most
// budget bytes.
func headWithin(text string, budget int) int {
	end := 0
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if budget -= jsonBytes(r, size); budget < 0 {
			break
		}
		end += size
	}

	return end
}

// tailWithin is where the longest end of text begins that JSON writes in at most
// budget bytes.
func tailWithin(text string, budget int) int {
	start := len(text)
	for start > 0 {
		r, size := utf8.DecodeLastRuneInString(text[:start])
		if budget -= jsonBytes(r, size); budget < 0 {
			break
		}
		start -= size
	}

	return start
}

// jsonBytes is the most encoding/json writes for one rune of a string: a control
// character, a byte that is no UTF-8 and what it escapes for HTML become six bytes.
func jsonBytes(r rune, size int) int {
	switch {
	case r == '"' || r == '\\' || r == '\n' || r == '\r' || r == '\t':
		return 2
	case r < ' ' || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029' || r == utf8.RuneError:
		return 6
	default:
		return size
	}
}
