package edge

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/schedule"
)

// THE LARGEST ID A REGISTRATION IS GIVEN IS ONE A SCHEDULE RECORDS (#1656): a name and four
// redirects at their bounds, each byte one JSON escapes, so no client the edge admits is refused
// a schedule for the length or the bytes of its id.
func TestTheLargestRegisteredClientIDIsRecordable(t *testing.T) {
	t.Parallel()

	redirect := "https://a.example/"
	redirect += strings.Repeat("&", maxRedirectLength-len(redirect))

	reg := registration{Name: strings.Repeat("<", maxClientName), Redirects: make([]string, maxRedirects)}
	for i := range reg.Redirects {
		reg.Redirects[i] = redirect
	}

	if err := checkRegistration(reg); err != nil {
		t.Fatalf("the largest registration is refused: %v", err)
	}

	id, err := registeredClientID(reg)
	if err != nil {
		t.Fatal(err)
	}

	if len(id) <= maxClientName+maxRedirects*maxRedirectLength {
		t.Fatalf("an id of %d bytes is no larger than what it encodes, so no escape was counted", len(id))
	}

	if err := (schedule.Attribution{Client: id}).Check(); err != nil {
		t.Errorf("the largest registered client's id (%d bytes) is not recordable: %v", len(id), err)
	}

	if c, ok := (&Server{}).clientNamed(id); !ok || c.Name != reg.Name {
		t.Errorf("the id is not read back as its registration: %+v, %t", c, ok)
	}
}
