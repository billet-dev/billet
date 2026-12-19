package nodeending

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A PROCESS'S CUSTODY SECRET IS KEPT BESIDE ITS ENTRY, AND ITS HOST'S EARLIER ONES ARE ANSWERED
// (#2332): the second process of a host is answered the first's secret, never its own, newest
// first and at most the limit; the file is root's alone, and nothing else here holds the secret.
func TestACustodySecretIsKeptAndTheEarlierOnesAnswered(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := clock(epoch)

	first, err := Begin(dir, nodeEntry("inv-1", 41), now)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	firstSecret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	earlier, err := first.Custody(firstSecret, 8)
	if err != nil || len(earlier) != 0 {
		t.Fatalf("the first process was answered %d earlier secrets (%v), want none", len(earlier), err)
	}

	second, err := Begin(dir, nodeEntry("inv-2", 42), now)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	secondSecret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	earlier, err = second.Custody(secondSecret, 8)
	if err != nil {
		t.Fatalf("Custody: %v", err)
	}

	if len(earlier) != 1 || earlier[0].Reveal() != firstSecret.Reveal() {
		t.Fatalf("the second process was answered %d earlier secrets, want the first's alone", len(earlier))
	}

	// NEWEST FIRST, AND AT MOST THE LIMIT: a third process is answered the second's, then the
	// first's, and with a limit of one only the second's.
	third, err := Begin(dir, nodeEntry("inv-3", 43), now)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	thirdSecret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	earlier, err = third.Custody(thirdSecret, 1)
	if err != nil || len(earlier) != 1 || earlier[0].Reveal() != secondSecret.Reveal() {
		t.Fatalf("with a limit of one the third process was answered %d earlier secrets (%v), want the "+
			"second's alone", len(earlier), err)
	}

	fourth, err := Begin(dir, nodeEntry("inv-4", 44), now)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	fourthSecret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	earlier, err = fourth.Custody(fourthSecret, 8)
	if err != nil || len(earlier) != 3 || earlier[0].Reveal() != thirdSecret.Reveal() ||
		earlier[1].Reveal() != secondSecret.Reveal() || earlier[2].Reveal() != firstSecret.Reveal() {
		t.Fatalf("the fourth process was answered %d earlier secrets (%v), want the third's, the second's "+
			"and the first's, newest first", len(earlier), err)
	}

	info, err := os.Stat(filepath.Join(dir, CustodyFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the custody file is %v (%v), want 0600", info, err)
	}

	record, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatalf("read the ending record: %v", err)
	}

	if bytes.Contains(record, []byte(firstSecret.Reveal())) || bytes.Contains(record, []byte(secondSecret.Reveal())) {
		t.Fatal("the ending record, which `billet node ending show` prints, holds a custody secret")
	}
}

// A CUSTODY SECRET RENDERS REDACTED wherever it is printed, logged or encoded, and only Reveal and
// Hash read it.
func TestACustodySecretRendersRedacted(t *testing.T) {
	t.Parallel()

	secret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	var logged bytes.Buffer

	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "secret", secret)

	encoded, err := json.Marshal(struct{ S CustodySecret }{secret})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	for _, rendered := range []string{
		fmt.Sprint(secret), fmt.Sprintf("%v %+v %#v %s %q %x", secret, secret, secret, secret, secret, secret),
		secret.String(), secret.GoString(), logged.String(), string(encoded),
	} {
		if strings.Contains(rendered, secret.Reveal()) || !strings.Contains(rendered, "[redacted]") {
			t.Errorf("a custody secret rendered %q", rendered)
		}
	}

	if secret.Hash() == secret.Reveal() || len(secret.Hash()) != 64 {
		t.Errorf("the hash is %q", secret.Hash())
	}
}
