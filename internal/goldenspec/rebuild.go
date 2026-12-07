package goldenspec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"
)

// The bounds a rebuild is held to (#1588).
const (
	// MaxRebuildPaths bounds when_changed: the paths that, beside the declaration, say a
	// golden is stale.
	MaxRebuildPaths = 32
	// MinRebuildEvery and MaxRebuildEvery bound a rebuild's cadence.
	MinRebuildEvery = 24 * time.Hour
	MaxRebuildEvery = 90 * 24 * time.Hour
)

// Rebuild is a repository's opt-in to its golden being rebuilt when its default branch
// changes what the golden was built from (#1588): the declaration itself always, and each of
// WhenChanged, an exact path in the repository; and, when Every is not zero, once the
// newest golden is that old whatever changed. It acts only where the operator's policy turns
// rebuilds on (server.workspaces.goldens.rebuild).
//
// NOT PART OF THE CANONICAL ENCODING: what a golden is built from is what the node and the
// guest are handed, and a rebuild is the control plane's alone, recorded beside it by its own
// encoding, so a declaration naming one hands a node or a guest exactly what it did before.
type Rebuild struct {
	WhenChanged []string      `json:"when_changed"`
	Every       time.Duration `json:"every,omitempty"`
}

// fileRebuild is a rebuild as written.
type fileRebuild struct {
	WhenChanged []string `yaml:"when_changed"`
	Every       string   `yaml:"every"`
}

// everyRule is a cadence as written: a whole number of days.
var everyRule = regexp.MustCompile(`^[1-9][0-9]{0,2}d$`)

// parseRebuild reads `rebuild:` as written: absent is nil; anything present is a mapping,
// `{}` watching the declaration alone, never a null or a scalar, which would otherwise read
// as an opt-in nobody can see.
func parseRebuild(node yaml.Node) (*Rebuild, error) {
	if node.Kind == 0 {
		return nil, nil //nolint:nilnil // no rebuild is a state, not an error
	}

	if node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%w: rebuild is a mapping, {} to watch the declaration alone, or "+
			"{when_changed: [paths], every: 7d}", ErrRefused)
	}

	var f fileRebuild
	if err := decodeStrict(&node, &f); err != nil {
		return nil, fmt.Errorf("%w: rebuild does not read: %w", ErrRefused, boundedErr(err))
	}

	r := &Rebuild{WhenChanged: nonNil(f.WhenChanged)}

	if f.Every != "" {
		if !everyRule.MatchString(f.Every) {
			return nil, fmt.Errorf("%w: rebuild.every %q is a whole number of days, such as 7d", ErrRefused,
				bounded(f.Every))
		}

		days, err := strconv.Atoi(f.Every[:len(f.Every)-1])
		if err != nil {
			return nil, fmt.Errorf("%w: rebuild.every %q is a whole number of days, such as 7d", ErrRefused,
				bounded(f.Every))
		}

		r.Every = time.Duration(days) * 24 * time.Hour
	}

	return r, nil
}

// Check holds a rebuild to every rule: what Parse refuses, and what a recorded one read back
// must still pass.
func (r Rebuild) Check() error {
	if err := errors.Join(r.refusals()...); err != nil {
		return fmt.Errorf("%w: %w", ErrRefused, err)
	}

	return nil
}

// refusals is each rule the rebuild breaks.
func (r Rebuild) refusals() []error {
	var errs []error

	if r.WhenChanged == nil {
		errs = append(errs, errors.New("rebuild.when_changed is a list, empty to watch the declaration alone"))
	}

	if n := len(r.WhenChanged); n > MaxRebuildPaths {
		errs = append(errs, fmt.Errorf("rebuild.when_changed names %d paths, past %d", n, MaxRebuildPaths))
	}

	for i, p := range r.WhenChanged {
		if i >= MaxRebuildPaths {
			break
		}

		switch err := checkPath(p); {
		case err != nil:
			errs = append(errs, fmt.Errorf("rebuild.when_changed: %w", err))
		case slices.Contains(r.WhenChanged[:i], p):
			errs = append(errs, fmt.Errorf("rebuild.when_changed names %q twice", bounded(p)))
		}
	}

	if r.Every != 0 && (r.Every < MinRebuildEvery || r.Every > MaxRebuildEvery || r.Every%(24*time.Hour) != 0) {
		errs = append(errs, fmt.Errorf("rebuild.every is %s, and is a whole number of days from 1d to 90d", r.Every))
	}

	return errs
}

// Watches says whether a change to path at the default branch makes a golden built with this
// rebuild stale: the declaration itself, or a path it names, exactly.
func (r Rebuild) Watches(path string) bool {
	return path == Path || slices.Contains(r.WhenChanged, path)
}

// Encode is a rebuild's canonical encoding, which the ledger records beside the golden's
// declaration.
func (r Rebuild) Encode() ([]byte, error) {
	written := Rebuild{WhenChanged: nonNil(r.WhenChanged), Every: r.Every}

	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(written); err != nil {
		return nil, fmt.Errorf("goldenspec: encode the golden's rebuild: %w", err)
	}

	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// maxRebuildEncoded bounds a recorded rebuild: its paths at their bound, quoted, and its
// cadence.
const maxRebuildEncoded = 64 + MaxRebuildPaths*(maxPath+3)

// DecodeRebuild reads a recorded rebuild back and holds it to every rule again, as its
// canonical encoding or not at all.
func DecodeRebuild(raw []byte) (Rebuild, error) {
	if len(raw) == 0 || len(raw) > maxRebuildEncoded {
		return Rebuild{}, fmt.Errorf("%w: an encoded rebuild is 1 to %d bytes", ErrRefused, maxRebuildEncoded)
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()

	var r Rebuild
	if err := dec.Decode(&r); err != nil {
		return Rebuild{}, fmt.Errorf("%w: the encoded rebuild does not read: %w", ErrRefused, boundedErr(err))
	}

	if err := r.Check(); err != nil {
		return Rebuild{}, err
	}

	canonical, err := r.Encode()
	if err != nil {
		return Rebuild{}, err
	}

	if !bytes.Equal(canonical, raw) {
		return Rebuild{}, fmt.Errorf("%w: the encoded rebuild is not its canonical encoding", ErrRefused)
	}

	return r, nil
}
