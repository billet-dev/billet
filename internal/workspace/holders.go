package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

// THE PROCESSES HOLDING A WORKSPACE'S HOME, AS ITS GUEST NAMED THEM (#514): what a suspension
// refused for them answers, or what one its owner asked to end them ended. Every word is the
// guest's, never billet's: shown labelled as the guest's, decided nothing from, quoted in no error.
// Bounded as the guest's checkout service bounds its answer (guestcheckout.MaxHolders and MaxName,
// which a test holds equal), and held to those bounds again wherever the plane reads them, since a
// strict decoder bounds no length.

const (
	// MaxHolders is the most holders named; any beyond are only counted (Holders.More).
	MaxHolders = 8
	// MaxHolderName is the most bytes of a holder's user, command or path.
	MaxHolderName = 200
	// MaxHoldersMore is the most counted beyond those named.
	MaxHoldersMore = 1 << 30
	// maxHolderPID is the most a Linux pid may be (PID_MAX_LIMIT).
	maxHolderPID = 1 << 22
)

// Holder is one process holding a workspace's home, as its guest named it.
type Holder struct {
	PID     int    `json:"pid"`
	User    string `json:"user"`
	Command string `json:"command"`
	Path    string `json:"path"`
}

// Holders are the holders a guest named, at most MaxHolders, and how many more it counted.
type Holders struct {
	Named []Holder `json:"named,omitempty"`
	More  int      `json:"more,omitempty"`
}

// ErrHolders is holders a guest's checkout service would not answer.
var ErrHolders = errors.New("workspace: holders the guest would not name")

// Count is how many hold the home, those named and those counted.
func (h Holders) Count() int { return len(h.Named) + h.More }

// Empty says no process was named or counted.
func (h Holders) Empty() bool { return h.Count() == 0 }

// Check refuses holders past the bounds, or a name that is empty or not printable: a pid that is
// not one, more counted while fewer than MaxHolders are named, or more counted than MaxHoldersMore.
func (h Holders) Check() error {
	switch {
	case len(h.Named) > MaxHolders:
		return fmt.Errorf("%w: more than %d named", ErrHolders, MaxHolders)
	case h.More < 0 || h.More > MaxHoldersMore:
		return fmt.Errorf("%w: a count beyond those named outside 0 to %d", ErrHolders, MaxHoldersMore)
	case h.More > 0 && len(h.Named) < MaxHolders:
		return fmt.Errorf("%w: more counted while fewer than %d are named", ErrHolders, MaxHolders)
	}

	for _, one := range h.Named {
		if one.PID <= 0 || one.PID > maxHolderPID {
			return fmt.Errorf("%w: a pid that is not one", ErrHolders)
		}

		for _, field := range []string{one.User, one.Command, one.Path} {
			if field == "" || len(field) > MaxHolderName || !holderPrintable(field) {
				return fmt.Errorf("%w: a name that is empty, longer than %d bytes or not printable", ErrHolders,
					MaxHolderName)
			}
		}
	}

	return nil
}

// Encode is h as the ledger records it, "" for none; holders past Check are refused.
func (h Holders) Encode() (string, error) {
	if err := h.Check(); err != nil {
		return "", err
	}

	if h.Empty() {
		return "", nil
	}

	raw, err := json.Marshal(h)
	if err != nil {
		return "", err
	}

	return string(raw), nil
}

// DecodeHolders reads what Encode wrote, strictly: one object of its fields alone, held to Check.
// "" is none.
func DecodeHolders(s string) (Holders, error) {
	if s == "" {
		return Holders{}, nil
	}

	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.DisallowUnknownFields()

	var h Holders
	if err := dec.Decode(&h); err != nil {
		return Holders{}, fmt.Errorf("%w: %w", ErrHolders, err)
	}

	if dec.More() {
		return Holders{}, fmt.Errorf("%w: more after the holders", ErrHolders)
	}

	if err := h.Check(); err != nil {
		return Holders{}, err
	}

	return h, nil
}

// holderPrintable says s is UTF-8 with no control character, as the guest writes a name.
func holderPrintable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}

	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}

	return true
}
