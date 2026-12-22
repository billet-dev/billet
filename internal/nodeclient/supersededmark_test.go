package nodeclient_test

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/nodeclient"
)

// A SUPERSEDED ANSWER CARRIES THE MARK THE NODE RUNTIME READS (#1169): the runtime cannot import
// this package, and keeps the verdict through a recovery by the mark alone.
func TestASupersededAnswerCarriesTheMarkTheRuntimeReads(t *testing.T) {
	t.Parallel()

	a := newController(t)

	c, err := nodeclient.New(nodeclient.Options{Node: "n1", Base: a.srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := c.Register(t.Context(), registration); err != nil {
		t.Fatalf("Register: %v", err)
	}

	a.mu.Lock()
	a.supersede = func(path string, _ int) bool { return path == launchedRoute }
	a.mu.Unlock()

	_, err = c.LaunchedLeaseIDs(t.Context(), "n1")

	marked, _ := errors.AsType[interface {
		error
		Superseded()
	}](err)
	if !errors.Is(err, nodeclient.ErrSuperseded) || marked == nil {
		t.Fatalf("a read answered superseded failed with %v, want ErrSuperseded carrying its mark", err)
	}
}
