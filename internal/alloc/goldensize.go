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
// declares it by, or a shape (a recovery's or a newer golden's, its workspace's own), or neither, the
// first declared size that has a golden, or, where none is declared, the newest. A shape is kept
// where its golden recorded sizes (Kept) or the goldens offered declare sizes now, and is any shape
// otherwise, as before sizes; where Decided, Kept alone says, decided over goldens the ones offered
// may not all be (a recovery's, over every store).
type GoldenSize struct {
	Name    string
	VCPU    int
	Memory  config.ByteSize
	Kept    bool
	Decided bool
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
	// declared is the newest built from a declaration, whose sizes are the repository's.
	declared newestGolden
}

// Offer adds g, a published golden of the repository. A publication time that does not read is the
// ledger's fault, and an error.
func (o *RepositoryGoldens) Offer(g workspace.Golden) error {
	o.all = append(o.all, g)

	if g.Application != "" {
		if err := o.declared.offer(g); err != nil {
			return err
		}
	}

	return o.newest.offer(g)
}

// Newest is the newest offered, nil for none.
func (o *RepositoryGoldens) Newest() *workspace.Golden { return o.newest.golden }

// Declared is the sizes the newest golden built from a declaration declares, nil for none: what the
// repository declares now, as far as a golden built from it says. A golden of its image alone, an
// operator's plain build or its rebuild, reads no declaration, so it says nothing of the sizes.
func (o *RepositoryGoldens) Declared() (goldenspec.Sizes, error) {
	d := o.declared.golden
	if d == nil || d.Sizes == "" {
		return nil, nil
	}

	sizes, err := goldenspec.DecodeSizes([]byte(d.Sizes))
	if err != nil {
		return nil, fmt.Errorf("alloc: golden %s's recorded sizes: %w", d.ID, err)
	}

	return sizes, nil
}

// NameOf is the name the repository's declared sizes give g's shape now, empty where it declares
// none or none of g's shape: a size renamed since g was built is called by its name now.
func (o *RepositoryGoldens) NameOf(g workspace.Golden) (string, error) {
	sizes, err := o.Declared()
	if err != nil {
		return "", err
	}

	z, _ := sizes.Shaped(g.VCPU, g.Memory)

	return z.Name, nil
}

// NewestOfShape is the newest of the repository's goldens of vcpu and memory, whatever its declaration
// says now, nil for none.
func (o *RepositoryGoldens) NewestOfShape(vcpu int, memory config.ByteSize) (*workspace.Golden, error) {
	return o.newestOfShape(vcpu, memory)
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

	sizes, err := o.Declared()
	if err != nil {
		return nil, err
	}

	if want.VCPU > 0 && (want.Kept || (!want.Decided && len(sizes) > 0)) {
		return o.newestOfShape(want.VCPU, want.Memory)
	}

	// A SHAPE DECIDED NOT KEPT takes the newest, whatever sizes the goldens offered declare, a shape
	// known or not.
	if want.Decided && !want.Kept {
		return o.newest.golden, nil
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

// LineageOf is the size the next golden of a workspace from g is chosen within: g's own shape, kept
// where g recorded sizes (a base golden never does, sizes being a declaration's), and kept too where
// its repository declares sizes when the next is chosen, a golden built before sizes and a base
// golden among them.
func LineageOf(g workspace.Golden) GoldenSize {
	return GoldenSize{VCPU: g.VCPU, Memory: g.Memory, Kept: g.Sizes != ""}
}

// sizeList is the sizes' names, comma-separated.
func sizeList(sizes goldenspec.Sizes) string {
	names := make([]string, len(sizes))
	for i, z := range sizes {
		names[i] = z.Name
	}

	return strings.Join(names, ", ")
}
