package nodeplane

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
)

// releasedPoolRegistrar refuses every registration as the ledger refuses one under a pool
// order whose host is sealed, released or gone.
type releasedPoolRegistrar struct {
	countingRegistrar
}

func (releasedPoolRegistrar) RegisterNode(context.Context, alloc.NodeRegistration) (int64, error) {
	return 0, fmt.Errorf("%w: node n1's pool order is sealed", alloc.ErrPoolHostReleased)
}

// A NODE WHOSE POOL HOST WAS RELEASED IS REFUSED FOR GOOD (ADR-030): nothing on it can
// resolve the refusal, so it is ErrRefused, which stops the node, rather than an outage
// it would retry forever.
func TestARegistrationUnderAReleasedPoolHostIsRefused(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(releasedPoolRegistrar{}))

	_, err := p.Register(t.Context(), registerAt(""))
	if !errors.Is(err, ErrRefused) || !errors.Is(err, alloc.ErrPoolHostReleased) {
		t.Fatalf("a registration under a released pool host was answered %v, want ErrRefused", err)
	}
}

// heldWorkspacesRegistrar refuses every registration as the ledger refuses a node below
// the wire that knows workspaces on a host holding any.
type heldWorkspacesRegistrar struct {
	countingRegistrar
}

func (heldWorkspacesRegistrar) RegisterNode(context.Context, alloc.NodeRegistration) (int64, error) {
	return 0, fmt.Errorf("%w: node n1 registers below the workspaces wire", alloc.ErrWorkspacesHeld)
}

// A NODE THAT DOES NOT KNOW WORKSPACES, ON A HOST HOLDING ANY, IS REFUSED FOR GOOD (#1070):
// it is ErrRefused, which stops the node before it recovers a workspace's VMM as an
// orphan, rather than an outage it would retry forever.
func TestARegistrationThatWouldSweepWorkspacesIsRefused(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(heldWorkspacesRegistrar{}))

	_, err := p.Register(t.Context(), registerAt(""))
	if !errors.Is(err, ErrRefused) || !errors.Is(err, alloc.ErrWorkspacesHeld) {
		t.Fatalf("a registration that would sweep workspaces was answered %v, want ErrRefused", err)
	}
}

// heldSuspensionsRegistrar refuses every registration as the ledger refuses a node that
// withdrew suspending while it holds a workspace's generation.
type heldSuspensionsRegistrar struct {
	countingRegistrar
}

func (heldSuspensionsRegistrar) RegisterNode(context.Context, alloc.NodeRegistration) (int64, error) {
	return 0, fmt.Errorf("%w: node n1 holds generations of workspaces ws-1", alloc.ErrSuspensionsHeld)
}

// A NODE THAT WITHDREW SUSPENDING, HOLDING A GENERATION, IS REFUSED FOR GOOD (#514): nothing on
// it resolves the refusal but registering as it did, so it is ErrRefused, which stops the node,
// rather than an outage it would retry forever.
func TestARegistrationThatWouldStrandAGenerationIsRefused(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(heldSuspensionsRegistrar{}))

	_, err := p.Register(t.Context(), registerAt(""))
	if !errors.Is(err, ErrRefused) || !errors.Is(err, alloc.ErrSuspensionsHeld) {
		t.Fatalf("a registration that would strand a generation was answered %v, want ErrRefused", err)
	}
}

// contradictingRegistrar refuses every registration as the ledger refuses a node whose
// registration says what its backend never does.
type contradictingRegistrar struct {
	countingRegistrar
}

func (contradictingRegistrar) RegisterNode(context.Context, alloc.NodeRegistration) (int64, error) {
	return 0, fmt.Errorf("%w: node n1 runs lambda-microvm, but said it runs workspaces", alloc.ErrRegistrationContradicts)
}

// A REGISTRATION THAT CONTRADICTS ITS BACKEND IS REFUSED FOR GOOD (#1031): the same node and
// configuration say it again, so it is ErrRefused, which stops the node, never an outage it
// would retry forever.
func TestARegistrationThatContradictsItsBackendIsRefused(t *testing.T) {
	t.Parallel()

	p := testPlane(t, WithRegistrar(contradictingRegistrar{}))

	_, err := p.Register(t.Context(), registerAt(""))
	if !errors.Is(err, ErrRefused) || !errors.Is(err, alloc.ErrRegistrationContradicts) {
		t.Fatalf("a registration that contradicts its backend was answered %v, want ErrRefused", err)
	}
}
