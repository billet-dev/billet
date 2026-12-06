package application

import (
	"errors"
	"strings"
	"unicode"
)

// A PUNYCODE LABEL (RFC 3492) is how a DNS name carries a character beyond ASCII: xn-- and
// an encoding a browser decodes and checks before it asks for the name. An allowed host
// written with one must be the canonical encoding of lower-case letters, digits and marks:
// one that does not decode, decodes to nothing beyond ASCII, to a capital, a symbol or a dot,
// begins with a mark, or does not encode back to the same bytes is refused. A label this
// admits may still be one a browser's fuller rules (UTS #46: normalisation, mapped and
// joining characters, bidirectional text) refuse; such a host is never reached, which fails
// closed. This is RFC 3492's own algorithm, written here because this package imports only
// the standard library.

const (
	punyBase        = 36
	punyTMin        = 1
	punyTMax        = 26
	punySkew        = 38
	punyDamp        = 700
	punyInitialBias = 72
	punyInitialN    = 128
)

var errPunycode = errors.New("application: not a punycode encoding")

// punycodeLabel says label (xn-- and its encoding) is the canonical encoding of a name of
// lower-case letters, digits, marks and hyphens, held to IDNA's hyphen and mark rules,
// holding at least one character beyond ASCII.
func punycodeLabel(label string) bool {
	body, ok := strings.CutPrefix(label, "xn--")
	if !ok || body == "" {
		return false
	}

	runes, err := punyDecode(body)
	if err != nil {
		return false
	}

	// IDNA'S HYPHEN AND MARK RULES (RFC 5891 4.2.3.1, 4.2.3.2): no label begins with a mark,
	// begins or ends with a hyphen, or holds two hyphens third and fourth, as a nested xn-- does.
	switch {
	case len(runes) == 0 || unicode.IsMark(runes[0]):
		return false
	case runes[0] == '-' || runes[len(runes)-1] == '-':
		return false
	case len(runes) >= 4 && runes[2] == '-' && runes[3] == '-':
		return false
	}

	beyond := false

	for _, r := range runes {
		switch {
		case r >= 0x80:
			beyond = true
		case r == '-' || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			continue
		default:
			return false
		}

		if unicode.IsUpper(r) || unicode.IsTitle(r) ||
			(!unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)) {
			return false
		}
	}

	if !beyond {
		return false
	}

	encoded, err := punyEncode(runes)

	return err == nil && encoded == body
}

func punyAdapt(delta, numPoints int, first bool) int {
	if first {
		delta /= punyDamp
	} else {
		delta /= 2
	}

	delta += delta / numPoints

	k := 0
	for delta > ((punyBase-punyTMin)*punyTMax)/2 {
		delta /= punyBase - punyTMin
		k += punyBase
	}

	return k + (punyBase-punyTMin+1)*delta/(delta+punySkew)
}

func punyDigit(c byte) (int, bool) {
	switch {
	case c >= 'a' && c <= 'z':
		return int(c - 'a'), true
	case c >= '0' && c <= '9':
		return int(c-'0') + 26, true
	}

	return 0, false
}

func punyThreshold(k, bias int) int {
	switch {
	case k <= bias:
		return punyTMin
	case k >= bias+punyTMax:
		return punyTMax
	}

	return k - bias
}

// punyDecode is RFC 3492's decoding of a lower-case encoding, bounded so no input loops or
// overflows.
func punyDecode(s string) ([]rune, error) {
	var out []rune

	pos := 0
	if i := strings.LastIndexByte(s, '-'); i >= 0 {
		for _, c := range []byte(s[:i]) {
			if c >= 0x80 {
				return nil, errPunycode
			}

			out = append(out, rune(c))
		}

		pos = i + 1
	}

	n, bias, i := punyInitialN, punyInitialBias, 0

	for pos < len(s) {
		oldI, w := i, 1

		for k := punyBase; ; k += punyBase {
			if pos >= len(s) {
				return nil, errPunycode
			}

			digit, ok := punyDigit(s[pos])
			pos++

			if !ok || digit > (1<<30-i)/w {
				return nil, errPunycode
			}

			i += digit * w

			t := punyThreshold(k, bias)
			if digit < t {
				break
			}

			if w > (1<<30)/(punyBase-t) {
				return nil, errPunycode
			}

			w *= punyBase - t
		}

		bias = punyAdapt(i-oldI, len(out)+1, oldI == 0)

		if i/(len(out)+1) > unicode.MaxRune-n {
			return nil, errPunycode
		}

		n += i / (len(out) + 1)
		i %= len(out) + 1

		if n > unicode.MaxRune || (n >= 0xD800 && n <= 0xDFFF) {
			return nil, errPunycode
		}

		out = append(out[:i], append([]rune{rune(n)}, out[i:]...)...)
		i++
	}

	return out, nil
}

// punyEncode is RFC 3492's encoding of runes.
func punyEncode(runes []rune) (string, error) {
	var b strings.Builder

	basic := 0

	for _, r := range runes {
		if r < 0x80 {
			b.WriteRune(r)
			basic++
		}
	}

	if basic > 0 {
		b.WriteByte('-')
	}

	n, delta, bias, h := punyInitialN, 0, punyInitialBias, basic

	for h < len(runes) {
		m := int(unicode.MaxRune) + 1
		for _, r := range runes {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}

		// DIVIDED BEFORE IT IS MULTIPLIED, so no slice of runes overflows the check itself.
		if m > int(unicode.MaxRune) || m-n > (1<<30-delta)/(h+1) {
			return "", errPunycode
		}

		delta += (m - n) * (h + 1)
		n = m

		for _, r := range runes {
			if int(r) < n {
				delta++
			}

			if int(r) != n {
				continue
			}

			q := delta

			for k := punyBase; ; k += punyBase {
				t := punyThreshold(k, bias)
				if q < t {
					break
				}

				b.WriteByte(punyEncodeDigit(t + (q-t)%(punyBase-t)))
				q = (q - t) / (punyBase - t)
			}

			b.WriteByte(punyEncodeDigit(q))
			bias = punyAdapt(delta, h+1, h == basic)
			delta = 0
			h++
		}

		delta++
		n++
	}

	return b.String(), nil
}

func punyEncodeDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}

	return byte('0' + d - 26)
}
