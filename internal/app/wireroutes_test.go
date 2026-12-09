package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeplane"
)

// tellingRoutes is what a wire told.
type tellingRoutes struct {
	mu     sync.Mutex
	routes []string
}

func (r *tellingRoutes) RouteServed(route string, _ time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.routes = append(r.routes, route)
}

// A WIRE BUILT WITH ROUTES TELLS THEM each request it serves, by its pattern: the
// request's own path is a node's, and is not what a metric is labelled by.
func TestABuiltWireTellsItsRoutesEachRequest(t *testing.T) {
	t.Parallel()

	told := &tellingRoutes{}

	wire, err := BuildNodeWire(NodeWireRequest{
		StateDir:   t.TempDir(),
		Deployment: "0123456789abcdef0123456789abcdef",
		Loopback:   true,
		Log:        slog.New(slog.DiscardHandler),
		Plane: nodeplane.New(slog.New(slog.DiscardHandler), "0123456789abcdef0123456789abcdef",
			time.Minute),
		Routes: told,
	})
	if err != nil {
		t.Fatalf("BuildNodeWire: %v", err)
	}

	srv := httptest.NewServer(wire.Handler)
	t.Cleanup(srv.Close)

	res, err := http.Post(srv.URL+"/v1/nodes/epyc-1/poll", "application/json", //nolint:noctx // httptest
		strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST poll: %v", err)
	}

	_ = res.Body.Close()

	told.mu.Lock()
	defer told.mu.Unlock()

	if want := []string{"POST /v1/nodes/{node}/poll"}; len(told.routes) != 1 || told.routes[0] != want[0] {
		t.Errorf("the wire told %v, want %v", told.routes, want)
	}
}

// THE CONTROLLER'S WIRE IS GIVEN ITS ROUTE TIMES, and ServeNodeWire hands them to the
// wire it builds: neither call site is reachable without a ledger, a GitHub and a
// listener, so their arguments are read from the source.
func TestTheControllersWireTellsItsRouteTimes(t *testing.T) {
	t.Parallel()

	// IN controlplane.go: the one ServeNodeWire call carries withRouteTimes(cp.wireRoutes).
	file, err := parser.ParseFile(token.NewFileSet(), "controlplane.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var calls, given int

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if fn, ok := call.Fun.(*ast.Ident); !ok || fn.Name != "ServeNodeWire" {
			return true
		}

		calls++

		ast.Inspect(call, func(n ast.Node) bool {
			inner, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			if fn, ok := inner.Fun.(*ast.Ident); ok && fn.Name == "withRouteTimes" && len(inner.Args) == 1 {
				if sel, ok := inner.Args[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "wireRoutes" {
					given++
				}
			}

			return true
		})

		return true
	})

	if calls != 1 || given != 1 {
		t.Errorf("controlplane.go calls ServeNodeWire %d times, %d of them with withRouteTimes(cp.wireRoutes); "+
			"want one call, with them", calls, given)
	}

	// IN nodewireserve.go: the request ServeNodeWire builds names the routes it was given.
	file, err = parser.ParseFile(token.NewFileSet(), "nodewireserve.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var handed int

	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}

		if typ, ok := lit.Type.(*ast.Ident); !ok || typ.Name != "NodeWireRequest" {
			return true
		}

		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}

			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "Routes" {
				continue
			}

			if sel, ok := kv.Value.(*ast.SelectorExpr); ok && sel.Sel.Name == "routes" {
				handed++
			}
		}

		return true
	})

	if handed != 1 {
		t.Errorf("nodewireserve.go builds %d NodeWireRequests naming the routes it was given, want 1", handed)
	}
}

// WHAT THE WIRE TELLS REACHES THE ENDPOINT through the controller's source, by route.
func TestTheControlPlaneServesItsWiresRouteTimes(t *testing.T) {
	t.Parallel()

	cp := &ControlPlane{wireRoutes: &wireRoutes{}}

	m, err := ServeMetrics(t.Context(), "server", &config.MetricsConfig{Listen: "127.0.0.1:0"}, cp.WireMetrics())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { m.Close(t.Context()) })

	cp.wireRoutes.RouteServed("GET /v1/nodes/{node}/cache-policy", 3*time.Second)

	ctx, cancel := context.WithTimeout(t.Context(), metricsTestWait)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+m.srv.Addr().String()+"/metrics", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()

	if err != nil {
		t.Fatal(err)
	}

	for sample, want := range map[string]float64{
		`billet_node_wire_request_seconds_bucket{route="GET /v1/nodes/{node}/cache-policy",le="2.5"}`: 0,
		`billet_node_wire_request_seconds_bucket{route="GET /v1/nodes/{node}/cache-policy",le="5"}`:   1,
	} {
		if v := sampleValue(t, string(body), sample); v != want {
			t.Errorf("%s is %v, want %v", sample, v, want)
		}
	}
}
