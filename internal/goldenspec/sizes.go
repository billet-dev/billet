package goldenspec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"gopkg.in/yaml.v3"

	"github.com/billet-dev/billet/internal/config"
)

// The bounds a repository's golden sizes are held to (#519).
const (
	// MaxSizes bounds how many sizes a repository declares, each a golden built of its own.
	MaxSizes = 8
	// MaxSizeVCPU bounds one size's vCPUs; the deployment's own server.workspaces.max_vcpu and
	// max_memory bound it further where the build is admitted.
	MaxSizeVCPU = 128
	// MinSizeMemory is the least memory a size may name.
	MinSizeMemory = 512 * config.MiB
)

// Size is one shape a repository's golden is built in (#519): a name a person chooses it by, and
// the vCPUs and memory its golden, and every workspace restored from it, runs with. A golden's
// memory is captured at its shape, so each size is a golden of its own.
type Size struct {
	Name   string          `json:"name"`
	VCPU   int             `json:"vcpu"`
	Memory config.ByteSize `json:"memory"`
}

// Sizes is the sizes a repository declares, in the order it declares them: the first is the one a
// create that names no size starts from.
//
// NOT PART OF THE CANONICAL ENCODING: what a golden is built from is what the node and the guest
// are handed, and its size is already the shape its build is given, so the list is the control
// plane's alone, recorded beside the declaration by its own encoding, as a rebuild is.
type Sizes []Size

// fileSize is a size as written.
type fileSize struct {
	Name   string          `yaml:"name"`
	VCPU   int             `yaml:"vcpu"`
	Memory config.ByteSize `yaml:"memory"`
}

// sizeName is a size's name: a short lowercase label.
var sizeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// parseSizes reads `sizes:` as written: absent is nil; anything present is a list of one to
// MaxSizes sizes, never a null, an empty list or a scalar, which would read as a choice nobody can
// see.
func parseSizes(node yaml.Node) (Sizes, error) {
	if node.Kind == 0 {
		return nil, nil
	}

	if node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%w: sizes is a list of {name, vcpu, memory}", ErrRefused)
	}

	if len(node.Content) > MaxSizes {
		return nil, fmt.Errorf("%w: sizes names %d sizes, past %d", ErrRefused, len(node.Content), MaxSizes)
	}

	var f []fileSize
	if err := decodeStrict(&node, &f); err != nil {
		return nil, fmt.Errorf("%w: sizes does not read: %w", ErrRefused, boundedErr(err))
	}

	out := make(Sizes, 0, len(f))
	for _, s := range f {
		out = append(out, Size(s))
	}

	return out, nil
}

// Check holds sizes to every rule: what Parse refuses, and what a recorded list read back must
// still pass.
func (s Sizes) Check() error {
	if err := errors.Join(s.refusals()...); err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}

	return nil
}

// refusals is each rule the sizes break.
func (s Sizes) refusals() []error {
	var errs []error

	switch n := len(s); {
	case n == 0:
		errs = append(errs, errors.New("sizes is a list of one or more sizes, or absent"))
	case n > MaxSizes:
		errs = append(errs, fmt.Errorf("sizes names %d sizes, past %d", n, MaxSizes))
	}

	for i, z := range s {
		if i >= MaxSizes {
			break
		}

		if !sizeName.MatchString(z.Name) {
			errs = append(errs, fmt.Errorf("sizes: %q is a size's name, 1 to 32 lowercase letters, digits and "+
				"inner hyphens", bounded(z.Name)))
		}

		if z.VCPU < 1 || z.VCPU > MaxSizeVCPU {
			errs = append(errs, fmt.Errorf("sizes: %s names %d vCPUs, and a size has 1 to %d", bounded(z.Name),
				z.VCPU, MaxSizeVCPU))
		}

		if z.Memory < MinSizeMemory || z.Memory%config.MiB != 0 {
			errs = append(errs, fmt.Errorf("sizes: %s names %s of memory, and a size has %s or more, in whole "+
				"MiB", bounded(z.Name), z.Memory, MinSizeMemory))
		}

		for _, earlier := range s[:i] {
			switch {
			case earlier.Name == z.Name:
				errs = append(errs, fmt.Errorf("sizes names %q twice", bounded(z.Name)))
			case earlier.VCPU == z.VCPU && earlier.Memory == z.Memory:
				errs = append(errs, fmt.Errorf("sizes: %s and %s are one shape, which one golden is",
					bounded(earlier.Name), bounded(z.Name)))
			}
		}
	}

	return errs
}

// Named is the size named name, and whether one is.
func (s Sizes) Named(name string) (Size, bool) {
	for _, z := range s {
		if z.Name == name {
			return z, true
		}
	}

	return Size{}, false
}

// Shaped is the size of vcpu and memory, and whether one is.
func (s Sizes) Shaped(vcpu int, memory config.ByteSize) (Size, bool) {
	for _, z := range s {
		if z.VCPU == vcpu && z.Memory == memory {
			return z, true
		}
	}

	return Size{}, false
}

// Encode is the sizes' canonical encoding, which the ledger records beside a golden's declaration.
func (s Sizes) Encode() ([]byte, error) {
	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	if err := enc.Encode([]Size(s)); err != nil {
		return nil, fmt.Errorf("goldenspec: encode the golden's sizes: %w", err)
	}

	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// maxSizesEncoded bounds a recorded list: every size at its bounds.
const maxSizesEncoded = MaxSizes * 128

// DecodeSizes reads recorded sizes back and holds them to every rule again, as their canonical
// encoding or not at all.
func DecodeSizes(raw []byte) (Sizes, error) {
	if len(raw) == 0 || len(raw) > maxSizesEncoded {
		return nil, fmt.Errorf("%w: encoded sizes are 1 to %d bytes", ErrRefused, maxSizesEncoded)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var s Sizes
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("%w: the encoded sizes do not read: %w", ErrRefused, boundedErr(err))
	}

	if err := s.Check(); err != nil {
		return nil, err
	}

	canonical, err := s.Encode()
	if err != nil {
		return nil, err
	}

	if !bytes.Equal(canonical, raw) {
		return nil, fmt.Errorf("%w: the encoded sizes are not in their canonical encoding", ErrRefused)
	}

	return s, nil
}
