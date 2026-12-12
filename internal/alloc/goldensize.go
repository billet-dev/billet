package alloc

import (
	"errors"
	"fmt"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/workspace"
)

// GoldenSize is which of a repository's goldens is wanted (#519): a size by the name its repository
// declares it by, or a shape (a recovery's, its workspace's own), or neither, the first declared size
// that has a golden, or, where none is declared, the newest.
type GoldenSize struct {
	Name   string
	VCPU   int
	Memory config.ByteSize
}

// ErrNoGoldenOfSize is a size asked for that its repository does not declare, or declares with no
// golden published: never answered with another size, which would give a person a shape they did not
// choose.
var ErrNoGoldenOfSize = errors.New("alloc: no golden of the size asked for is published")

// RepositoryGoldens is one repository's published goldens, offered one at a time, and the rule a
// create, a recovery, the host choices and a rebuild all choose among them by (#519): one rule, so
// that the hosts shown are judged for the golden a create takes.
type RepositoryGoldens struct {
	all    []workspace.Golden
	newest newestGolden
}

// Offer adds g, a published golden of the repository. A publication time that does not read is the
// ledger's fault, and an error.
func (o *RepositoryGoldens) Offer(g workspace.Golden) error {
	o.all = append(o.all, g)

	return o.newest.offer(g)
}

// Newest is the newest offered, nil for none.
func (o *RepositoryGoldens) Newest() *workspace.Golden { return o.newest.golden }

// Declared is the sizes the newest declares, nil for none: what the repository declares now, as far
// as a golden built from it says.
func (o *RepositoryGoldens) Declared() (goldenspec.Sizes, error) {
	if o.newest.golden == nil || o.newest.golden.Sizes == "" {
		return nil, nil
	}

	sizes, err := goldenspec.DecodeSizes([]byte(o.newest.golden.Sizes))
	if err != nil {
		return nil, fmt.Errorf("alloc: golden %s's recorded sizes: %w", o.newest.golden.ID, err)
	}

	return sizes, nil
}

// newestOfShape is the newest of the goldens of vcpu and memory, nil for none.
func (o *RepositoryGoldens) newestOfShape(vcpu int, memory config.ByteSize) (*workspace.Golden, error) {
	var n newestGolden

	for i := range o.all {
		if o.all[i].VCPU == vcpu && o.all[i].Memory == memory {
			if err := n.offer(o.all[i]); err != nil {
				return nil, err
			}
		}
	}

	return n.golden, nil
}

// Choose is the golden want takes, nil where the repository has none of its own. A size named must
// be declared and have a published golden, else ErrNoGoldenOfSize. A shape is its lineage's newest,
// nil for none. Neither is the first declared size that has a golden, or, where none is declared,
// the newest of all, as before sizes.
func (o *RepositoryGoldens) Choose(repository string, want GoldenSize) (*workspace.Golden, error) {
	if o.newest.golden == nil {
		return nil, nil //nolint:nilnil // a repository with no golden of its own is a state, not an error
	}

	if want.VCPU > 0 {
		return o.newestOfShape(want.VCPU, want.Memory)
	}

	sizes, err := o.Declared()
	if err != nil {
		return nil, err
	}

	if want.Name != "" {
		return o.named(repository, sizes, want.Name)
	}

	for _, z := range sizes {
		g, err := o.newestOfShape(z.VCPU, z.Memory)
		if err != nil || g != nil {
			return g, err
		}
	}

	return o.newest.golden, nil
}

// named is Choose of a size named.
func (o *RepositoryGoldens) named(repository string, sizes goldenspec.Sizes, name string) (*workspace.Golden, error) {
	if len(sizes) == 0 {
		return nil, fmt.Errorf("%w: %w: %s declares no sizes, so none is named %q", ErrWorkspaceRefused,
			ErrNoGoldenOfSize, repository, name)
	}

	z, ok := sizes.Named(name)
	if !ok {
		return nil, fmt.Errorf("%w: %w: %s declares the sizes %s, and none is named %q", ErrWorkspaceRefused,
			ErrNoGoldenOfSize, repository, sizeList(sizes), name)
	}

	g, err := o.newestOfShape(z.VCPU, z.Memory)
	if err != nil {
		return nil, err
	}

	if g == nil {
		return nil, fmt.Errorf("%w: %w: no golden of %s's size %s is published yet; an operator builds it "+
			"(billet workspaces goldens build --scope %s --size %s)", ErrWorkspaceRefused, ErrNoGoldenOfSize,
			repository, z.Name, repository, z.Name)
	}

	return g, nil
}

// Starting is every golden of the repository's a create could start from, with the sizes they are:
// the newest of each size the newest golden declares that has one, in the declaration's order, or,
// where none is declared, the newest alone and no sizes.
func (o *RepositoryGoldens) Starting() ([]workspace.Golden, goldenspec.Sizes, error) {
	if o.newest.golden == nil {
		return nil, nil, nil
	}

	sizes, err := o.Declared()
	if err != nil {
		return nil, nil, err
	}

	if len(sizes) == 0 {
		return []workspace.Golden{*o.newest.golden}, nil, nil
	}

	var (
		out []workspace.Golden
		of  goldenspec.Sizes
	)

	for _, z := range sizes {
		g, err := o.newestOfShape(z.VCPU, z.Memory)
		if err != nil {
			return nil, nil, err
		}

		if g != nil {
			out, of = append(out, *g), append(of, z)
		}
	}

	return out, of, nil
}

// SizeOf is the name g's own recorded sizes give its shape, empty for none.
func SizeOf(g workspace.Golden) string {
	if g.Sizes == "" {
		return ""
	}

	sizes, err := goldenspec.DecodeSizes([]byte(g.Sizes))
	if err != nil {
		return ""
	}

	z, _ := sizes.Shaped(g.VCPU, g.Memory)

	return z.Name
}

// LineageOf is the size the next golden of a workspace from g is chosen within: g's own shape where
// its repository declared sizes, and any where it did not, as before sizes. A base golden records
// no sizes, since sizes are only a declaration's.
func LineageOf(g workspace.Golden) GoldenSize {
	if g.Sizes == "" {
		return GoldenSize{}
	}

	return GoldenSize{VCPU: g.VCPU, Memory: g.Memory}
}

// sizeList is the sizes' names, comma-separated.
func sizeList(sizes goldenspec.Sizes) string {
	names := make([]string, len(sizes))
	for i, z := range sizes {
		names[i] = z.Name
	}

	return strings.Join(names, ", ")
}
