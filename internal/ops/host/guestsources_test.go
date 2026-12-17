package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/netip"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/egress"
)

// BILLET CHECK SAYS WHETHER EACH GUEST BRIDGE'S GUESTS ARE KEPT TO THEIR OWN ADDRESSES (#1404), as a
// warning naming the converge, never a failure: a bridge the guard keeps is said kept, one it does
// not is warned of with why, and one whose subnet cannot be read is could-not-tell, also warned of;
// the guard is asked of each bridge's own subnet.
func TestTheCheckWarnsOfABridgeWhoseGuestsAreNotKeptToTheirAddresses(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	subnets := map[string]netip.Prefix{
		"billet0": netip.MustParsePrefix("172.31.0.1/24"),
		"billet1": netip.MustParsePrefix("172.31.1.1/24"),
		"billet2": netip.MustParsePrefix("172.31.2.1/24"),
	}

	var asked []string

	reportGuestSourcesWith(t.Context(), cli.Env{Stdout: &out}, []string{"billet0", "billet1", "billet2", "billet9"},
		func(bridge string) (netip.Prefix, error) {
			p, ok := subnets[bridge]
			if !ok {
				return netip.Prefix{}, errors.New("no such device")
			}

			return p, nil
		},
		func(_ context.Context, bridge string, subnet netip.Prefix) error {
			asked = append(asked, bridge+" "+subnet.String())

			switch bridge {
			case "billet1":
				return errors.New("chain forward does not drop")
			case "billet2":
				return fmt.Errorf("%w: no table", egress.ErrGuestSourcesUnknown)
			}

			return nil
		})

	said := out.String()

	for _, want := range []string{
		"network  billet0's guests are kept to 172.31.0.0/24 by the host's guard\n",
		"network  WARN billet1's guests may send from an address they choose: chain forward does not drop; " +
			"converge the host role from this release, with billet1 in billet_networks (#1404)\n",
		"network  WARN whether billet2's guests are kept to their own addresses could not be told: " +
			egress.ErrGuestSourcesUnknown.Error() + ": no table\n",
		"network  WARN whether billet9's guests are kept to their own addresses could not be told: no such device\n",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("billet check said:\n%s\nwant it to say:\n%s", said, want)
		}
	}

	if strings.Contains(said, "billet2's guests may send") {
		t.Errorf("billet check said a guard it could not read leaves billet2's guests open:\n%s", said)
	}

	if got := strings.Join(asked, ", "); got != "billet0 172.31.0.1/24, billet1 172.31.1.1/24, billet2 172.31.2.1/24" {
		t.Errorf("the guard was asked of %q, want each readable bridge's own subnet", got)
	}
}

// AND BILLET CHECK ASKS IT WHERE IT CHECKS A FIRECRACKER HOST: the function that calls
// checkFirecrackerHost calls reportGuestSources too.
func TestTheCheckReportsGuestSourcesOnAFirecrackerHost(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "check.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	calls := func(body ast.Node, name string) bool {
		found := false

		ast.Inspect(body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok && id.Name == name {
					found = true
				}
			}

			return !found
		})

		return found
	}

	for _, d := range file.Decls {
		f, ok := d.(*ast.FuncDecl)
		if !ok || f.Body == nil || !calls(f.Body, "checkFirecrackerHost") {
			continue
		}

		if !calls(f.Body, "reportGuestSources") {
			t.Fatalf("%s checks a Firecracker host and never reports whether its guests are kept to their "+
				"own addresses", f.Name.Name)
		}

		return
	}

	t.Fatal("no function in check.go calls checkFirecrackerHost")
}
