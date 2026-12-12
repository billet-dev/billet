package workspacectl

import (
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/workspace"
)

// sizeWant is which of a repository's goldens a create or a recovery wants (#519), by alloc's one rule.
type sizeWant = alloc.GoldenSize

// ownGoldens is one repository's published goldens, chosen among by alloc's one rule (#519), which the
// host choices read too, so the hosts shown are judged for the golden a create takes.
type ownGoldens struct{ alloc.RepositoryGoldens }

func (o *ownGoldens) offer(g *workspace.Golden) error { return o.Offer(*g) }

// choose is alloc's Choose, a size it has no golden of refused as ErrNoGolden too.
func (o *ownGoldens) choose(repository string, want sizeWant) (*workspace.Golden, error) {
	g, err := o.Choose(repository, want)
	if errors.Is(err, alloc.ErrNoGoldenOfSize) {
		return nil, fmt.Errorf("%w: %w", ErrNoGolden, err)
	}

	return g, err
}

// starting is every golden of the repository's a create could start from.
func (o *ownGoldens) starting() ([]workspace.Golden, error) {
	goldens, _, err := o.Starting()

	return goldens, err
}

// lineageOf is the size the next golden of a workspace from g is chosen within.
func lineageOf(g workspace.Golden) sizeWant { return alloc.LineageOf(g) }
