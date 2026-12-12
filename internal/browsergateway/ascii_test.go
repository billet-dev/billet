package browsergateway

import (
	"bufio"
	"bytes"
	"errors"
	"log/slog"
	"testing"
)

func slogDiscard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// A NAME THAT IS NOT ASCII IS NO NAME: U+212A KELVIN SIGN, which Unicode lower-cases to "k", never
// reads as a listed name holding "k"; an upper-case ASCII name reads as itself, lower case.
func TestANameThatIsNotASCIIIsNoName(t *testing.T) {
	t.Parallel()

	if name, err := serverName(bufio.NewReader(bytes.NewReader(craftHello(sniExt("Key.example"))))); !errors.Is(err, errNoServerName) {
		t.Errorf("a Kelvin sign: %q, %v, want errNoServerName", name, err)
	}

	if name, err := serverName(bufio.NewReader(bytes.NewReader(craftHello(sniExt("KEY.Example"))))); err != nil || name != "key.example" {
		t.Errorf("an upper-case ASCII name: %q, %v", name, err)
	}
}
