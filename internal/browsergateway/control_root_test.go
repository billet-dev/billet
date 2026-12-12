package browsergateway

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A NODE HOLDS THE SOCKET AND ITS PEER APART: as root, the gateway's socket is handed to another
// account (nobody) while root serves it. A node that takes nobody for the gateway finds the socket
// nobody's and its peer root, and is refused by the peer; one that takes root for it finds the
// peer root and the socket nobody's, and is refused by the socket. Each proof refuses alone.
func TestANodeHoldsTheSocketAndItsPeerApart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("run as root, which alone may hand a socket to another account")
	}

	const nobody = 65534

	r := newControlRig(t, func(uid int) bool { return uid == 0 })

	if err := os.Chown(r.path, nobody, nobody); err != nil {
		t.Fatal(err)
	}

	if err := os.Chown(filepath.Dir(r.path), 0, 0); err != nil {
		t.Fatal(err)
	}

	for who, c := range map[string]struct {
		uid  int
		says string
	}{
		"the socket's owner, not its peer": {nobody, "its peer"},
		"its peer, not the socket's owner": {0, "the socket"},
	} {
		client := &Control{Path: r.path, GatewayUID: c.uid}

		_, err := client.Identity(t.Context())
		if !errors.Is(err, ErrNotTheGateway) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("a node taking %s for the gateway: %v, want refused by %s", who, err, c.says)
		}
	}
}
